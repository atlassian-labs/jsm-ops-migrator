package escalations

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
)

// Observe the activation through the engine's journal, the same source
// that authorizes a live schedule check during default review.
type observeActivation struct {
	*checkedSchedule
	links run.Mappings
}

func (s *observeActivation) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	s.links = in.Mappings
	return activatedSchedule{s.checkedSchedule}.Plan(ctx, in)
}

func TestReplacementRequiresVerifiedSchedule(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	s := &observeActivation{checkedSchedule: stubSchedule(t)}
	e := w.engine(w.users, s)
	applyWith(t, e)
	item := activeItem(t, "1", "", [2]string{"2027-01-01T00:00:00Z", time.Now().AddDate(2, 0, 0).UTC().Format(time.RFC3339)})
	in := run.PlanInput{Mappings: s.links, Earlier: map[string]review.Item{item.Key: item}}
	r := Replacement{Team: "team-1", ID: "policy-1", Schedules: map[string]string{"1": "J1"}}
	body := createRequest{Name: "Primary", Enabled: true, Rules: []ruleRequest{{Condition: ruleCondition, NotifyType: ruleNotify, Recipient: recipient{Type: "schedule", ID: "J1"}}}}
	var err error
	r.Fingerprint, err = signature(body)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := r.Checks(in, "generated"); ok {
		t.Fatal("a proposed activation is insufficient")
	}
	planWith(t, e)
	in.Mappings = s.links
	if _, _, ok := r.Checks(in, "J1"); ok {
		t.Fatal("accepted the schedule about to be retired")
	}
	recs, keys, ok := r.Checks(in, "generated")
	if !ok || !slices.Equal(keys, []string{item.Key}) {
		t.Fatalf("missing active check %v", keys)
	}
	w.site.Answer("GET", w.escalationsPath("team-1")+"/policy-1", 200, struct {
		ID string `json:"id"`
		createRequest
	}{"policy-1", body})
	metadata := scheduleMetadata("")
	w.site.Answer("GET", w.site.OpsPath(activeSchedulePath), 200, metadata)
	data, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	var reviewed map[string]schedules.Recipient
	if err := json.Unmarshal(data, &reviewed); err != nil {
		t.Fatal(err)
	}
	deps := run.Results{item.Key: {State: review.Done, JSM: item.JSM, LastCoverageEnd: time.Now().Add(time.Hour)}}
	if err := r.Verify(t.Context(), w.step.Ops, reviewed, deps); err != nil {
		t.Fatal(err)
	}
	metadata["enabled"] = false
	w.site.Answer("GET", w.site.OpsPath(activeSchedulePath), 200, metadata)
	if err := r.Verify(t.Context(), w.step.Ops, reviewed, deps); err == nil {
		t.Fatal("accepted disabled schedule")
	}
	for _, result := range []run.Result{{State: review.Declined}, {State: review.Done, JSM: item.JSM, LastCoverageEnd: time.Now().Add(-time.Hour)}} {
		deps[item.Key] = result
		before := len(w.site.Requests())
		if err := r.Verify(t.Context(), w.step.Ops, reviewed, deps); err == nil || len(w.site.Requests()) != before {
			t.Fatalf("used unavailable coverage %+v", result)
		}
	}
}
