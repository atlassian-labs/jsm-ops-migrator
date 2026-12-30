package run_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

type receiptStep struct{ *fakeStep }

func (s receiptStep) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	out, err := s.fakeStep.Apply(ctx, it, deps)
	out.Receipt = []byte("private-" + it.Key)
	return out, err
}

func TestReceiptBelongsToTheSuccessfulAttempt(t *testing.T) {
	w := newWorkspace(t)
	s := receiptStep{newStep("teams", &remote{objects: map[string]int{}})}
	s.plan = teamsPlan("T1", "T2")
	s.errs["teams/T2"] = errors.New("refused")
	e := w.engine(s)
	w.apply(e, w.plan(e).Version)
	w.reopen()
	var sealed []byte
	if err := w.st.DB().QueryRow("SELECT receipt FROM journal WHERE item_key = 'teams/T1'").Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if len(sealed) == 0 || bytes.Contains(sealed, []byte("private-")) {
		t.Fatal("missing or unsealed receipt")
	}
	s.plan = func(in run.PlanInput) (run.Planned, error) {
		if got := in.Mappings.LatestAttempt("teams/T1"); string(got.Receipt) != "private-teams/T1" {
			t.Fatalf("receipt lost after reopening workspace: %+v", got)
		}
		if got := in.Mappings.LatestAttempt("teams/T2"); got.State != review.Failed || len(got.Receipt) != 0 {
			t.Fatalf("failed call has a receipt: %+v", got)
		}
		return run.Planned{}, nil
	}
	w.plan(w.engine(s))
}

func TestLookupCannotReconstructAnEnablementReceipt(t *testing.T) {
	w := newWorkspace(t)
	s := receiptStep{newStep("teams", &remote{objects: map[string]int{}})}
	s.honest = true
	const key = "teams/T1/operations"
	s.plan = func(run.PlanInput) (run.Planned, error) {
		return run.Planned{Items: []review.Item{{Key: key, Action: review.Create}}}, nil
	}
	e := w.engine(s)
	v := w.plan(e).Version
	e.CrashAt(func(at run.CrashPoint, k string) bool { return at == run.CrashPoints[2] && k == key })
	if _, err := e.Apply(t.Context(), v, confirmation(v)); !errors.Is(err, run.ErrCrashed) {
		t.Fatal(err)
	}
	w.reopen()
	w.wait(run.ResendAfter)
	allDone(t, w.resume(w.engine(s)))
	once(t, s.remote, key)
	s.plan = func(in run.PlanInput) (run.Planned, error) {
		if got := in.Mappings.LatestAttempt(key); got.State != review.Done || len(got.Receipt) != 0 {
			t.Fatalf("lookup should establish success without ownership: %+v", got)
		}
		return run.Planned{}, nil
	}
	w.plan(w.engine(s))
}

func TestObservedUpdateAfterCrashIsEvidenceOnly(t *testing.T) {
	for _, mode := range []string{"mismatch", "unconfirmed again", "not applied"} {
		t.Run(mode, func(t *testing.T) { testObservedUpdate(t, mode) })
	}
}

func testObservedUpdate(t *testing.T, mode string) {
	w := newWorkspace(t)
	s := newStep("teams", &remote{objects: map[string]int{}})
	const key = "teams/T1/update"
	parent := review.Ref{Type: "team", ID: "J1"}
	s.plan = func(run.PlanInput) (run.Planned, error) {
		return run.Planned{Items: []review.Item{
			{Key: key, Action: review.Update, PagerDuty: pdRef("T1"), JSM: &parent},
			{Key: "teams/depends", Action: review.Create, DependsOn: []string{key}},
			{Key: "teams/independent", Action: review.Create},
		}}, nil
	}
	e := w.engine(s)
	v := w.plan(e).Version
	e.CrashAt(func(point run.CrashPoint, k string) bool { return k == key && point == run.CrashPoints[2] })
	if _, err := e.Apply(t.Context(), v, confirmation(v)); !errors.Is(err, run.ErrCrashed) {
		t.Fatal(err)
	}
	w.reopen()
	want := parent
	if mode == "mismatch" {
		s.found[key] = run.Lookup{Outcome: run.LookupMismatch, UpdateObserved: true, Note: "Update observed with conflicting evidence."}
	} else {
		s.found[key] = run.Lookup{Outcome: run.LookupUnconfirmed, UpdateObserved: true, Note: "Update observed, child verification pending."}
		early := w.resume(w.engine(s))
		if early.Info.State != review.Interrupted || states(early.Record)[key] != review.Unknown {
			t.Fatalf("settled too early: %+v", early.Record)
		}
		w.reopen()
		w.wait(10 * time.Minute)
		s.found[key] = run.Lookup{Outcome: run.LookupUnconfirmed, Note: "Cannot read the target."}
		if mode == "not applied" {
			s.found[key] = run.Lookup{Outcome: run.LookupNotApplied, Note: "The target is unchanged."}
			want = review.Ref{}
		}
	}
	e = w.engine(s)
	res := w.resume(e)
	got := states(res.Record)
	if got[key] != review.Failed || got["teams/depends"] != review.Declined || s.deps["teams/depends"][key].JSM != nil {
		t.Fatalf("partial result authorized a dependent: %v", got)
	}
	once(t, s.remote, key, "teams/independent")
	w.reopen()
	s.plan = func(in run.PlanInput) (run.Planned, error) {
		a := in.Mappings.LatestAttempt("teams/T1/other", key)
		if a.State != review.Failed || a.JSM != want || a.PlanVersion != v.Version || a.RunID != res.Info.ID || a.JSMRead != res.Info.JSMRead {
			t.Fatalf("wrong observation: %+v, want target %+v", a, want)
		}
		if _, ok := in.Mappings.Find(*pdRef("T1"), parent.Type); ok {
			t.Fatal("failed update created a mapping")
		}
		return run.Planned{}, nil
	}
	w.plan(w.engine(s))
}

// A plan can be built from a JSM read that is older than a link: plan
// --only pagerduty takes the latest JSM read there is, and after a run that
// is one from before the run. The object the run made is not in it, and a
// step that took that for an object that is gone would make it a second
// time. So a link names the JSM read its run compares with, and a read up
// to that one is known to be too old to hold what the run made.
func TestALinkNamesTheJSMReadOfTheRunThatWroteIt(t *testing.T) {
	ctx := context.Background()
	w := newWorkspace(t)
	s := newStep("teams", &remote{objects: map[string]int{}})
	s.plan = teamsPlan("T1")
	e := w.engine(s)
	v := w.plan(e).Version
	// The same plan made again leaves a newer JSM read behind, and the run
	// compares with that one, not with the read its plan was built from.
	if again := w.plan(e); !again.Unchanged {
		t.Fatalf("the second plan is a new version: %+v", again.Version)
	}
	created := w.apply(e, v)
	if created.Record.State != review.Completed || created.Info.JSMRead <= v.JSMRead {
		t.Fatalf("the run is %s and compares with read %d; its plan was built from read %d", created.Record.State, created.Info.JSMRead, v.JSMRead)
	}

	var link run.Mapping
	links := 0
	s.plan = func(in run.PlanInput) (run.Planned, error) {
		links = in.Mappings.Len()
		for l := range in.Mappings.All() {
			link = l
		}
		return teamsPlan("T1")(in)
	}
	mapped := w.plan(e).Version
	if links != 1 || link.Item != "teams/T1" || link.NewerThanJSMRead != created.Info.JSMRead {
		t.Fatalf("the link a create wrote: %+v of %d, want the read of its run, %d", link, links, created.Info.JSMRead)
	}
	// The read of the plan that now maps the team was made after the run:
	// it has a higher ID, so it is not taken for one from before the link.
	if mapped.JSMRead <= link.NewerThanJSMRead {
		t.Fatalf("the plan after the run was built from read %d, and the link is newer than read %d", mapped.JSMRead, link.NewerThanJSMRead)
	}

	// A run that writes the link again, with a map, is the one it names
	// from then on. That a run once made the object is kept beside it.
	if mapped.Plan.Items[0].Action != review.Map {
		t.Fatalf("the next plan has %+v", mapped.Plan.Items)
	}
	again := w.apply(e, mapped)
	if again.Record.State != review.Completed || again.Info.JSMRead <= created.Info.JSMRead {
		t.Fatalf("the second run is %s and compares with read %d, the first with %d", again.Record.State, again.Info.JSMRead, created.Info.JSMRead)
	}
	w.plan(e)
	if links != 1 || link.NewerThanJSMRead != again.Info.JSMRead || !link.Called {
		t.Errorf("the link after a run that mapped it: %+v, want the read of that run, %d", link, again.Info.JSMRead)
	}

	// The store refuses to drop a run that a link names, and nothing drops
	// a run, so only a state.db changed from outside has a link without
	// its run. It is still a link, which keeps the next plan from making
	// the team again, and no read is known to be older than it.
	conn, err := w.st.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`PRAGMA foreign_keys = OFF`, `DELETE FROM runs`, `PRAGMA foreign_keys = ON`} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	last := w.plan(e).Version
	if links != 1 || link.JSM.ID != "jsm-teams/T1" || link.NewerThanJSMRead != 0 {
		t.Errorf("the link whose run is gone: %+v of %d, want it kept with read 0", link, links)
	}
	if last.Plan.Items[0].Action != review.Map {
		t.Errorf("the plan from a link whose run is gone: %+v", last.Plan.Items)
	}
}

func TestCleanupCrashAfterEachWrite(t *testing.T) {
	keys := []string{"team_defaults/T1", "team_defaults/T1/escalation", "team_defaults/T1/schedule"}
	for _, crash := range keys {
		t.Run(crash, func(t *testing.T) {
			w := newWorkspace(t)
			s := newStep("team_defaults", &remote{objects: map[string]int{}})
			s.honest = true
			s.plan = func(run.PlanInput) (run.Planned, error) {
				var p run.Planned
				for i, k := range keys {
					action := review.Delete
					if i == 0 {
						action = review.Update
					}
					p.Items = append(p.Items, review.Item{Key: k, Action: action, JSM: &review.Ref{Type: "team", ID: "jsm-" + k}, DependsOn: keys[:i]})
				}
				return p, nil
			}
			e := w.engine(s)
			v := w.plan(e).Version
			e.CrashAt(func(point run.CrashPoint, key string) bool { return key == crash && point == run.CrashPoints[2] })
			if _, err := e.Apply(t.Context(), v, confirmation(v)); !errors.Is(err, run.ErrCrashed) {
				t.Fatal(err)
			}
			w.reopen()
			w.wait(run.ResendAfter)
			allDone(t, w.resume(w.engine(s)))
			once(t, s.remote, keys...)
			if len(s.looked) != 1 || s.looked[0] != crash {
				t.Fatalf("lookups %v after crash at %s", s.looked, crash)
			}
		})
	}
}
