package run_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// reviewedStep is a step that takes the operator's choices for teams. It
// answers with what it was asked with, for the test to look at.
type reviewedStep struct {
	*fakeStep
	asked []run.PlanInput
}

func (s *reviewedStep) TeamSubjects(_ context.Context, in run.PlanInput) ([]review.TeamSubject, error) {
	s.asked = append(s.asked, in)
	subjects := []review.TeamSubject{{ID: "T1"}}
	if jsm, ok := in.Mappings.Find(*pdRef("T1"), "team"); ok {
		subjects[0].Linked = jsm.ID
	}
	return subjects, nil
}

// The team review is of the reads the latest plan was made from, with the
// links as they are now. A plan that ran is not reviewed: what the run
// created is missing from its reads.
func TestTheTeamReviewIsOfThePlansReads(t *testing.T) {
	ctx := context.Background()
	w := newWorkspace(t)
	plain := newStep("teams", &remote{objects: map[string]int{}})
	plain.plan = teamsPlan("T1")
	e := w.engine(plain)
	v := w.plan(e).Version
	if got, err := e.TeamSubjects(ctx, v); err != nil || got != nil {
		t.Fatalf("without a step that takes choices: %v, %v", got, err)
	}

	step := &reviewedStep{fakeStep: plain}
	e = w.engine(step)
	got, err := e.TeamSubjects(ctx, v)
	if err != nil || len(got) != 1 || got[0].Linked != "" || len(step.asked) != 1 {
		t.Fatalf("subjects: %+v, %v", got, err)
	}
	if in := step.asked[0]; in.PagerDuty == nil || in.JSM == nil || in.PagerDuty.ID() != v.PagerDutyRead || in.JSM.ID() != v.JSMRead {
		t.Errorf("asked with %+v, want the reads %d and %d", in, v.PagerDutyRead, v.JSMRead)
	}

	w.apply(e, v)
	if _, err := e.TeamSubjects(ctx, v); !errors.Is(err, run.ErrApplied) || !strings.Contains(err.Error(), "run 'jsm-ops-migrator plan' to read what changed since") {
		t.Errorf("after the run: %v", err)
	}
	w.wait(1)
	next := w.plan(e).Version
	if got, err := e.TeamSubjects(ctx, next); err != nil || len(got) != 1 || got[0].Linked == "" {
		t.Errorf("the next plan's subjects: %+v, %v", got, err)
	}
}

// How many teams wait for the operator's choice is kept in clear with the
// plan version, so the menu and the next-step hint can say so without the
// workspace's key.
func TestThePlanKeepsHowManyTeamsWaitForAChoice(t *testing.T) {
	ctx := context.Background()
	w := newWorkspace(t)
	step := newStep("teams", &remote{objects: map[string]int{}})
	undecided := []string{"T1", "T3"}
	step.plan = func(run.PlanInput) (run.Planned, error) {
		var p run.Planned
		for _, id := range []string{"T1", "T2", "T3"} {
			p.Items = append(p.Items, review.Item{Key: "teams/" + id, Action: review.Manual, Summary: "Team " + id, PagerDuty: pdRef(id)})
		}
		for _, id := range undecided {
			p.Messages = append(p.Messages, messages.Message{Class: messages.Warning, Code: review.TeamUndecided, Item: "teams/" + id, Text: "The name is taken."})
		}
		p.Messages = append(p.Messages, messages.Message{Class: messages.Warning, Code: "team_name_taken", Item: "teams/T2", Text: "Two teams look the same."})
		return p, nil
	}
	e := w.engine(step)
	if v := w.plan(e).Version; v.Plan.UndecidedTeams() != 2 {
		t.Fatalf("the plan counts %d", v.Plan.UndecidedTeams())
	}
	if s, err := run.ReadStatus(ctx, w.ws); err != nil || s.Plan == nil || s.Plan.UndecidedTeams != 2 {
		t.Fatalf("status %+v, %v", s.Plan, err)
	}
	// A plan from before the count was kept gets it when the same plan is
	// made again, which writes no new version.
	if _, err := w.st.DB().ExecContext(ctx, `UPDATE plan_versions SET undecided_teams = NULL`); err != nil {
		t.Fatal(err)
	}
	if s, err := run.ReadStatus(ctx, w.ws); err != nil || s.Plan.UndecidedTeams != 0 {
		t.Fatalf("an older plan: %+v, %v", s.Plan, err)
	}
	w.wait(1)
	if res := w.plan(e); !res.Unchanged {
		t.Fatal("the same plan made a new version")
	}
	if s, err := run.ReadStatus(ctx, w.ws); err != nil || s.Plan.Version != 1 || s.Plan.UndecidedTeams != 2 {
		t.Fatalf("the older plan, made again: %+v, %v", s.Plan, err)
	}
	undecided = nil
	w.wait(1)
	w.plan(e)
	if s, err := run.ReadStatus(ctx, w.ws); err != nil || s.Plan == nil || s.Plan.Version != 2 || s.Plan.UndecidedTeams != 0 {
		t.Fatalf("once chosen: %+v, %v", s.Plan, err)
	}
}
