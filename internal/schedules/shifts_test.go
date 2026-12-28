package schedules

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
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

func refreshShiftPlan(t *testing.T, engine *run.Engine) *run.PlanVersion {
	t.Helper()
	ctx := t.Context()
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

func TestEventReceiptsRejectMalformedAndSuppressionKeys(t *testing.T) {
	for _, suffix := range []string{"from/bad-date", "extra/2027-01-05T13:00:00Z/suppress", "member", "member/C/suppress", "empty/suppress"} {
		if validEventSuffix(strings.Split(suffix, "/")) {
			t.Errorf("accepted %q as a finished rotation", suffix)
		}
	}
}

func TestReplanRetainsFinishedEventRotations(t *testing.T) {
	now := at("2027-01-03T00:00:00Z")
	clock := func() time.Time { return now }
	src, site := pdfake.New(t, "test-key"), newSite(t)
	step := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud"), JSMPlan: "premium", Stage: true, now: clock}
	engine := journalEngine(t, clock, verifiedUsers{}, step)

	// Thursday's refresh leaves only Friday's turn active. Both copies of
	// the Monday event and its extra Tuesday shift have also ended.
	monday := at("2027-01-04T09:00:00Z")
	turns := newCutoverEvent(monday, 2*time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=5", "A", "B")
	turns.Recurrence = append(turns.Recurrence, "EXDATE:20270105T090000Z,20270107T090000Z")
	shared := newCutoverEvent(monday.Add(4*time.Hour), 2*time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "C")
	shared.Strategy.Type, shared.Strategy.Turns = "every_member_assignment_strategy", 0
	shared.Strategy.Members = append(shared.Strategy.Members, shiftMember{Type: "empty_member"})
	shared.Recurrence = append(shared.Recurrence, "RDATE:20270105T130000Z")
	data := eventFixture(turns, nil)
	data.ID, data.Name, data.Zone, data.Type, data.Teams = "P1", "Support", "Etc/UTC", "schedule_v3", []reference{}
	data.Rotations = append(data.Rotations, shiftRotation{reference{"R2"}, []shiftEvent{shared}})
	for i, who := range []string{"A", "B", "A"} {
		start := monday.AddDate(0, 0, 2*i)
		data.Final.Assignments = append(data.Final.Assignments, assignmentAt(start, start.Add(2*time.Hour), who))
	}
	for day := range 2 {
		start := shared.Start.Date.AddDate(0, 0, day)
		a := assignmentAt(start, start.Add(2*time.Hour), "C")
		a.Source.Rotation = "R2"
		data.Final.Assignments = append(data.Final.Assignments, a)
	}
	src.List("/schedules", "schedules", nil)
	src.List("/v3/schedules", "schedules", []any{reference{"P1"}})
	src.Answer("/v3/schedules/P1", map[string]any{"schedule": data})
	src.Answer("/v3/schedules/P1/overrides", map[string]any{"overrides": []shiftOverride{}})
	path := site.OpsPath(schedulesPath)
	site.List("GET", path, "values", nil)
	v := refreshShiftPlan(t, engine)
	var decisions []review.MappingDecision
	deps := run.Results{}
	for _, id := range []string{"A", "B", "C", "D"} {
		decisions = append(decisions, review.MappingDecision{PagerDutyID: id, Decision: "accept", AccountID: "account-" + id})
		deps[userKey(id)] = run.Result{JSM: &review.Ref{Type: "user", ID: "account-" + id}}
	}
	if _, err := engine.SaveMappingApproval(t.Context(), v, "admin", decisions); err != nil {
		t.Fatal(err)
	}
	parent := scheduleBody{ID: "S1", Name: data.Name, Zone: data.Zone, Enabled: new(bool), Description: stagedDescription + data.ID}
	site.Answer("POST", path, 201, parent)
	site.Answer("GET", path+"/S1", 200, parent)
	rotations := path + "/S1/rotations"
	var saved []any
	ids := map[string]string{}
	for _, it := range v.Plan.Items {
		if it.PagerDuty == nil || it.PagerDuty.Type != rotationKind {
			continue
		}
		p, err := decode(it)
		if err != nil || p.Rotation == nil {
			t.Fatalf("initial rotation %s: %v", it.Key, err)
		}
		body := p.Rotation.body(deps)
		body.ID = "J" + strconv.Itoa(len(saved)+1)
		if strings.HasSuffix(it.Key, "/empty") && !slices.Equal(body.Participants, []responder{{Type: "noone"}}) {
			t.Fatalf("empty slot: %v", body.Participants)
		}
		ids[it.Key] = body.ID
		saved = append(saved, body)
		site.Fail("POST", rotations, jsmfake.Fault{Status: 201, Body: body})
	}
	result, err := engine.Apply(t.Context(), v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil {
		t.Fatal(err)
	}
	if result.Info.State != review.Completed || result.Record.Counts().Done != len(v.Plan.Items) || len(saved) != 7 {
		t.Fatalf("stage: rotations=%d, messages=%v, record=%+v", len(saved), v.Plan.Messages, result.Record.Entries)
	}
	now = at("2027-01-07T09:00:00Z")
	site.List("GET", path, "values", []any{parent})
	site.List("GET", rotations, "values", saved)
	site.List("GET", path+"/S1/overrides", "values", nil)
	const first = "schedules/P1/rotation/R1/event/E1"
	const second = "schedules/P1/rotation/R2/event/E1"
	want := map[string]string{
		first:                                "2027-01-05T09:00:00Z",
		first + "/from/2027-01-06T09:00:00Z": stamp(now),
		first + "/from/2027-01-08T09:00:00Z": "",
		second + "/member/C":                 "2027-01-04T15:00:00Z",
		second + "/empty":                    "2027-01-04T15:00:00Z",
		second + "/extra/2027-01-05T13:00:00Z/member/C": "2027-01-05T15:00:00Z",
		second + "/extra/2027-01-05T13:00:00Z/empty":    "2027-01-05T15:00:00Z",
	}
	refreshed := refreshShiftPlan(t, engine)
	for _, it := range refreshed.Plan.Items {
		if it.PagerDuty == nil || it.PagerDuty.Type != rotationKind {
			continue
		}
		end, ok := want[it.Key]
		if !ok || it.Action != review.Verify || it.JSM == nil || it.JSM.ID != ids[it.Key] {
			t.Fatalf("unexpected rotation after refresh: %+v", it)
		}
		p, err := decode(it)
		if err != nil {
			t.Fatal(err)
		}
		if end == "" {
			if p.Rotation == nil || p.Finished != nil {
				t.Fatalf("lost upcoming rotation %s", it.Key)
			}
		} else if p.Finished == nil || stamp(*p.Finished) != end {
			t.Fatalf("%s finished=%v want %q", it.Key, p.Finished, end)
		}
		delete(want, it.Key)
	}
	if len(want) != 0 {
		t.Fatalf("missing rotations %v: %v", want, refreshed.Plan.Messages)
	}
	extraID := ids[second+"/extra/2027-01-05T13:00:00Z/member/C"]
	for i, raw := range saved {
		r := raw.(rotationBody)
		if r.ID == extraID {
			r.End = nil
			saved[i] = r
		}
	}
	site.List("GET", rotations, "values", saved)
	drift := refreshShiftPlan(t, engine)
	if !slices.ContainsFunc(drift.Plan.Messages, func(m messages.Message) bool {
		return m.Item == scheduleKey(data.ID) && strings.Contains(m.Text, "unrecognized rotations")
	}) {
		t.Fatalf("reopened extra shift: %v", drift.Plan.Messages)
	}
}

func TestStageConcurrentShiftsThroughJournal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   any
		state  review.EntryState
	}{
		{"enabled", 200, map[string]any{"id": "S1", "enabled": true}, review.Done},
		{"rejected", 422, nil, review.Unknown},
		{"disabled throughout", 200, map[string]any{"id": "S1", "enabled": false}, review.Unknown},
		{"missing on resume", 504, nil, review.Unknown},
		{"denied on resume", 504, nil, review.Unknown},
		{"enabled but unreadable rotation", 504, nil, review.Unknown},
		{"observed before resume", 200, map[string]any{"id": "S1", "enabled": true}, review.Unknown},
		{"observed on early resume", 504, nil, review.Unknown},
		{"never observed", 200, map[string]any{"id": "S1", "enabled": true}, review.Unknown},
		{"enabled with drift", 200, map[string]any{"id": "S1", "enabled": true}, review.Failed},
		{"enabled despite rejection", 422, map[string]any{"error": "rejected"}, review.Done},
		{"response lost", 504, nil, review.Unknown},
		{"timeout but enabled", 504, nil, review.Done},
		{"read failed", 200, map[string]any{"id": "S1", "enabled": true}, review.Unknown},
		{"drift on resume", 504, nil, review.Unknown},
		{"still disabled", 200, map[string]any{"id": "S1", "enabled": false}, review.Unknown},
		{"wrong schedule", 200, map[string]any{"id": "other", "enabled": true}, review.Failed},
		{"missing state", 200, map[string]any{"id": "S1"}, review.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) { stageConcurrentShifts(t, tc.name, tc.status, tc.body, tc.state) })
		// The default mode reaches the same enable of the concurrent lanes
		// by the operator's choice, and settles each outcome the same way.
		t.Run("auto "+tc.name, func(t *testing.T) { stageConcurrentShifts(t, "auto "+tc.name, tc.status, tc.body, tc.state) })
	}
}

func stageConcurrentShifts(t *testing.T, mode string, status int, ack any, want review.EntryState) {
	t.Helper()
	ctx := t.Context()
	mode, auto := strings.CutPrefix(mode, "auto ")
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
		if q.Get("since") != stamp(now) || q.Get("until") != "2028-01-03T00:16:00Z" || q.Get("time_zone") != "Etc/UTC" || q.Get("overflow") != "true" || q.Has("limit") ||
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
	if auto {
		s.Auto, s.UsersVerified = true, true
	} else {
		s.Stage = true
	}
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
	timelines := func() {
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
	}
	refresh := func() *run.PlanVersion { return refreshShiftPlan(t, engine) }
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
	if auto {
		// This pass already compares the staged lanes with PagerDuty.
		timelines()
	}
	result, err = engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil || result.Record.Counts().Done != len(v.Plan.Items) {
		t.Fatalf("verify ended rotations: %v %+v", err, result.Record)
	}
	// Exercise cutover through the same plan approval and run journal as staging.
	if auto {
		s.Enable = map[string]bool{"P1": true}
	} else {
		s.Cutover = "activate"
		s.Stage = false
	}
	v = refresh()
	if !slices.ContainsFunc(v.Plan.Items, func(it review.Item) bool { return it.Key == "schedules/P1/activate" && it.Action == review.Update }) {
		t.Fatalf("missing activation: %+v", v.Plan.Items)
	}
	if _, err := engine.SaveMappingApproval(ctx, v, "admin", decisions); err != nil {
		t.Fatal(err)
	}
	timelines()
	var wantRequestID string
	if mode == "enabled with drift" {
		// Even a read newer than this plan can predate the actual enable.
		if _, err := engine.Read(ctx, review.PagerDuty); err != nil {
			t.Fatal(err)
		}
		site.AnswerWith("PATCH", path+"/S1", func(url.Values) (int, any) {
			*parent.Enabled = true
			reopened := saved[2].(rotationBody)
			reopened.End = nil
			site.Answer("GET", rotations+"/J3", 200, reopened)
			return status, ack
		})
	} else if mode == "observed before resume" {
		site.AnswerWith("PATCH", path+"/S1", func(url.Values) (int, any) {
			*parent.Enabled = true
			site.Answer("GET", rotations+"/J3", 503, nil)
			return status, ack
		})
	} else if mode == "read failed" || mode == "never observed" {
		site.AnswerWith("PATCH", path+"/S1", func(url.Values) (int, any) {
			*parent.Enabled = true
			site.Answer("GET", path+"/S1", 403, nil)
			return status, ack
		})
	} else if want == review.Done {
		timelines()
		site.AnswerWith("PATCH", path+"/S1", func(url.Values) (int, any) { *parent.Enabled = true; return status, ack })
	} else {
		wantRequestID = "activation-id"
		site.Fail("PATCH", path+"/S1", jsmfake.Fault{Status: status, Body: ack, Header: map[string][]string{"X-Request-Id": {wantRequestID}}})
	}
	result, err = engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil {
		t.Fatal(err)
	}
	// The choice was consent to that one plan.
	s.Enable = nil
	index := slices.IndexFunc(result.Record.Entries, func(e review.Entry) bool { return e.Key == "schedules/P1/activate" })
	if index < 0 {
		t.Fatal("missing activation in run record")
	}
	entry := result.Record.Entries[index]
	if entry.State != want || entry.Status != status || entry.Attempts != 1 || (wantRequestID != "" && entry.RequestID != wantRequestID) {
		t.Fatalf("activation: %+v", entry)
	}
	recheck := func() {
		t.Helper()
		site.Answer("GET", rotations+"/J3", 200, saved[2])
		site.List("GET", path, "values", []any{parent})
		s.PolicyTargets = func(context.Context, run.PlanInput) (map[string]bool, error) {
			return map[string]bool{"P1": true}, nil
		}
		before := len(site.Requests())
		switch mode {
		case "enabled with drift":
			requireFreshReads(t, planReadingOnly(t, engine, review.JSM), "P1")
			if !auto {
				s.Stage, s.Cutover = true, ""
				stagePlan := refresh()
				if item := stagePlan.Plan.Items[4]; item.Action != review.Skip || !strings.Contains(item.Summary, "--schedules verify") {
					t.Fatalf("missing recheck guidance during staging: %s", item.Summary)
				}
				s.Stage, s.Cutover = false, "activate"
			}
		case "observed before resume":
			requireFreshReads(t, planReadingOnly(t, engine, review.PagerDuty), "P1")
		}
		fresh := recoveryPlan(t, refresh(), "P1")
		if _, err := engine.SaveMappingApproval(ctx, fresh, "admin", decisions); err != nil {
			t.Fatal(err)
		}
		timelines()
		repaired, err := engine.Apply(ctx, fresh, review.Confirmation{PlanVersion: fresh.Version, PlanHash: fresh.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
		if err != nil {
			t.Fatal(err)
		}
		if e := recoveryEntry(t, repaired.Record, "P1"); e.State != review.Done || e.Attempts != 0 {
			t.Fatalf("recheck failed: %+v", e)
		}
		if next := refresh(); !slices.ContainsFunc(next.Plan.Items, func(item review.Item) bool { return item.Key == RecipientKey("P1") }) {
			t.Fatalf("no policy check after successful reconciliation: %v", next.Plan.Messages)
		}
		for _, req := range site.Requests()[before:] {
			if req.Method != "GET" {
				t.Fatalf("replayed %s %s", req.Method, req.Path)
			}
		}
		if mode == "enabled with drift" {
			// A later attempt on the same destination invalidates recovery
			// of the earlier attempt, even under the same wall clock.
			*parent.Enabled = false
			site.List("GET", path, "values", []any{parent})
			if auto {
				s.Enable = map[string]bool{"P1": true}
			}
			retry := refresh()
			if _, err := engine.SaveMappingApproval(ctx, retry, "admin", decisions); err != nil {
				t.Fatal(err)
			}
			timelines()
			second, err := engine.Apply(ctx, retry, review.Confirmation{PlanVersion: retry.Version, PlanHash: retry.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
			if err != nil || second.Record.Entries[index].State != review.Failed || !*parent.Enabled {
				t.Fatalf("second attempt: %v %+v", err, second.Record)
			}
			site.Answer("GET", rotations+"/J3", 200, saved[2])
			site.List("GET", path, "values", []any{parent})
			recoveryPlan(t, refresh(), "P1")
		}
	}
	if want == review.Failed {
		if !slices.ContainsFunc(entry.Messages, func(m messages.Message) bool { return m.Class == messages.ManualTask && m.Code == "update_mismatch" }) {
			t.Errorf("missing manual mismatch: %+v", entry)
		}
		if mode == "enabled with drift" {
			if !slices.ContainsFunc(entry.Messages, func(m messages.Message) bool {
				return m.Code == "update_mismatch" && strings.Contains(m.Text, "--schedules verify")
			}) {
				t.Errorf("missing recovery guidance: %+v", entry)
			}
			recheck()
		} else {
			// A response for another schedule cannot establish that this
			// run enabled the reviewed parent.
			*parent.Enabled = true
			site.List("GET", path, "values", []any{parent})
			if got := refresh(); got.Plan.Items[4].Action != review.Skip {
				t.Fatalf("adopted external enable: %s", got.Plan.Items[4].Summary)
			}
		}
		return
	}
	if want == review.Unknown {
		if result.Info.State != review.Interrupted {
			t.Fatal(result.Info)
		}
		t.Cleanup(func() {
			var patches int
			for _, req := range site.Requests() {
				if req.Method == "PATCH" {
					patches++
				}
			}
			if patches != 1 {
				t.Errorf("activation sent %d times", patches)
			}
		})
		if mode == "observed before resume" || mode == "observed on early resume" || mode == "never observed" {
			if mode == "observed on early resume" {
				*parent.Enabled = true
				site.Answer("GET", path+"/S1", 200, parent)
				site.Answer("GET", rotations+"/J3", 403, nil)
				now = now.Add(time.Minute)
				early, err := engine.Resume(ctx)
				if err != nil || early.Record.Entries[index].State != review.Unknown {
					t.Fatalf("premature settlement: %v %v", early, err)
				}
			}
			site.Answer("GET", path+"/S1", 503, nil)
			now = now.Add(10 * time.Minute)
			last, err := engine.Resume(ctx)
			if err != nil || last.Info.State != review.Completed || last.Record.Entries[index].State != review.Failed {
				t.Fatalf("inconclusive enable was not settled as failed: %v %v", last, err)
			}
			guided := slices.ContainsFunc(last.Record.Entries[index].Messages, func(m messages.Message) bool {
				return m.Code == "update_unconfirmed" && strings.Contains(m.Text, "--schedules verify")
			})
			wantGuidance := mode != "never observed"
			if guided != wantGuidance {
				t.Errorf("recheck guidance does not match the recorded observation: %v", last.Record.Entries[index].Messages)
			}
			site.Answer("GET", path+"/S1", 200, parent)
			if mode == "never observed" {
				site.List("GET", path, "values", []any{parent})
				if got := refresh(); got.Plan.Items[4].Action != review.Skip {
					t.Fatal("accepted the PATCH response alone as proof of enable")
				}
				return
			}
			recheck()
			return
		}
		if mode == "missing on resume" || mode == "denied on resume" || mode == "disabled throughout" || mode == "enabled but unreadable rotation" {
			code := "update_unconfirmed"
			switch mode {
			case "enabled but unreadable rotation":
				*parent.Enabled = true
				site.Answer("GET", path+"/S1", 200, parent)
				site.Answer("GET", rotations+"/J3", 403, nil)
			case "missing on resume":
				site.Answer("GET", path+"/S1", 404, nil)
			case "denied on resume":
				site.Answer("GET", path+"/S1", 403, nil)
			default:
				code = "update_not_applied"
			}
			now = now.Add(time.Minute)
			early, err := engine.Resume(ctx)
			if err != nil || early.Record.Entries[index].State != review.Unknown {
				t.Fatal(early, err)
			}
			now = now.Add(10 * time.Minute)
			last, err := engine.Resume(ctx)
			if err != nil {
				t.Fatal(err)
			}
			failed := last.Record.Entries[index]
			if last.Info.State != review.Completed || failed.State != review.Failed || failed.Attempts != 1 || !slices.ContainsFunc(failed.Messages, func(m messages.Message) bool {
				return m.Code == code && m.Class == messages.ManualTask && strings.Contains(m.Text, "PagerDuty")
			}) {
				t.Fatalf("unsettled: %+v", failed)
			}
			site.Answer("GET", path+"/S1", 200, parent)
			if mode == "enabled but unreadable rotation" {
				if !slices.ContainsFunc(failed.Messages, func(m messages.Message) bool {
					return m.Code == "update_unconfirmed" && strings.Contains(m.Text, "--schedules verify")
				}) {
					t.Errorf("missing recheck guidance after observing enable: %v", failed.Messages)
				}
				recheck()
			} else {
				// Seeing an enabled parent for the first time in a later
				// plan cannot establish which request enabled it.
				*parent.Enabled = true
				site.List("GET", path, "values", []any{parent})
				if got := refresh(); got.Plan.Items[4].Action != review.Skip {
					t.Fatalf("adopted external enable: %s", got.Plan.Items[4].Summary)
				}
			}
			return
		}
		// The receipt was inconclusive. The next read must check both timelines again.
		timelines()
		*parent.Enabled = true
		site.Answer("GET", path+"/S1", 200, parent)
		if mode == "drift on resume" {
			now = now.Add(time.Hour)
			reopened := saved[2].(rotationBody)
			reopened.End = nil
			site.Answer("GET", rotations+"/J3", 200, reopened)
		}
		result, err = engine.Resume(ctx)
		if err != nil {
			t.Fatal(err)
		}
		recovered := result.Record.Entries[index]
		if recovered.Attempts != 1 || recovered.Status != entry.Status || recovered.RequestID != entry.RequestID {
			t.Fatalf("lost attempt: %+v", recovered)
		}
		for _, evidence := range entry.Messages {
			if (evidence.Code == "enable_response" || evidence.Code == "schedule_timelines_match") && !slices.ContainsFunc(recovered.Messages, func(m messages.Message) bool { return m.Code == evidence.Code && m.Text == evidence.Text }) {
				t.Errorf("lost %s on resume", evidence.Code)
			}
		}
		if mode == "drift on resume" {
			if recovered.State != review.Failed || !slices.ContainsFunc(recovered.Messages, func(m messages.Message) bool {
				return m.Code == "update_mismatch" && strings.Contains(m.Text, "rotation J3")
			}) {
				t.Fatalf("reopened rotation accepted: %+v", recovered)
			}
			recheck()
		} else if result.Info.State != review.Completed || result.Record.Counts().Done != len(v.Plan.Items) || !slices.ContainsFunc(recovered.Messages, func(m messages.Message) bool { return strings.Contains(m.Text, "remaining coverage") }) {
			t.Fatalf("resume: %v %+v", err, result.Record)
		}
		return
	}
	if result.Record.Counts().Done != len(v.Plan.Items) {
		t.Fatal(result.Record)
	}
	requests := site.Requests()
	last := requests[len(requests)-1]
	if last.Method != "GET" || last.Path != path+"/S1" {
		t.Fatal(last)
	}
	*parent.Enabled = true
	site.List("GET", path, "values", []any{parent})
	site.Answer("GET", path+"/S1", 200, parent)
	if unused := refresh(); unused.Plan.Items[4].Action != review.Skip || slices.ContainsFunc(unused.Plan.Items, func(item review.Item) bool {
		return item.Key == RecipientKey("P1")
	}) {
		t.Fatalf("unused active schedule planned for verification: %+v", unused.Plan.Items[4:])
	}
	s.PolicyTargets = func(context.Context, run.PlanInput) (map[string]bool, error) {
		return map[string]bool{"P1": true}, nil
	}
	active := refresh()
	earlier := make(map[string]review.Item)
	for _, item := range active.Plan.Items {
		earlier[item.Key] = item
	}
	if recipient, ok := PlannedRecipient("P1", earlier); !ok || recipient.ID != "S1" || len(recipient.coverage) == 0 {
		t.Fatalf("no active recipient check after activation: %+v", active.Plan.Items[4:])
	}
	if _, err := engine.SaveMappingApproval(ctx, active, "admin", decisions); err != nil {
		t.Fatal(err)
	}
	timelines()
	before := len(site.Requests())
	checked, err := engine.Apply(ctx, active, review.Confirmation{PlanVersion: active.Version, PlanHash: active.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil || checked.Record.Counts().Done != len(active.Plan.Items) {
		t.Fatalf("active verification: %v %+v", err, checked.Record)
	}
	for _, req := range site.Requests()[before:] {
		if req.Method != "GET" {
			t.Fatalf("active schedule changed: %v", req)
		}
	}
	if auto {
		// What follows is how the explicit passes read an enabled schedule.
		return
	}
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
	if mode == "enabled" {
		// A done journal row without its matching receipt must not
		// authorize either recovery or a policy check.
		site.List("GET", rotations, "values", saved)
		if _, err := st.DB().ExecContext(ctx, `DELETE FROM mappings WHERE item_key = ?`, entry.Key); err != nil {
			t.Fatal(err)
		}
		s.Cutover = "activate"
		next := refresh()
		if it := next.Plan.Items[4]; it.Action != review.Skip || !strings.Contains(it.Summary, "without a verified activation") {
			t.Fatalf("accepted activation without a receipt: %s %s", it.Action, it.Summary)
		}
	}
}
