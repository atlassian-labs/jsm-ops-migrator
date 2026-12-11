package run_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// settingsStep is a step the engine asks about its calls, as it asks the
// steps whose calls depend on a setting of the command. It keeps the keys
// it was asked about, and refuses every call while refuse is set.
type settingsStep struct {
	*fakeStep
	refuse bool
	asked  []string
}

func (s *settingsStep) CheckItemConfig(it review.Item) error {
	s.asked = append(s.asked, it.Key)
	if s.refuse {
		return errors.New("the settings of this command rule the call out")
	}
	return nil
}

// refusedBySettings reports whether err is the step's refusal, as the
// engine hands it on: about the plan version, and with the exit code of a
// plan that does not fit the command.
func refusedBySettings(err error) bool {
	return err != nil && messagesExit(err) == messages.ExitValidationFailed &&
		strings.Contains(err.Error(), "plan v1: the settings of this command rule the call out")
}

// Before a run exists every call of the plan is still to be made, so the
// step is asked about each of them, for apply and for the review of the
// user mappings alike, and about no item that makes no call. A refusal
// stops apply before the run is started: the plan version is not used up.
func TestAStepIsAskedAboutEveryCallOfAPlanThatHasNoRun(t *testing.T) {
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := &settingsStep{fakeStep: newStep("teams", r)}
	teams.plan = func(run.PlanInput) (run.Planned, error) {
		return run.Planned{Items: []review.Item{
			{Key: "teams/T1", Action: review.Create, Summary: "Create team T1", PagerDuty: pdRef("T1")},
			{Key: "teams/T2", Action: review.Map, Summary: "Map team T2", PagerDuty: pdRef("T2"), JSM: pdRef("jsm-there")},
			{Key: "teams/T3", Action: review.Update, Summary: "Update team T3", PagerDuty: pdRef("T3"), JSM: pdRef("jsm-teams/T3")},
			{Key: "teams/check", Action: review.Verify, Summary: "Check the account of P1", PagerDuty: pdRef("P1")},
			{Key: "teams/T4", Action: review.Skip, Summary: "Leave team T4 out", PagerDuty: pdRef("T4")},
		}}, nil
	}
	ctx := context.Background()
	e := w.engine(teams)
	v := w.plan(e).Version
	calls := []string{"teams/T1", "teams/T3", "teams/check"}
	for name, check := range map[string]func(context.Context, *run.PlanVersion) error{
		"apply": e.CheckPlanSteps, "the review of the user mappings": e.CheckPlanRead,
	} {
		teams.refuse, teams.asked = false, nil
		if err := check(ctx, v); err != nil || !slices.Equal(teams.asked, calls) {
			t.Errorf("%s asked about %v, want %v: %v", name, teams.asked, calls, err)
		}
		teams.refuse = true
		if err := check(ctx, v); !refusedBySettings(err) {
			t.Errorf("%s with settings the step refuses: %v", name, err)
		}
	}

	if _, err := e.Apply(ctx, v, confirmation(v)); !refusedBySettings(err) {
		t.Fatalf("apply with settings the step refuses: %v", err)
	}
	if made, err := e.RunOf(ctx, v.Version); err != nil || made != nil {
		t.Errorf("the refused apply left run %+v, %v", made, err)
	}
	if len(teams.applied) != 0 {
		t.Errorf("the refused apply made calls %v", teams.applied)
	}
	teams.refuse = false
	allDone(t, w.apply(e, v))
}

// A resume asks the step about the calls it still has work for, which the
// journal names: the ones that were never sent, and the ones that were sent
// and have no result, which it looks up, checks again or sends again. An
// item that has its result is the step's no more, whether it ended done,
// failed or declined, so the settings of the resume have no say about it.
func TestAResumeAsksAStepAboutTheCallsWithoutAResult(t *testing.T) {
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := &settingsStep{fakeStep: newStep("teams", r)}
	item := func(key string, action review.Action, after ...string) review.Item {
		it := review.Item{Key: "teams/" + key, Action: action, Summary: "Take " + key, PagerDuty: pdRef(key), DependsOn: after}
		if action == review.Update {
			it.JSM = pdRef("jsm-teams/" + key)
		}
		return it
	}
	teams.plan = func(run.PlanInput) (run.Planned, error) {
		return run.Planned{Items: []review.Item{
			item("done", review.Create),
			item("failed", review.Create),
			item("declined", review.Create, "teams/failed"),
			item("lost-create", review.Create),
			item("lost-update", review.Update),
			item("check", review.Verify),
			item("in-flight", review.Create),
			item("unsent", review.Create),
		}}, nil
	}
	lost := fmt.Errorf("POST /v1/teams: %w: %w", httperr.ErrUnknownOutcome, httperr.ErrUnavailable)
	teams.errs["teams/failed"] = fmt.Errorf("POST /v1/teams: %w", httperr.ErrInvalid)
	teams.errs["teams/lost-create"], teams.errs["teams/lost-update"] = lost, lost
	teams.errs["teams/check"] = errors.New("the account is not ready yet")
	ctx := context.Background()
	e := w.engine(teams)
	// The command ends while a create is in flight, so the items after it
	// are never taken.
	e.CrashAt(func(at run.CrashPoint, key string) bool { return at == run.CrashPoints[1] && key == "teams/in-flight" })
	v := w.plan(e).Version
	stopped, err := e.Apply(ctx, v, confirmation(v))
	if !errors.Is(err, run.ErrCrashed) {
		t.Fatalf("apply: %v", err)
	}
	// What the journal holds, as the run record shows it: a call in flight
	// is unknown there, and an item that was not taken is pending, as a
	// readiness check that waits is.
	journal := map[string]review.EntryState{
		"teams/done": review.Done, "teams/failed": review.Failed, "teams/declined": review.Declined,
		"teams/lost-create": review.Unknown, "teams/lost-update": review.Unknown, "teams/check": review.Pending,
		"teams/in-flight": review.Unknown, "teams/unsent": review.Pending,
	}
	if got := states(stopped.Record); !maps(got, journal) {
		t.Fatalf("the run left %v, want %v", got, journal)
	}
	w.reopen()
	e = w.engine(teams)
	unfinished, err := e.CheckResume(ctx)
	if err != nil {
		t.Fatal(err)
	}

	teams.asked = nil
	want := []string{"teams/lost-create", "teams/lost-update", "teams/check", "teams/in-flight", "teams/unsent"}
	if err := e.CheckResumeSteps(ctx, unfinished); err != nil || !slices.Equal(teams.asked, want) {
		t.Errorf("the resume asked about %v, want %v: %v", teams.asked, want, err)
	}

	// Refused, the resume does nothing at all: no call, and no lookup.
	teams.refuse = true
	applied, looked := slices.Clone(teams.applied), slices.Clone(teams.looked)
	if err := e.CheckResumeSteps(ctx, unfinished); !refusedBySettings(err) {
		t.Errorf("the check of a resume the step refuses: %v", err)
	}
	if _, err := e.Resume(ctx); !refusedBySettings(err) {
		t.Errorf("a resume the step refuses: %v", err)
	}
	if !slices.Equal(teams.applied, applied) || !slices.Equal(teams.looked, looked) {
		t.Errorf("the refused resume called the step: calls %v, lookups %v", teams.applied, teams.looked)
	}
}

// A command that ends after the last answer is recorded leaves a run that
// is unfinished and has nothing left to send. The step is not asked about
// calls that all have their result, so settings it would refuse a call
// under do not keep the run from ending, and a new plan from being made.
func TestARunWithEveryResultRecordedEndsWhateverTheSettingsAre(t *testing.T) {
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := &settingsStep{fakeStep: newStep("teams", r)}
	teams.plan = teamsPlan("T1", "T2")
	ctx := context.Background()
	e := w.engine(teams)
	e.CrashAt(func(at run.CrashPoint, key string) bool { return at == run.CrashPoints[3] && key == "teams/T2" })
	v := w.plan(e).Version
	if _, err := e.Apply(ctx, v, confirmation(v)); !errors.Is(err, run.ErrCrashed) {
		t.Fatalf("apply: %v", err)
	}
	w.reopen()
	if u, err := w.engine(teams).Unfinished(ctx); err != nil || u == nil {
		t.Fatalf("the run is not unfinished: %+v, %v", u, err)
	}

	// The build still needs the step of every call, as before: the run's
	// record and its JSM read are that step's too.
	if _, err := w.engine(newStep("users", r)).Resume(ctx); !errors.Is(err, run.ErrUnknownStep) {
		t.Errorf("a resume without the step of calls that have their result: %v", err)
	}

	teams.refuse, teams.asked = true, nil
	allDone(t, w.resume(w.engine(teams)))
	if len(teams.asked) != 0 {
		t.Errorf("the resume asked about %v, which all have their result", teams.asked)
	}
	once(t, r, "teams/T1", "teams/T2")
	if u, err := w.engine(teams).Unfinished(ctx); err != nil || u != nil {
		t.Errorf("after the resume: unfinished %+v, %v", u, err)
	}
}

// A journal that cannot be read names no call that has its result, so the
// step is asked about every call, as before a run. The check does not fail
// on the journal itself: the resume does, and reports the error with the
// run it is about, where the check's error would name neither.
func TestAResumeAsksAboutEveryCallWhenTheJournalCannotBeRead(t *testing.T) {
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := &settingsStep{fakeStep: newStep("teams", r)}
	teams.plan = teamsPlan("T1", "T2")
	ctx := context.Background()
	e := w.engine(teams)
	e.CrashAt(func(at run.CrashPoint, key string) bool { return at == run.CrashPoints[3] && key == "teams/T1" })
	v := w.plan(e).Version
	if _, err := e.Apply(ctx, v, confirmation(v)); !errors.Is(err, run.ErrCrashed) {
		t.Fatalf("apply: %v", err)
	}
	if _, err := w.st.DB().ExecContext(ctx, `UPDATE journal SET started_at = 'not a time'`); err != nil {
		t.Fatal(err)
	}
	w.reopen()
	e = w.engine(teams)
	unfinished, err := e.CheckResume(ctx)
	if err != nil {
		t.Fatal(err)
	}

	teams.asked = nil
	if err := e.CheckResumeSteps(ctx, unfinished); err != nil || !slices.Equal(teams.asked, []string{"teams/T1", "teams/T2"}) {
		t.Errorf("the check asked about %v, want both calls: %v", teams.asked, err)
	}
	res, err := e.Resume(ctx)
	if err == nil || !strings.Contains(err.Error(), "reading run journal") || res.Info.ID != unfinished.Run.ID {
		t.Errorf("the resume reported run %q: %v", res.Info.ID, err)
	}
	once(t, r, "teams/T1")

	teams.refuse = true
	if err := e.CheckResumeSteps(ctx, unfinished); !refusedBySettings(err) {
		t.Errorf("the check with settings the step refuses: %v", err)
	}

	// A command that was stopped could not read the journal either, and
	// that is no word on the journal: the step is not asked, so its
	// refusal is not what such a command ends with.
	stopped, stop := context.WithCancel(ctx)
	stop()
	teams.asked = nil
	if err := e.CheckResumeSteps(stopped, unfinished); !errors.Is(err, context.Canceled) || len(teams.asked) != 0 {
		t.Errorf("the check of a command that was stopped asked about %v: %v", teams.asked, err)
	}
}
