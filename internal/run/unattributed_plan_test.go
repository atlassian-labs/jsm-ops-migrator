package run_test

import (
	"context"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// planReusingJSM plans as plan --only pagerduty does: from a new PagerDuty
// read and the latest JSM read the workspace has.
func (w *workspace) planReusingJSM(e *run.Engine) *run.PlanVersion {
	w.t.Helper()
	ctx := context.Background()
	pd, err := e.Read(ctx, review.PagerDuty)
	if err != nil {
		w.t.Fatal(err)
	}
	jsm, err := e.LatestRead(ctx, review.JSM)
	if err != nil || jsm == nil {
		w.t.Fatalf("the latest JSM read: %v, %v", jsm, err)
	}
	res, err := e.Plan(ctx, pd, jsm)
	if err != nil {
		w.t.Fatal(err)
	}
	return res.Version
}

// blockersAbout are the codes of the plan's blockers about the item key.
func blockersAbout(v *run.PlanVersion, key string) string {
	var codes []string
	for _, m := range v.Plan.Messages {
		if m.Class == messages.Blocker && m.Item == key {
			codes = append(codes, m.Code)
		}
	}
	return strings.Join(codes, " ")
}

// skipLostCreate plans and applies with a step that loses the answer to the
// create of key, and ends the run by the operator's skip of that create,
// which the lookup at that time has to record under code.
func (w *workspace) skipLostCreate(e *run.Engine, key, code string) {
	w.t.Helper()
	w.apply(e, w.plan(e).Version)
	w.wait(run.ResendAfter)
	res, err := e.Resume(context.Background(), key)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, codes, _ := entryOf(w.t, res.Record, key); res.Info.State != review.Completed || codes != "manual_task "+code+"; " {
		w.t.Fatalf("the skip: run %s, %s", res.Info.State, codes)
	}
}

// The skip of a create beside objects the lookup cannot attribute saves no
// link, and the latest JSM read is one from before the run, without those
// objects. A plan that reuses it, as plan --only pagerduty does, sees
// neither, and plans the create again: sent, it makes the object a second
// time, or beside someone else's. So that create is blocked until JSM is
// read again, and in a plan from a new JSM read the step decides.
func TestACreateLeftBesideUnattributedObjectsIsBlockedInAPlanFromAnEarlierJSMRead(t *testing.T) {
	ctx := context.Background()
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := newStep("teams", r)
	teams.plan = teamsPlan("T1", "T2", "T3")
	const key, lost, made = "teams/T1", "teams/T2", "teams/T3"
	teams.errs[key], teams.errs[lost] = httperr.ErrUnknownOutcome, httperr.ErrUnknownOutcome
	teams.found[key] = unattributed
	// The other lost create made nothing, and its skip left nothing behind.
	teams.found[lost] = run.Lookup{Outcome: run.LookupNotFound}
	e := w.engine(teams)
	first := w.apply(e, w.plan(e).Version)
	w.wait(run.ResendAfter)
	res, err := e.Resume(ctx, key, lost)
	if err != nil {
		t.Fatal(err)
	}
	_, skipped, _ := entryOf(t, res.Record, key)
	_, missed, _ := entryOf(t, res.Record, lost)
	if res.Info.State != review.Completed || skipped != "manual_task create_skipped_unattributed; " || missed != "manual_task create_skipped; " {
		t.Fatalf("the skips: run %s, %s and %s", res.Info.State, skipped, missed)
	}

	// The reused read is the one the run compared with.
	stale := w.planReusingJSM(e)
	if stale.JSMRead != first.Info.JSMRead || stale.Blockers != 1 || blockersAbout(stale, key) != "jsm_read_older_than_skip" ||
		blockersAbout(stale, lost) != "" || stale.Calls != 2 {
		t.Fatalf("the plan from JSM read %d, which the run compared with (%d): %d blockers, %q about the create, %d calls",
			stale.JSMRead, first.Info.JSMRead, stale.Blockers, blockersAbout(stale, key), stale.Calls)
	}
	for _, m := range stale.Plan.Messages {
		if m.Code == "jsm_read_older_than_skip" && !strings.Contains(m.Text, "Run plan again without --only, or with --only jsm, so that JSM is read again.") {
			t.Errorf("the blocker does not say how JSM is read again: %s", m.Text)
		}
	}
	if _, err := e.Apply(ctx, stale, confirmation(stale)); messagesExit(err) != messages.ExitBlocked {
		t.Fatalf("applying the blocked plan: %v", err)
	}
	once(t, r, key, lost, made)

	// A new JSM read can hold the objects, so the step decides from it, and
	// so does a later plan that reuses that read.
	fresh := w.plan(e).Version
	if fresh.JSMRead <= first.Info.JSMRead || fresh.Blockers != 0 || fresh.Calls != 2 {
		t.Fatalf("the plan from the new JSM read %d: %d blockers, %q about the create, %d calls",
			fresh.JSMRead, fresh.Blockers, blockersAbout(fresh, key), fresh.Calls)
	}
	if again := w.planReusingJSM(e); again.JSMRead != fresh.JSMRead || again.Blockers != 0 {
		t.Fatalf("the plan that reuses the new JSM read %d: built from %d with %d blockers", fresh.JSMRead, again.JSMRead, again.Blockers)
	}
}

// The block is for the create that would be sent beside those objects. A
// plan from the earlier read that no longer makes the object, here because
// the step maps the team to one the operator named, sends nothing beside
// them and is not held up.
func TestOnlyACreateIsBlockedInAPlanFromAnEarlierJSMRead(t *testing.T) {
	w := newWorkspace(t)
	teams := newStep("teams", &remote{objects: map[string]int{}})
	teams.plan = teamsPlan("T1")
	const key = "teams/T1"
	teams.errs[key] = httperr.ErrUnknownOutcome
	teams.found[key] = unattributed
	e := w.engine(teams)
	w.skipLostCreate(e, key, "create_skipped_unattributed")
	// The skipped create is the only entry of the run's journal.
	if stale := w.planReusingJSM(e); stale.Blockers != 1 || blockersAbout(stale, key) != "jsm_read_older_than_skip" {
		t.Fatalf("the create planned from the earlier read: %d blockers, %q about it", stale.Blockers, blockersAbout(stale, key))
	}
	teams.plan = func(run.PlanInput) (run.Planned, error) {
		return run.Planned{Items: []review.Item{{Key: key, Action: review.Map, Summary: "Map team T1", PagerDuty: pdRef("T1"), JSM: pdRef("jsm-named")}}}, nil
	}
	if mapped := w.planReusingJSM(e); mapped.Blockers != 0 || mapped.Calls != 0 || mapped.Plan.Items[0].Action != review.Map {
		t.Fatalf("the map planned from the earlier read: %d blockers, %q about it, items %+v", mapped.Blockers, blockersAbout(mapped, key), mapped.Plan.Items)
	}
}

// A create skipped after a lookup that found nothing left no objects
// behind, so a plan from the earlier read plans it again as before.
func TestACreateSkippedAfterAMissIsPlannedAgainFromAnEarlierJSMRead(t *testing.T) {
	w := newWorkspace(t)
	teams := newStep("teams", &remote{objects: map[string]int{}})
	teams.plan = teamsPlan("T1")
	const key = "teams/T1"
	teams.errs[key] = httperr.ErrUnknownOutcome
	teams.found[key] = run.Lookup{Outcome: run.LookupNotFound}
	e := w.engine(teams)
	w.skipLostCreate(e, key, "create_skipped")
	if next := w.planReusingJSM(e); next.Blockers != 0 || next.Calls != 1 || next.Plan.Items[0].Action != review.Create {
		t.Fatalf("the plan after a skip beside nothing: %d blockers, %d calls", next.Blockers, next.Calls)
	}
}
