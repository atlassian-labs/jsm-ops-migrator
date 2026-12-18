package escalations

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// teamsStep is the step that gives each PagerDuty team its Atlassian team.
// Its item "teams/<id>" creates the team or links it, and names it in its
// result. Its item "teams/<id>/operations" turns Operations on for the team,
// where the plan has to: an escalation can only be created in a team that
// has them.
const teamsStep = "teams"

func teamItemKey(id string) string { return teamsStep + "/" + id }

func operationsKey(id string) string { return teamsStep + "/" + id + "/operations" }

// ownName is the name of the escalation JSM gives a team named team when
// Operations is turned on for it.
func ownName(team string) string { return team + "_escalation" }

// TeamPlanner is what this step asks of the teams step: its plan. A policy
// with a PagerDuty team goes to the Atlassian team the same plan creates or
// links, so its item depends on that team's items. A plan fails on a
// dependency that no step planned, so the keys are taken from the teams
// step's own plan and never guessed.
//
// What the teams step plans for a team is the last word on it. A team it
// leaves out, or cannot link, gets no escalation by another way, such as the
// link of an earlier run: the teams step saw that link too.
type TeamPlanner interface {
	Plan(ctx context.Context, in run.PlanInput) (run.Planned, error)
}

// plannedTeam is what the plan does for one PagerDuty team.
type plannedTeam struct {
	// action is the action of the team's own item.
	action review.Action
	// jsm is the Atlassian team a map item links the team to. A create
	// names its team only once it is applied.
	jsm string
	// operations means an item of the plan turns Operations on for the
	// team.
	operations bool
	// name is the name of the Atlassian team, where the plan has it: the
	// one a create gives the team, or the one the site lists for the team
	// a map links to.
	name string
}

// plannedTeams asks the teams step what it plans from in, by PagerDuty team.
// It returns none when the build has no teams step.
func (s Step) plannedTeams(ctx context.Context, in run.PlanInput) (map[string]plannedTeam, error) {
	if s.Teams == nil {
		return nil, nil
	}
	planned, err := s.Teams.Plan(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("reading what the plan does for the teams: %w", err)
	}
	names, err := teamNames(ctx, in.JSM)
	if err != nil {
		return nil, err
	}
	out := map[string]plannedTeam{}
	for _, it := range planned.Items {
		parts := strings.Split(it.Key, "/")
		if len(parts) < 2 || parts[0] != teamsStep {
			continue
		}
		t := out[parts[1]]
		switch {
		case len(parts) == 2:
			t.action = it.Action
			if it.JSM != nil && it.JSM.Type == teamRef {
				t.jsm = teamID(it.JSM.ID)
				t.name = names[t.jsm]
			}
			if it.Action == review.Create {
				var made struct {
					Name string `json:"display_name"`
				}
				if json.Unmarshal(it.Payload, &made) == nil {
					t.name = made.Name
				}
			}
		case len(parts) == 3 && parts[2] == "operations" && it.Action == review.Create:
			t.operations = true
		default:
			continue
		}
		out[parts[1]] = t
	}
	return out, nil
}

// teamNames returns the name of each Atlassian team the teams step read of
// the site, by the team's ID. A name that step withheld is not among them.
func teamNames(ctx context.Context, s *discover.Snapshot) (map[string]string, error) {
	rows, err := s.List(ctx, teamsStep, teamRef)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, row := range rows {
		var t struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(row.Payload, &t); err != nil {
			return nil, err
		}
		if t.Name != "" {
			out[teamID(row.ID)] = t.Name
		}
	}
	return out, nil
}

// slot names the team that gets the escalation of p where the plan counts
// what each team holds: the team's ID, or the item of its PagerDuty team
// where the run creates the team, which no ID can read as.
func (p payload) slot() string {
	if p.Team == "" && p.TeamOf != "" {
		return teamItemKey(p.TeamOf)
	}
	return p.Team
}

// hosts reports whether the plan gives the team an Atlassian team that an
// escalation can be created in: one it creates or links.
func (t plannedTeam) hosts() bool {
	return t.action == review.Create || t.action == review.Map
}

// destination is the team that gets the escalation of p, or empty for a
// global one. A policy that follows its PagerDuty team goes to the team that
// team's item created or links in this run, once the item that turns
// Operations on for it, where the plan has one, is done. ok is false when
// the run gave no such team.
func (p payload) destination(deps run.Results) (team string, ok bool) {
	if p.TeamOf == "" {
		return p.Team, true
	}
	r := deps[teamItemKey(p.TeamOf)]
	if r.State != review.Done || r.JSM == nil || r.JSM.Type != teamRef {
		return "", false
	}
	if on, planned := deps[operationsKey(p.TeamOf)]; planned && on.State != review.Done {
		return "", false
	}
	team = teamID(r.JSM.ID)
	return team, segment(team)
}
