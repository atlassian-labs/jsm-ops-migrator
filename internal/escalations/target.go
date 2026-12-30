package escalations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// jsmEscalation is an escalation as JSM Operations lists it.
type jsmEscalation struct {
	Enabled bool   `json:"enabled"`
	ID      string `json:"id"`
	Name    string `json:"name"`
}

// escalationsPath is where the escalations of team are listed and created,
// or the site's global ones when team is empty.
func escalationsPath(team string) string {
	if team == "" {
		return "/v1/escalations"
	}
	return "/v1/teams/" + team + "/escalations"
}

// listEscalations reads the escalations of team, or the site's global ones
// when team is empty. The global list leaves out those a team owns.
func (s Step) listEscalations(ctx context.Context, team string) ([]jsmEscalation, error) {
	return ops.List[jsmEscalation](ctx, s.Ops, ops.ListRequest{Path: escalationsPath(team)})
}

// enabledTeams are the teams that have Operations. JSM answers a bare list;
// its documentation showed the list under platformTeams, so both are read.
type enabledTeams []struct {
	ID string `json:"teamId"`
}

var errNoTeamList = errors.New("the answer holds no list of teams")

// UnmarshalJSON takes a list, bare or under platformTeams, and nothing else.
// An answer in any other shape is an error and not an empty list, which
// would read as a site where no team has Operations.
func (e *enabledTeams) UnmarshalJSON(b []byte) error {
	list := bytes.TrimSpace(b)
	if !bytes.HasPrefix(list, []byte("[")) {
		var wrapped struct {
			Teams json.RawMessage `json:"platformTeams"`
		}
		if err := json.Unmarshal(b, &wrapped); err != nil {
			return err
		}
		list = bytes.TrimSpace(wrapped.Teams)
	}
	if !bytes.HasPrefix(list, []byte("[")) {
		return errNoTeamList
	}
	type bare enabledTeams
	return json.Unmarshal(list, (*bare)(e))
}

// operationsTeams reads the IDs of the teams that have Operations, in the
// order JSM lists them. The list is complete only for an Operations admin;
// another caller sees the teams it is a member of.
func (s Step) operationsTeams(ctx context.Context) ([]string, error) {
	return OperationsTeams(ctx, s.Ops)
}

// OperationsTeams reads the site inventory using the same response formats
// for escalation discovery and reference checks.
func OperationsTeams(ctx context.Context, client *ops.Client) ([]string, error) {
	var list enabledTeams
	if err := client.Get(ctx, "/v1/teams", nil, &list); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, t := range list {
		id := teamID(t.ID)
		if !segment(id) {
			return nil, fmt.Errorf("a team with Operations has an ID that cannot be part of a path: %w", httperr.ErrBadResponse)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

// readJSM reads every escalation of the site: the global ones, and those of
// each team that has Operations. A name the plan chooses must be free among
// all of them, and a lookup tells an escalation this run made from one that
// was there before by this list.
func (s Step) readJSM(ctx context.Context, w *discover.Writer) error {
	site := endpoint{Available: true}
	global, err := s.listEscalations(ctx, "")
	switch {
	case (errors.Is(err, httperr.ErrNotFound) || errors.Is(err, httperr.ErrNotInPlan)) && len(global) == 0:
		// The site does not have the list, or its plan does not include
		// global escalations. Neither is a failed read: the plan then
		// sends no policy there.
		site.Available = false
	case err != nil:
		// Without its kind, as for the teams below: a list that failed after
		// its first page is not one the site's plan does not include.
		return fmt.Errorf("reading the site's global escalations: %v", err)
	}
	// The teams and their escalations are read on every site, whatever its
	// plan. A failure of either is passed up without its kind, so that the
	// engine never takes it for a part the site's plan does not include,
	// which it counts as a complete read.
	teams, err := s.operationsTeams(ctx)
	if err != nil {
		return fmt.Errorf("reading which teams have Operations: %v", err)
	}

	seen := map[string]bool{}
	var kept []escalation
	keep := func(listed []jsmEscalation, team string) error {
		for _, e := range listed {
			if !segment(e.ID) {
				return fmt.Errorf("a JSM escalation has an ID that cannot be part of a path: %w", httperr.ErrBadResponse)
			}
			if seen[e.ID] {
				continue
			}
			seen[e.ID] = true
			one := escalation{ID: e.ID, Name: strings.TrimSpace(e.Name), Team: team, Enabled: e.Enabled}
			if len(credentials.DetectSecrets(one.Name)) != 0 {
				one.Name, one.NameWithheld = "", true
			}
			kept = append(kept, one)
		}
		return nil
	}
	if err := keep(global, ""); err != nil {
		return err
	}
	for _, team := range teams {
		listed, err := s.listEscalations(ctx, team)
		if err != nil {
			return fmt.Errorf("reading the escalations of team %s: %v", review.Quote(team), err)
		}
		if err := keep(listed, team); err != nil {
			return err
		}
	}

	for _, e := range kept {
		if err := w.Put(escalationKind, e.ID, e); err != nil {
			return err
		}
	}
	for _, team := range teams {
		if err := w.Put(teamKind, team, opsTeam{ID: team}); err != nil {
			return err
		}
	}
	// Last: the plan takes this record as the sign that the read was whole.
	return w.Put(endpointKind, globalID, site)
}
