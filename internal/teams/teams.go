// Package teams is the teams step. It reads PagerDuty teams with their
// members and the organization's Atlassian teams, plans one Atlassian team
// per PagerDuty team, created or linked to one the operator names, and then
// adds the members and turns Operations on.
//
// Teams are shared by the whole organization, so nothing is linked by name
// alone: a PagerDuty team whose name an Atlassian team already has waits for
// the operator's decision.
package teams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	teamsapi "github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/teams"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

const (
	stepName = "teams"
	// usersStep plans one item per PagerDuty user, "users/<id>", whose
	// result names the user's verified Atlassian account. Members and team
	// admins are taken from those results and from nowhere else, so a team
	// never gets an account the admin did not approve.
	usersStep = "users"
	userKind  = "user"
	teamKind  = "team"
)

// Step is the teams step.
type Step struct {
	PD    *pd.Client
	Teams *teamsapi.Client
	Ops   *ops.Client
	// Operator returns the Atlassian account that makes the calls. The
	// Teams API adds it to every team it creates, and it becomes the team
	// admin of a team none of whose PagerDuty Team Managers can be.
	Operator func(context.Context) (string, error)
	// Migrate plans the calls. Without it the plan only shows what would
	// be done, as the users step does without a provisioning policy. The
	// command sets it for a plan that verifies users, unless the operator
	// holds teams back.
	Migrate bool
	// UsersVerified reports that the users step verifies accounts in this
	// plan. Without it no member has a verified account to add.
	UsersVerified bool
	// Decisions are the operator's choices, by PagerDuty team ID.
	Decisions map[string]Decision
}

// Name is the step's name.
func (Step) Name() string { return stepName }

// Decision is what the operator chose for one PagerDuty team.
type Decision struct {
	// Kind is DecisionCreate, DecisionSkip or DecisionMap.
	Kind string
	// Team is the Atlassian team a DecisionMap links to.
	Team string
}

// The kinds of decision.
const (
	DecisionCreate = "create"
	DecisionSkip   = "skip"
	DecisionMap    = "map"
)

// ParseDecisions reads the operator's choices as the team-decisions setting
// gives them: comma-separated <PagerDuty team ID>=<choice>, where the choice
// is create, skip or the ID of the Atlassian team to link.
func ParseDecisions(s string) (map[string]Decision, error) {
	out := map[string]Decision{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		id, choice, ok := strings.Cut(part, "=")
		id, choice = strings.TrimSpace(id), strings.TrimSpace(choice)
		if !ok || !segment(id) || choice == "" {
			return nil, messages.ValidationFailed(errors.New("team-decisions takes <PagerDuty team ID>=create, =skip or =<Atlassian team ID>, separated by commas"))
		}
		if _, twice := out[id]; twice {
			return nil, messages.ValidationFailed(fmt.Errorf("team-decisions names PagerDuty team %s twice", review.Quote(id)))
		}
		switch strings.ToLower(choice) {
		case DecisionCreate, DecisionSkip:
			out[id] = Decision{Kind: strings.ToLower(choice)}
		default:
			team := teamID(choice)
			if !segment(team) {
				return nil, messages.ValidationFailed(fmt.Errorf("team-decisions gives PagerDuty team %s a choice that is not create, skip or an Atlassian team ID", review.Quote(id)))
			}
			out[id] = Decision{Kind: DecisionMap, Team: team}
		}
	}
	return out, nil
}

// segment reports whether id can be one segment of a path as it is.
func segment(id string) bool {
	return id != "" && id != "." && id != ".." && url.PathEscape(id) == id
}

// teamARI starts a team's ID where an API gives it as a resource identifier.
const teamARI = "ari:cloud:identity::team/"

// teamID is a team's ID as the Teams API and enable-ops take it: bare.
func teamID(id string) string { return strings.TrimPrefix(strings.TrimSpace(id), teamARI) }

// member is one member of a PagerDuty team.
type member struct {
	User string `json:"user"`
	// Role is the member's team role: manager, responder or observer.
	Role string `json:"role,omitempty"`
}

const managerRole = "manager"

// sourceTeam is a PagerDuty team as the snapshot keeps it.
type sourceTeam struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// NameWithheld and DescriptionWithheld mean the text holds what the
	// workspace never stores, such as a phone number.
	NameWithheld        bool   `json:"name_withheld,omitempty"`
	Description         string `json:"description,omitempty"`
	DescriptionWithheld bool   `json:"description_withheld,omitempty"`
	// Private means only the team's members see its objects in PagerDuty.
	Private bool `json:"private,omitempty"`
	// Parent is the team above this one in PagerDuty's hierarchy.
	Parent  string   `json:"parent,omitempty"`
	Members []member `json:"members,omitempty"`
}

func (t sourceTeam) managers() []string {
	var out []string
	for _, m := range t.Members {
		if m.Role == managerRole {
			out = append(out, m.User)
		}
	}
	return out
}

// targetTeam is an Atlassian team as the snapshot keeps it.
type targetTeam struct {
	ID           string `json:"id"`
	Name         string `json:"name,omitempty"`
	NameWithheld bool   `json:"name_withheld,omitempty"`
	State        string `json:"state,omitempty"`
	Type         string `json:"type,omitempty"`
	// Operations means the team already has Operations.
	Operations bool `json:"operations,omitempty"`
	// CanAddMembers is what the Teams API says the operator may do. It is
	// read only for the teams the operator's decisions name.
	CanAddMembers *bool `json:"can_add_members,omitempty"`
}

// The team types and states the plan decides on.
const (
	typeMemberInvite = "MEMBER_INVITE"
	typeExternal     = "EXTERNAL"
	typeOrgManaged   = "ORG_ADMIN_MANAGED"
	stateActive      = "ACTIVE"
)

func (t targetTeam) active() bool { return t.State == "" || t.State == stateActive }

// Read reads the step's part of side.
func (s Step) Read(ctx context.Context, side review.Side, w *discover.Writer) error {
	if side == review.PagerDuty {
		return s.readPagerDuty(ctx, w)
	}
	return s.readAtlassian(ctx, w)
}

// pdTeam is a team as PagerDuty lists it.
type pdTeam struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// DefaultRole is none for a private team.
	DefaultRole string `json:"default_role"`
	Parent      *struct {
		ID string `json:"id"`
	} `json:"parent"`
}

func (s Step) readPagerDuty(ctx context.Context, w *discover.Writer) error {
	listed, coverage, err := pd.List[pdTeam](ctx, s.PD, pd.ListRequest{Path: "/teams", Key: "teams"})
	if err != nil {
		// Wrapped, so an account whose plan has no teams reads as that.
		return fmt.Errorf("reading PagerDuty teams: %w", err)
	}
	if !coverage.Complete() {
		return fmt.Errorf("incomplete PagerDuty team export: read %d teams of %d", coverage.Read, coverage.Total)
	}
	for _, t := range listed {
		if !segment(t.ID) {
			return errors.New("a PagerDuty team has an ID that cannot be part of a path")
		}
		team := sourceTeam{ID: t.ID, Name: strings.TrimSpace(t.Name), Description: strings.TrimSpace(t.Description), Private: t.DefaultRole == "none"}
		if t.Parent != nil {
			team.Parent = t.Parent.ID
		}
		if len(credentials.DetectSecrets(team.Name)) != 0 {
			team.Name, team.NameWithheld = "", true
		}
		if len(credentials.DetectSecrets(team.Description)) != 0 {
			team.Description, team.DescriptionWithheld = "", true
		}
		if team.Members, err = s.readMembers(ctx, t.ID); err != nil {
			return err
		}
		if err := w.Put(teamKind, t.ID, team); err != nil {
			return err
		}
	}
	return nil
}

// readMembers reads a team's members, managers first and then by user ID,
// so the same members always give the same plan.
func (s Step) readMembers(ctx context.Context, team string) ([]member, error) {
	listed, coverage, err := pd.List[struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Role string `json:"role"`
	}](ctx, s.PD, pd.ListRequest{Path: "/teams/" + team + "/members", Key: "members"})
	if err != nil {
		return nil, fmt.Errorf("reading the members of PagerDuty team %s: %w", review.Quote(team), err)
	}
	if !coverage.Complete() {
		return nil, fmt.Errorf("incomplete member list of PagerDuty team %s: read %d members of %d", review.Quote(team), coverage.Read, coverage.Total)
	}
	seen := map[string]bool{}
	var out []member
	for _, m := range listed {
		if m.User.ID == "" || seen[m.User.ID] {
			continue
		}
		seen[m.User.ID] = true
		out = append(out, member{User: m.User.ID, Role: m.Role})
	}
	slices.SortFunc(out, func(a, b member) int {
		if am, bm := a.Role == managerRole, b.Role == managerRole; am != bm {
			if am {
				return -1
			}
			return 1
		}
		return strings.Compare(a.User, b.User)
	})
	return out, nil
}

// enabledTeams are the teams that have Operations. JSM answers a bare list;
// its documentation showed the list under platformTeams, so both are read.
type enabledTeams []struct {
	ID string `json:"teamId"`
}

func (e *enabledTeams) UnmarshalJSON(b []byte) error {
	type bare enabledTeams
	var list bare
	if json.Unmarshal(b, &list) == nil {
		*e = enabledTeams(list)
		return nil
	}
	var wrapped struct {
		Teams bare `json:"platformTeams"`
	}
	if err := json.Unmarshal(b, &wrapped); err != nil {
		return err
	}
	*e = enabledTeams(wrapped.Teams)
	return nil
}

// enabled reads which teams have Operations. The list is complete only for
// an Operations admin; another caller sees fewer, and a team taken as
// without Operations then answers enable-ops that it already has them.
func (s Step) enabled(ctx context.Context) (map[string]bool, error) {
	var list enabledTeams
	if err := s.Ops.Get(ctx, "/v1/teams", nil, &list); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(list))
	for _, t := range list {
		out[teamID(t.ID)] = true
	}
	return out, nil
}

type apiTeam struct {
	ID          string `json:"teamId"`
	Name        string `json:"displayName"`
	State       string `json:"state"`
	Type        string `json:"teamType"`
	Permissions *struct {
		AddMembers *bool `json:"ADD_MEMBERS"`
	} `json:"userPermissions"`
}

// listTeams reads every team of the organization. The API has no filter by
// name, so the whole list is read.
func (s Step) listTeams(ctx context.Context) ([]apiTeam, error) {
	return teamsapi.List[apiTeam](ctx, s.Teams, teamsapi.ListRequest{Path: "/teams", Query: url.Values{"size": {"300"}}, Key: "entities"})
}

func (s Step) readAtlassian(ctx context.Context, w *discover.Writer) error {
	listed, err := s.listTeams(ctx)
	if err != nil {
		return fmt.Errorf("reading the organization's teams: %w", err)
	}
	enabled, err := s.enabled(ctx)
	if err != nil {
		return fmt.Errorf("reading which teams have Operations: %w", err)
	}
	named := map[string]bool{}
	for _, d := range s.Decisions {
		if d.Kind == DecisionMap {
			named[d.Team] = true
		}
	}
	seen := map[string]bool{}
	for _, t := range listed {
		id := teamID(t.ID)
		if !segment(id) {
			return fmt.Errorf("an Atlassian team has an ID that cannot be part of a path: %w", httperr.ErrBadResponse)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		team := targetTeam{ID: id, Name: strings.TrimSpace(t.Name), State: t.State, Type: t.Type, Operations: enabled[id]}
		if len(credentials.DetectSecrets(team.Name)) != 0 {
			team.Name, team.NameWithheld = "", true
		}
		if named[id] {
			// The list does not say what the operator may do with a team.
			var one apiTeam
			if err := s.Teams.Get(ctx, "/teams/"+id, nil, &one); err != nil {
				return fmt.Errorf("reading Atlassian team %s: %w", review.Quote(id), err)
			}
			if one.Permissions != nil {
				team.CanAddMembers = one.Permissions.AddMembers
			}
		}
		if err := w.Put(teamKind, id, team); err != nil {
			return err
		}
	}
	return nil
}

func sourceTeams(ctx context.Context, s *discover.Snapshot) ([]sourceTeam, error) {
	rows, err := s.List(ctx, stepName, teamKind)
	if err != nil {
		return nil, err
	}
	out := make([]sourceTeam, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row.Payload, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func targetTeams(ctx context.Context, s *discover.Snapshot) (map[string]targetTeam, error) {
	rows, err := s.List(ctx, stepName, teamKind)
	if err != nil {
		return nil, err
	}
	out := make(map[string]targetTeam, len(rows))
	for _, row := range rows {
		var t targetTeam
		if err := json.Unmarshal(row.Payload, &t); err != nil {
			return nil, err
		}
		out[t.ID] = t
	}
	return out, nil
}
