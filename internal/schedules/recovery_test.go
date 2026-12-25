package schedules

import (
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// Exercise the same pairing of a new snapshot with the last saved one as plan --only.
func planReadingOnly(t *testing.T, engine *run.Engine, side review.Side) *run.PlanVersion {
	t.Helper()
	ctx := t.Context()
	if _, err := engine.Read(ctx, side); err != nil {
		t.Fatal(err)
	}
	pd, err := engine.LatestRead(ctx, review.PagerDuty)
	if err != nil || pd == nil {
		t.Fatal("no PagerDuty read", err)
	}
	jsm, err := engine.LatestRead(ctx, review.JSM)
	if err != nil || jsm == nil {
		t.Fatal("no JSM read", err)
	}
	result, err := engine.Plan(ctx, pd, jsm)
	if err != nil {
		t.Fatal(err)
	}
	return result.Version
}

func requireFreshReads(t *testing.T, v *run.PlanVersion, source string) {
	t.Helper()
	key := scheduleKey(source)
	for _, it := range v.Plan.Items {
		if it.Key == key && it.Action != review.Manual || strings.HasPrefix(it.Key, key+"/") {
			t.Fatalf("offered %s %s with stale reads PD %d, JSM %d", it.Action, it.Key, v.PagerDutyRead, v.JSMRead)
		}
	}
	if !slices.ContainsFunc(v.Plan.Messages, func(m messages.Message) bool {
		return m.Item == key && strings.Contains(m.Text, "without --only")
	}) {
		t.Fatalf("missing refresh guidance: %v", v.Plan.Messages)
	}
}

func recoveryPlan(t *testing.T, v *run.PlanVersion, source string) *run.PlanVersion {
	t.Helper()
	found := false
	for _, it := range v.Plan.Items {
		if strings.HasPrefix(it.Key, scheduleKey(source)+"/reconcile/") {
			found = true
		}
		if it.Action == review.Update || it.Action == review.Create || it.Key == RecipientKey(source) {
			t.Fatalf("unsafe action in recovery plan: %s %s", it.Action, it.Key)
		}
	}
	if !found {
		t.Fatalf("missing read-only reconciliation for %s: %v", source, v.Plan.Messages)
	}
	return v
}

func recoveryEntry(t *testing.T, record review.Run, source string) review.Entry {
	t.Helper()
	for _, entry := range record.Entries {
		if strings.HasPrefix(entry.Key, scheduleKey(source)+"/reconcile/") {
			return entry
		}
	}
	t.Fatalf("missing reconciliation result for %s", source)
	return review.Entry{}
}
