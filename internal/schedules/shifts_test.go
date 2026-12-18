package schedules

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func shiftJSON(t *testing.T, name string) json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("testdata/shift-" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestStageConcurrentShiftsThroughJournal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   any
		state  review.EntryState
	}{
		{"enabled", 200, map[string]any{"id": "S1", "enabled": true}, review.Done},
		{"rejected", 400, nil, review.Failed},
		{"response lost", 504, nil, review.Unknown},
		{"still disabled", 200, map[string]any{"id": "S1", "enabled": false}, review.Unknown},
		{"wrong schedule", 200, map[string]any{"id": "other", "enabled": true}, review.Unknown},
		{"missing state", 200, map[string]any{"id": "S1"}, review.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) { stageConcurrentShifts(t, tc.status, tc.body, tc.state) })
	}
}

func stageConcurrentShifts(t *testing.T, status int, ack any, want review.EntryState) {
	t.Helper()
	ctx := t.Context()
	src, site := pdfake.New(t, "test-key"), newSite(t)
	src.List("/schedules", "schedules", nil)
	src.List("/v3/schedules", "schedules", []any{reference{"P1"}})
	src.Answer("/v3/schedules/P1", shiftJSON(t, "based"))
	plain, _ := shiftFixture(t)
	plain.Custom = nil
	plain.Final = rendered{}
	src.Fail("/v3/schedules/P1", pdfake.Fault{Status: 200, Body: map[string]any{"schedule": plain}})
	src.Answer("/v3/schedules/P1/overrides", shiftJSON(t, "overrides"))
	path := site.OpsPath(schedulesPath)
	site.List("GET", path, "values", nil)
	ws, err := store.OpenWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, ws, testkit.NewMemoryKeyProvider(), store.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := at("2027-01-03T00:00:00Z")
	clock := func() time.Time { return now }
	s := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud"), JSMPlan: "premium", now: clock}
	engine := &run.Engine{Store: st, Workspace: ws, Steps: []run.Step{verifiedUsers{}, &s}, Now: clock,
		Accounts: map[review.Side]review.MigrationAccount{review.PagerDuty: {ID: "example.pagerduty.com"}, review.JSM: {ID: "cloud", OrgID: "org"}}}
	pd, err := engine.Read(ctx, review.PagerDuty)
	if err != nil {
		t.Fatal(err)
	}
	reqs := src.Requests()
	if len(reqs) != 5 || reqs[2].Path != "/v3/schedules/P1" || len(reqs[2].Query) != 0 {
		t.Fatal(reqs)
	}
	for i, req := range reqs[3:] {
		q := req.Query
		if q.Get("since") != stamp(now) || q.Get("until") != "2028-01-03T00:00:00Z" || q.Get("time_zone") != "Etc/UTC" || q.Get("overflow") != "true" || q.Has("limit") ||
			i == 0 && q.Get("include[]") != "final_schedule" || i == 1 && q.Has("include[]") {
			t.Fatal(req)
		}
	}
	jsm, err := engine.Read(ctx, review.JSM)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.Plan(ctx, run.PlanInput{PagerDuty: pd, JSM: jsm})
	if err != nil || len(plan.Items) != 1 || plan.Items[0].Action != review.Skip || len(plan.SchedulePreviews) != 1 {
		t.Fatalf("review: %+v %v", plan, err)
	}
	lines := strings.Join(plan.SchedulePreviews[0].Details, "\n")
	for _, want := range []string{"Shift-based (v3) preview", "match PagerDuty's computed shift assignments", "A, (no one), B", "Override O1 on rotation/R1/event/E1", "Override O2 on custom/CS"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("missing %q in %s", want, lines)
		}
	}
	s.Stage = true
	planned, err := engine.Plan(ctx, pd, jsm)
	if err != nil {
		t.Fatal(err)
	}
	v := planned.Version
	if v.Calls != 10 {
		t.Fatalf("planned calls: %d, messages: %+v", v.Calls, v.Plan.Messages)
	}
	for i, key := range []string{"P1", "P1/rotation/R1/event/E1", "P1/rotation/R2/event/E2", "P1/custom/CS", "P1/override/O1", "P1/override/O2"} {
		it := v.Plan.Items[i+4]
		if it.Key != scheduleKey(key) || slices.Contains(it.DependsOn, userKey(noOne)) {
			t.Fatalf("item: %+v", it)
		}
	}
	var decisions []review.MappingDecision
	deps := run.Results{}
	for _, id := range []string{"A", "B", "C", "D"} {
		decisions = append(decisions, review.MappingDecision{PagerDutyID: id, Decision: "accept", AccountID: "account-" + id})
		deps[userKey(id)] = run.Result{State: review.Done, JSM: &review.Ref{Type: "user", ID: "account-" + id}}
	}
	if _, err := engine.SaveMappingApproval(ctx, v, "admin", decisions); err != nil {
		t.Fatal(err)
	}
	parent := scheduleBody{ID: "S1", Name: "Support", Zone: "Etc/UTC", Description: "Staged by jsm-ops-migrator from PagerDuty schedule P1", Enabled: new(bool)}
	site.Answer("POST", path, 201, parent)
	site.Answer("GET", path+"/S1", 200, parent)
	rotations, overrides := path+"/S1/rotations", path+"/S1/overrides"
	var saved []any
	var creates []jsmfake.Fault
	for j, id := range []string{"J1", "J2", "J3"} {
		p, err := decode(v.Plan.Items[5+j])
		if err != nil {
			t.Fatal(err)
		}
		r := p.Rotation.body(deps)
		r.ID = id
		saved = append(saved, r)
		creates = append(creates, jsmfake.Fault{Status: 201, Body: r})
	}
	site.Fail("POST", rotations, creates...)
	site.List("GET", rotations, "values", saved)
	site.List("GET", overrides, "values", nil)
	swap := overrideBody{Alias: "swap", Responder: responder{"user", "account-B"}, Start: at("2027-01-04T11:00:00Z"), End: at("2027-01-04T13:00:00Z"), RotationIDs: []string{"J1"}}
	empty := overrideBody{Alias: "empty", Responder: responder{Type: "noone"}, Start: at("2027-01-04T12:00:00Z"), End: swap.End, RotationIDs: []string{"J3"}}
	site.Fail("POST", overrides, jsmfake.Fault{Status: 504}, jsmfake.Fault{Status: 201, Body: empty})
	result, err := engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil || result.Info.State != review.Interrupted {
		t.Fatalf("apply: %+v %v", result, err)
	}
	// Both calls committed. Recover the lost receipt without replaying either.
	site.List("GET", overrides, "values", []any{empty, swap})
	result, err = engine.Resume(ctx)
	if err != nil || result.Info.State != review.Completed || result.Record.Counts().Done != 10 {
		t.Fatalf("resume: %+v %v", result, err)
	}
	var posts []jsmfake.Request
	for _, req := range site.Requests() {
		if req.Method != "GET" {
			posts = append(posts, req)
		}
	}
	if len(posts) != 6 || !strings.Contains(string(posts[0].Body), `"enabled":false`) {
		t.Fatal(posts)
	}
	for i, end := range []string{"2027-01-06T17:00:00Z", "2027-01-04T16:00:00Z", "2027-01-04T14:00:00Z"} {
		var r rotationBody
		if err := json.Unmarshal(posts[i+1].Body, &r); err != nil || r.End == nil || !r.End.Equal(at(end)) {
			t.Fatal(r, err)
		}
		if i == 0 && !slices.Equal(r.Participants, []responder{{"user", "account-A"}, {Type: "noone"}, {"user", "account-B"}}) {
			t.Fatal(r)
		}
	}
	for i, want := range []overrideBody{swap, empty} {
		var sent overrideBody
		if err := json.Unmarshal(posts[4+i].Body, &sent); err != nil || !want.matches(sent, now) {
			t.Fatal(sent, err)
		}
	}

	// A fresh source read drops the finite weekly event, custom shift, and
	// their elapsed overrides. Their journaled JSM rotations remain in place.
	now = at("2027-01-05T00:00:00Z")
	site.List("GET", path, "values", []any{parent})
	site.List("GET", overrides, "values", nil)
	for _, raw := range saved {
		r := raw.(rotationBody)
		site.Answer("GET", rotations+"/"+r.ID, 200, r)
	}
	refresh := func() *run.PlanVersion {
		t.Helper()
		pd, err := engine.Read(ctx, review.PagerDuty)
		if err != nil {
			t.Fatal(err)
		}
		jsm, err := engine.Read(ctx, review.JSM)
		if err != nil {
			t.Fatal(err)
		}
		result, err := engine.Plan(ctx, pd, jsm)
		if err != nil {
			t.Fatal(err)
		}
		return result.Version
	}
	v = refresh()
	finished := map[string]time.Time{}
	for _, item := range v.Plan.Items {
		if item.PagerDuty == nil || item.Step() != "schedules" {
			continue
		}
		if item.Action != review.Verify {
			t.Fatalf("replan item %s: %s (%v)", item.Key, item.Action, v.Plan.Messages)
		}
		p, err := decode(item)
		if err != nil {
			t.Fatal(err)
		}
		if p.Finished != nil {
			finished[item.JSM.ID] = *p.Finished
		}
	}
	if len(finished) != 2 || !finished["J2"].Equal(at("2027-01-04T16:00:00Z")) || !finished["J3"].Equal(at("2027-01-04T14:00:00Z")) {
		t.Fatal(finished)
	}
	if _, err := engine.SaveMappingApproval(ctx, v, "admin", decisions); err != nil {
		t.Fatal(err)
	}
	result, err = engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil || result.Record.Counts().Done != len(v.Plan.Items) {
		t.Fatalf("verify ended rotations: %v %+v", err, result.Record)
	}
	// Exercise cutover through the same plan approval and run journal as staging.
	s.Cutover = "activate"
	s.Stage = false
	v = refresh()
	if !slices.ContainsFunc(v.Plan.Items, func(it review.Item) bool { return it.Key == "schedules/P1/activate" && it.Action == review.Update }) {
		t.Fatalf("missing activation: %+v", v.Plan.Items)
	}
	if _, err := engine.SaveMappingApproval(ctx, v, "admin", decisions); err != nil {
		t.Fatal(err)
	}
	start := at("2027-01-01T00:00:00Z")
	for i, n := range []int{6, 6, 1} {
		end := start.AddDate(0, n, 0)
		var periods []map[string]any
		if i == 0 {
			periods = []map[string]any{{"startDate": "2027-01-06T09:00:00Z", "endDate": "2027-01-06T17:00:00Z", "type": "base", "responder": responder{"user", "account-B"}}}
		}
		layer := map[string]any{"rotations": []any{map[string]any{"id": "J1", "periods": periods}, reference{"J2"}, reference{"J3"}}}
		site.Fail("GET", path+"/S1/timeline", jsmfake.Fault{Status: 200, Body: map[string]any{"startDate": start, "endDate": end, "baseTimeline": layer, "finalTimeline": layer}})
		start = end
	}
	site.Answer("PATCH", path+"/S1", status, ack)
	result, err = engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(result.Record.Entries, func(e review.Entry) bool { return e.Key == "schedules/P1/activate" })
	if index < 0 {
		t.Fatal("missing activation in run record")
	}
	entry := result.Record.Entries[index]
	if entry.State != want {
		t.Fatalf("activation: %+v", entry)
	}
	if want == review.Failed {
		return
	}
	if want == review.Unknown {
		if result.Info.State != review.Interrupted {
			t.Fatal(result.Info)
		}
		// The receipt was inconclusive. The next read confirms the original update.
		*parent.Enabled = true
		site.Answer("GET", path+"/S1", 200, parent)
		result, err = engine.Resume(ctx)
		if err != nil || result.Info.State != review.Completed || result.Record.Counts().Done != len(v.Plan.Items) {
			t.Fatalf("resume: %v %+v", err, result.Record)
		}
		var patches int
		for _, req := range site.Requests() {
			if req.Method == "PATCH" {
				patches++
			}
		}
		if patches != 1 {
			t.Fatalf("activation sent %d times", patches)
		}
		return
	}
	if result.Record.Counts().Done != len(v.Plan.Items) {
		t.Fatal(result.Record)
	}
	requests := site.Requests()
	last := requests[len(requests)-1]
	if last.Method != "PATCH" || last.Path != path+"/S1" {
		t.Fatal(last)
	}
	*parent.Enabled = true
	site.List("GET", path, "values", []any{parent})
	s.Cutover = "verify"
	if cut := refresh(); cut.Plan.Items[4].Action != review.Skip || !strings.Contains(strings.Join(cut.Plan.Items[4].Details, " "), "before activation") {
		t.Fatalf("cutover: %v", cut.Plan.Messages)
	}
	reopened := saved[2].(rotationBody)
	reopened.End = nil
	site.List("GET", rotations, "values", []any{saved[0], saved[1], reopened})
	if drift := refresh(); drift.Plan.Items[4].Action != review.Manual {
		t.Fatal("accepted reopened custom shift")
	}
}
