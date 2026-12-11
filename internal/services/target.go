package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// pageSize is how many items of a list the step asks for at a time. The API
// answers with fewer when it wants to, and the client reads until it says
// the list ends.
const pageSize = 100

// The documents of the step's reads. The site's services carry the team
// that owns each one. The filter is null for the whole list.
const (
	servicesQuery = `query Services($cloudId: String!, $first: Int!, $after: String, $filter: DevOpsServicesFilterInput) {
	devOpsServices(cloudId: $cloudId, first: $first, after: $after, filter: $filter) {
		edges { node { id name opsgenieTeamRelationship { opsgenieTeam { id url } } } }
		pageInfo { hasNextPage endCursor }
	}
}`
	opsTeamsQuery = `query OpsgenieTeams($cloudId: ID!, $first: Int!, $after: String) {
	opsgenie {
		allOpsgenieTeams(cloudId: $cloudId, first: $first, after: $after) {
			edges { node { id url } }
			pageInfo { hasNextPage endCursor }
		}
	}
}`
)

// jsmService is a service as the API gives it.
type jsmService struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Owner *struct {
		Team *opsgenieTeam `json:"opsgenieTeam"`
	} `json:"opsgenieTeamRelationship"`
}

// opsgenieTeam is the Operations side of a JSM team. A service's owner is
// named by this team's ARI, which holds another ID than the JSM team's, and
// the API offers no lookup from one to the other. The team's link does hold
// the JSM team's ID, and its name is no substitute: two teams of a site can
// have the same name.
type opsgenieTeam struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// opsTeamLink is what an Opsgenie team's link starts with; the JSM team's
// ID follows it.
const opsTeamLink = "jira/ops/teams/"

// jsmTeam is the ID of the JSM team that t is the Operations side of.
func (t opsgenieTeam) jsmTeam() (string, bool) {
	id, found := strings.CutPrefix(t.URL, opsTeamLink)
	if !found || !plainID(id) || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

// listServices reads the site's services: all of them, or with a name the
// ones whose name holds it, whatever the case.
func (s Step) listServices(ctx context.Context, nameContains string) ([]jsmService, error) {
	vars := map[string]any{"cloudId": s.CloudID, "first": pageSize}
	if nameContains != "" {
		vars["filter"] = map[string]any{"nameContains": nameContains}
	}
	type data struct {
		Services *graphql.Connection[jsmService] `json:"devOpsServices"`
	}
	return graphql.List(ctx, s.Graph, servicesQuery, vars, func(d *data) *graphql.Connection[jsmService] { return d.Services })
}

// target is a JSM service as the snapshot keeps it, under its ARI.
type target struct {
	// Name is empty with NameWithheld when the name holds sensitive data.
	// Such a service matches no PagerDuty service by name.
	Name         string `json:"name,omitempty"`
	NameWithheld bool   `json:"name_withheld,omitempty"`
	// Owned reports that a team owns the service; OwnerTeam is that JSM
	// team's ID, when the owner's link gives it.
	Owned     bool   `json:"owned,omitempty"`
	OwnerTeam string `json:"owner_team,omitempty"`
}

// opsTeam is the Opsgenie team of a JSM team, as the snapshot keeps it under
// the JSM team's ID.
type opsTeam struct {
	ARI string `json:"ari"`
}

// notRead marks a JSM read that holds none of the site's services, and says
// why. Such a read is complete all the same. Without the mark it is the read
// of a site without services, and a plan built on it, as plan --only builds
// on a read from before the site's plan changed, would create what the site
// already has.
type notRead struct {
	// Why is statedFree or notInPlan.
	Why string `json:"why"`
}

// Why a JSM read holds none of the site's services: the operator stated the
// site's plan as JSM Free, which has none to read, or the site answered that
// its plan does not include what the step reads.
const (
	statedFree = "stated_free"
	notInPlan  = "not_in_plan"
)

func (s Step) readTarget(ctx context.Context, w *discover.Writer) error {
	if s.free() {
		// The site has no services to match, and none can be created.
		return w.Put(kindNotRead, notReadID, notRead{Why: statedFree})
	}
	type teamsData struct {
		Opsgenie struct {
			Teams *graphql.Connection[opsgenieTeam] `json:"allOpsgenieTeams"`
		} `json:"opsgenie"`
	}
	teams, err := graphql.List(ctx, s.Graph, opsTeamsQuery, map[string]any{"cloudId": s.CloudID, "first": pageSize},
		func(d *teamsData) *graphql.Connection[opsgenieTeam] { return d.Opsgenie.Teams })
	for _, t := range teams {
		id, ok := t.jsmTeam()
		if !ok || !plainID(t.ID) {
			// A team this build cannot tell apart must stop the read: left
			// out, it would pass for a team without Operations.
			return fmt.Errorf("reading the site's Opsgenie teams: %w: a team's link is not %s followed by the team's ID",
				httperr.ErrBadResponse, opsTeamLink)
		}
		if err := w.Put(kindOpsTeam, id, opsTeam{ARI: t.ID}); err != nil {
			return err
		}
	}
	if err != nil {
		return refusedByPlan(w, fmt.Errorf("reading the site's Opsgenie teams: %w", err))
	}

	services, err := s.listServices(ctx, "")
	for _, svc := range services {
		t := target{}
		var ok bool
		// The spaces around a name are no part of it: kept, they would make
		// it another name than the one the PagerDuty service has.
		if t.Name, ok = storable(strings.TrimSpace(svc.Name)); !ok {
			t.NameWithheld = true
		}
		// An owner the site does not name is an owner all the same: the run
		// reads it as one, and the API refuses a second.
		if svc.Owner != nil {
			t.Owned = true
			if svc.Owner.Team != nil {
				t.OwnerTeam, _ = svc.Owner.Team.jsmTeam()
			}
		}
		if err := w.Put(kindService, svc.ID, t); err != nil {
			return err
		}
	}
	if err != nil {
		return refusedByPlan(w, fmt.Errorf("reading the site's services: %w", err))
	}
	return nil
}

// refusedByPlan marks the read as one that holds none of the site's services
// when err is the site's answer that its plan does not include what the step
// reads. The engine takes a read that ends so for complete, as there is
// nothing to read, so the mark is all that keeps the plan from taking it for
// the read of a site without services.
func refusedByPlan(w *discover.Writer, err error) error {
	if errors.Is(err, httperr.ErrNotInPlan) {
		if putErr := w.Put(kindNotRead, notReadID, notRead{Why: notInPlan}); putErr != nil {
			return putErr
		}
	}
	return err
}

// targets are what a JSM read holds: the site's services by ARI, and the
// Opsgenie team's ARI of each JSM team that has Operations. notRead reports
// a read that is marked as holding none of the site's services, and
// whyNotRead is the mark's reason.
type targets struct {
	services   map[string]target
	opsTeams   map[string]string
	notRead    bool
	whyNotRead string
	// read is the ID of the read, or 0 for targets that come from none. A
	// link can be newer than the read (run.Mapping.NewerThanJSMRead).
	read int64
	// incomplete reports that the step's read broke off, which blocks the
	// plan by itself. The teams are read first, so a team such a read does
	// not list is not thereby one without Operations.
	incomplete bool
}

func readTargets(ctx context.Context, jsm *discover.Snapshot) (targets, error) {
	out := targets{services: map[string]target{}, opsTeams: map[string]string{}, read: jsm.ID()}
	step := Step{}.Name()
	objects, err := jsm.List(ctx, step, kindService)
	if err != nil {
		return out, err
	}
	for _, o := range objects {
		var t target
		if err := json.Unmarshal(o.Payload, &t); err != nil {
			return out, err
		}
		out.services[o.ID] = t
	}
	if objects, err = jsm.List(ctx, step, kindOpsTeam); err != nil {
		return out, err
	}
	for _, o := range objects {
		var t opsTeam
		if err := json.Unmarshal(o.Payload, &t); err != nil {
			return out, err
		}
		out.opsTeams[o.ID] = t.ARI
	}
	var mark notRead
	if out.notRead, err = jsm.Get(ctx, step, kindNotRead, notReadID, &mark); err != nil {
		return out, err
	}
	out.whyNotRead = mark.Why
	out.incomplete = slices.ContainsFunc(jsm.Problems(), func(m messages.Message) bool {
		return m.Class == messages.Blocker && m.Code == step+"_"+string(review.JSM)+"_read"
	})
	return out, nil
}
