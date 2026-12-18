package escalations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// teamsPlan stands in for the teams step: the items it plans for the
// PagerDuty teams.
type teamsPlan []review.Item

func (p teamsPlan) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	return run.Planned{Items: p}, nil
}

// teamItem is a team's own item as the teams step plans it: a create, a map
// to the Atlassian team jsm, or an item that makes no team.
func teamItem(id string, action review.Action, jsm string) review.Item {
	it := review.Item{Key: "teams/" + id, Action: action, Summary: "Planned by the test.", PagerDuty: &review.Ref{Type: "team", ID: id}}
	if jsm != "" {
		it.JSM = &review.Ref{Type: "team", ID: jsm}
	}
	return it
}

// membersItem and operationsItem are the items that fill a team.
func membersItem(id string) review.Item {
	return review.Item{Key: "teams/" + id + "/members/1", Action: review.Create, Summary: "Planned by the test.", DependsOn: []string{"teams/" + id}}
}

func operationsItem(id string) review.Item {
	return review.Item{Key: "teams/" + id + "/operations", Action: review.Create, Summary: "Planned by the test.", DependsOn: []string{"teams/" + id}}
}

// siteTeams stands in for what the teams step reads of the site: the name
// of each Atlassian team, by its ID.
type siteTeams map[string]string

func (siteTeams) Name() string { return teamsStep }

func (s siteTeams) Read(_ context.Context, side review.Side, w *discover.Writer) error {
	if side != review.JSM {
		return nil
	}
	for id, name := range s {
		if err := w.Put("team", id, map[string]string{"id": id, "name": name}); err != nil {
			return err
		}
	}
	return nil
}

// inTeam is a policy of the PagerDuty team that notifies U1.
func inTeam(id, team string) map[string]any {
	p := policyOf(id, "Policy "+id, 0, rule(10, user("U1")))
	p["teams"] = []any{map[string]any{"id": team, "type": "team_reference"}}
	return p
}

// JSM gives a team an escalation of its own, named after the team, when
// Operations is turned on for it. That is after the plan chose its names, so
// the plan keeps that name from the policies: the create of a policy that
// took it would be refused. A team that has Operations already has its own
// escalation in the read of the site.
func TestThePlanKeepsTheNameOfATeamsOwnEscalation(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.teams = siteTeams{"team-2": "Payments", "team-3": "Search"}
	made := teamItem("T1", review.Create, "")
	made.Payload = json.RawMessage(`{"display_name":"Platform","description":""}`)
	w.step.Teams = teamsPlan{
		made, operationsItem("T1"),
		teamItem("T2", review.Map, "team-2"), operationsItem("T2"),
		teamItem("T3", review.Map, "team-3"),
	}
	named := func(id, name, team string) map[string]any {
		p := inTeam(id, team)
		p["name"] = name
		return p
	}
	w.policies(
		named("P1", "Platform_escalation", "T1"),
		named("P2", "Payments_escalation", "T2"),
		named("P3", "Search_escalation", "T3"),
	)
	p := w.plan()
	for id, want := range map[string]string{
		"P1": "Platform_escalation (P1)",
		"P2": "Payments_escalation (P2)",
		"P3": "Search_escalation",
	} {
		if got := p.create(id).Name; got != want {
			t.Errorf("%s is named %q", id, got)
		}
	}
	if got := p.text("P1", "name_changed"); !strings.Contains(got, `an escalation of its own named "Platform_escalation"`) {
		t.Errorf("P1: the note: %s", got)
	}
}

// A team the run creates has no ID when the plan is made, so the plan counts
// its escalations by its PagerDuty team. The escalation JSM gives a team
// when Operations is turned on takes a place in it too.
func TestATeamThePlanFillsTakesNoMoreEscalations(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.step.Teams = teamsPlan{
		teamItem("T1", review.Create, ""), operationsItem("T1"),
		teamItem("T2", review.Map, "team-2"), operationsItem("T2"),
	}
	var policies []map[string]any
	for _, team := range []string{"T1", "T2"} {
		for i := range 300 {
			policies = append(policies, inTeam(fmt.Sprintf("P%s%03d", team, i), team))
		}
	}
	w.policies(policies...)
	p := w.plan()
	for team, who := range map[string]string{
		"T1": `The Atlassian team this plan creates for the PagerDuty team "T1"`,
		"T2": `The Atlassian team "team-2"`,
	} {
		if got := p.create("P" + team + "298"); got.TeamOf != team {
			t.Errorf("%s: the 299th policy: %+v", team, got)
		}
		last := "P" + team + "299"
		want := who + " gets 300 escalations in this plan, with the one JSM gives a team when Operations is turned on, and a team holds at most 300."
		if got := p.manual(last); !strings.Contains(got, want) || p.codes(last) != "manual_task:team_full" {
			t.Errorf("%s: the 300th policy: %s, %s", team, got, p.codes(last))
		}
		if got := p.text(last, "team_full"); strings.Contains(got, "--escalation-owner-team") {
			t.Errorf("%s: the task: %s", team, got)
		}
	}
}

// A policy with a PagerDuty team goes to the Atlassian team the same plan
// gives that team. Its create waits for the team's own item, which names the
// team, and for the item that turns Operations on where the plan has one. A
// team the plan gives no Atlassian team leaves its policies to the operator,
// with the reason, and no dependency is planned on an item no step planned.
func TestAPolicyGoesToTheTeamThePlanGivesItsPagerDutyTeam(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	// Only an item that turns Operations on is one to wait for.
	notTurnedOn := operationsItem("T2")
	notTurnedOn.Action = review.Skip
	w.step.Teams = teamsPlan{
		teamItem("T1", review.Create, ""), membersItem("T1"), operationsItem("T1"),
		teamItem("T2", review.Map, "team-2"), membersItem("T2"), notTurnedOn,
		teamItem("T3", review.Map, "team-3"), operationsItem("T3"),
		teamItem("T4", review.Manual, ""),
		teamItem("T5", review.Skip, ""),
	}
	w.policies(inTeam("P1", "T1"), inTeam("P2", "T2"), inTeam("P3", "T3"), inTeam("P4", "T4"), inTeam("P5", "T5"), inTeam("P6", "T6"))
	p := w.plan()

	for _, tc := range []struct {
		policy, source, team, deps, where string
	}{
		{"P1", "T1", "", "teams/T1 teams/T1/operations users/U1", `in the Atlassian team of the PagerDuty team "T1"`},
		{"P2", "T2", "team-2", "teams/T2 users/U1", `in the Atlassian team "team-2"`},
		{"P3", "T3", "team-3", "teams/T3 teams/T3/operations users/U1", `in the Atlassian team "team-3"`},
	} {
		it := p.item(tc.policy)
		got := p.create(tc.policy)
		if got.TeamOf != tc.source || got.Team != tc.team || strings.Join(it.DependsOn, " ") != tc.deps || !strings.Contains(it.Summary, tc.where) {
			t.Errorf("%s: team of %q, team %q, after %v: %s", tc.policy, got.TeamOf, got.Team, it.DependsOn, it.Summary)
		}
		if codes := p.codes(tc.policy); codes != "information:unused" {
			t.Errorf("%s: %s", tc.policy, codes)
		}
	}
	for _, tc := range []struct{ policy, why string }{
		{"P4", `The policy belongs to the PagerDuty team "T4", which this plan does not migrate. The item "teams/T4" says why.`},
		{"P5", `The policy belongs to the PagerDuty team "T5", which the plan leaves out.`},
		{"P6", `No Atlassian team is known for the policy's PagerDuty team "T6"`},
	} {
		if got := p.manual(tc.policy); !strings.Contains(got, tc.why) {
			t.Errorf("%s: %s", tc.policy, got)
		}
		if codes := p.codes(tc.policy); codes != "manual_task:team_not_migrated" {
			t.Errorf("%s: %s", tc.policy, codes)
		}
	}
	if got := p.text("P5", "team_not_migrated"); !strings.Contains(got, "plan review-teams") {
		t.Errorf("P5: %s", got)
	}

	// Two of the escalations go to a team that gets Operations in this run,
	// whose own escalation keeps the team's alerts.
	if got := p.codes(""); got != "information:escalations_settings_not_migrated information:escalations_team_defaults_kept" {
		t.Errorf("the step's messages: %s", got)
	}
	if got := p.text("", "escalations_team_defaults_kept"); !strings.HasPrefix(got, "2 escalations go to a team this plan turns Operations on for.") {
		t.Errorf("the note on the teams' own escalations: %s", got)
	}
}

// A plan that verifies no users writes nothing. The step is then given the
// teams step as it plans once users are verified, and shows each policy as
// that plan would make it: in its team, with no call and no dependency, since
// the items of that other plan are not in this one. A team that plan would
// not migrate either leaves its policy not migrated.
func TestAReviewOnlyPlanShowsThePolicyAsAPlanThatWritesWouldMakeIt(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.step.UsersVerified = false
	w.step.Teams = teamsPlan{
		teamItem("T1", review.Create, ""), operationsItem("T1"),
		teamItem("T2", review.Map, "team-2"),
		teamItem("T4", review.Manual, ""),
		teamItem("T5", review.Skip, ""),
	}
	w.policies(inTeam("P1", "T1"), inTeam("P2", "T2"), inTeam("P4", "T4"), inTeam("P5", "T5"))
	p := w.plan()

	for _, tc := range []struct{ policy, where string }{
		{"P1", `in the Atlassian team of the PagerDuty team "T1"`},
		{"P2", `in the Atlassian team "team-2"`},
	} {
		got := p.manual(tc.policy)
		if !strings.HasPrefix(got, "Review only, nothing is written.") || !strings.Contains(got, tc.where) {
			t.Errorf("%s: %s", tc.policy, got)
		}
		if codes := p.codes(tc.policy); codes != "information:unused" {
			t.Errorf("%s: %s", tc.policy, codes)
		}
	}
	for _, tc := range []struct{ policy, why string }{
		{"P4", `which this plan does not migrate. The item "teams/T4" says why.`},
		{"P5", `which the plan leaves out.`},
	} {
		got := p.manual(tc.policy)
		if !strings.HasPrefix(got, "Not migrated.") || !strings.Contains(got, tc.why) || p.codes(tc.policy) != "manual_task:team_not_migrated" {
			t.Errorf("%s: %s, %s", tc.policy, got, p.codes(tc.policy))
		}
	}
	// Nothing is written, so no team's own escalation is in question yet.
	if got := p.codes(""); got != "information:escalations_settings_not_migrated" {
		t.Errorf("the step's messages: %s", got)
	}
}

// A plan that the teams step cannot be asked for is not one to decide from.
func TestAFailedTeamsPlanFailsThePlan(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(inTeam("P1", "T1"))
	source, target := w.read()
	w.step.Teams = failingPlan{}
	if _, err := w.step.Plan(t.Context(), run.PlanInput{PagerDuty: source, JSM: target}); !errors.Is(err, errNoPlan) {
		t.Errorf("the plan: %v", err)
	}
}

var errNoPlan = errors.New("the stand-in plans nothing")

type failingPlan struct{}

func (failingPlan) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	return run.Planned{}, errNoPlan
}
