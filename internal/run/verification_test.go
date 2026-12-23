package run_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

func TestReadinessDefersOnlyItsDependentsAcrossResume(t *testing.T) {
	w := newWorkspace(t)
	s := newStep("users", &remote{objects: map[string]int{}})
	s.plan = func(run.PlanInput) (run.Planned, error) {
		return run.Planned{Items: []review.Item{
			{Key: "users/check", Action: review.Verify, PagerDuty: pdRef("P1")},
			{Key: "users/dependent", Action: review.Create, DependsOn: []string{"users/check"}},
			{Key: "users/independent", Action: review.Create},
		}}, nil
	}
	s.errs["users/check"] = errors.New("temporary lookup failure")
	e := w.engine(s)
	r := w.apply(e, w.plan(e).Version)
	got := states(r.Record)
	if r.Info.State != review.Interrupted || r.Info.Written != 1 || got["users/check"] != review.Pending || got["users/dependent"] != review.Pending || got["users/independent"] != review.Done {
		t.Fatalf("first pass: %+v, %v", r.Info, got)
	}
	w.reopen()
	delete(s.errs, "users/check")
	r = w.resume(w.engine(s))
	if r.Info.State != review.Completed || r.Info.Written != 3 || s.remote.objects["users/independent"] != 1 || s.deps["users/dependent"]["users/check"].JSM == nil {
		t.Fatalf("resumed: %+v", r.Info)
	}
}

type liveCheckStep struct {
	*fakeStep
	checks  int
	decline bool
}

func (*liveCheckStep) RecheckOnResume(it review.Item) bool { return it.Key == "test/check" }

func (s *liveCheckStep) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	if it.Action == review.Verify {
		s.checks++
		if s.decline {
			return run.Outcome{Declined: true}, nil
		}
	}
	return s.fakeStep.Apply(ctx, it, deps)
}

func liveStep() *liveCheckStep {
	s := &liveCheckStep{fakeStep: newStep("test", &remote{objects: map[string]int{}})}
	s.plan = func(run.PlanInput) (run.Planned, error) {
		return run.Planned{Items: []review.Item{
			{Key: "test/check", Action: review.Verify, PagerDuty: pdRef("source")},
			{Key: "test/first", Action: review.Create, DependsOn: []string{"test/check"}},
			{Key: "test/second", Action: review.Create, DependsOn: []string{"test/check"}},
		}}, nil
	}
	return s
}

func TestLiveVerificationOnResume(t *testing.T) {
	for _, mode := range []string{"pass", "decline", "retry", "skip"} {
		t.Run(mode, func(t *testing.T) {
			w := newWorkspace(t)
			s := liveStep()
			e := w.engine(s)
			stop := make(chan struct{})
			e.Interrupted = stop
			s.during = func(it review.Item) {
				if it.Key == "test/check" {
					close(stop)
				}
			}
			if r := w.apply(e, w.plan(e).Version); r.Info.State != review.Paused || s.checks != 1 {
				t.Fatal(r.Record)
			}
			s.during = nil
			w.reopen()
			e = w.engine(s)
			s.decline = mode == "decline"
			if mode == "retry" || mode == "skip" {
				s.errs["test/check"] = errors.New("temporary read error")
			}
			r := w.resume(e)
			wantChecks := 2
			if mode == "retry" || mode == "skip" {
				if r.Info.State != review.Interrupted || states(r.Record)["test/check"] != review.Pending || s.checks != 2 || len(s.remote.objects) != 1 {
					t.Fatalf("failed recheck must hold both creates: %+v", r.Record)
				}
				if mode == "skip" {
					var err error
					r, err = e.ResumeWithSkips(t.Context(), nil, []string{"test/check"})
					if err != nil {
						t.Fatal(err)
					}
				} else {
					delete(s.errs, "test/check")
					r = w.resume(e)
					wantChecks++
				}
			}
			wantState, writes := review.Done, 1
			if mode == "decline" || mode == "skip" {
				wantState, writes = review.Declined, 0
			}
			if r.Info.State != review.Completed || s.checks != wantChecks || states(r.Record)["test/check"] != wantState {
				t.Fatalf("checks=%d record=%+v", s.checks, r.Record)
			}
			for _, key := range []string{"test/first", "test/second"} {
				if states(r.Record)[key] != wantState || s.remote.objects[key] != writes {
					t.Errorf("%s: writes=%v record=%+v", key, s.remote.objects, r.Record)
				}
			}
		})
	}
}

func TestLiveVerificationHeldForLookup(t *testing.T) {
	w := newWorkspace(t)
	s := liveStep()
	s.errs["test/first"] = httperr.ErrUnknownOutcome
	s.found["test/first"] = run.Lookup{Outcome: run.LookupNotFound}
	e := w.engine(s)
	stop := make(chan struct{})
	e.Interrupted = stop
	s.during = func(it review.Item) {
		if it.Key == "test/first" {
			close(stop)
		}
	}
	if r := w.apply(e, w.plan(e).Version); r.Info.State != review.Paused || states(r.Record)["test/first"] != review.Unknown {
		t.Fatal(r.Record)
	}
	s.during, e.Interrupted = nil, nil
	for _, resolved := range []bool{false, true} {
		s.honest = resolved
		r := w.resume(e)
		held, _, note := entryOf(t, r.Record, "test/second")
		if r.Info.State != review.Interrupted || held.State != review.Pending || held.Attempts != 0 || s.checks != 1 || s.remote.objects["test/second"] != 0 {
			t.Fatalf("lookup lost its original check: %+v", r.Record)
		}
		if !strings.Contains(note, "test/first") || !strings.Contains(note, "test/check") || !strings.Contains(strings.ToLower(note), "resume") {
			t.Errorf("missing reason to resume after lookup: %+v", held)
		}
	}
	r := w.resume(e)
	done, _, note := entryOf(t, r.Record, "test/second")
	if r.Info.State != review.Completed || done.State != review.Done || note != "" || s.checks != 2 || s.remote.objects["test/first"] != 1 || s.remote.objects["test/second"] != 1 {
		t.Fatalf("checks=%d writes=%v record=%+v", s.checks, s.remote.objects, r.Record)
	}
}
