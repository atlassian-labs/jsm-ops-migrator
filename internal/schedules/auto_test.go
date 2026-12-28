package schedules

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

// usersWithout verifies every user but one, as a plan does whose review
// left that user's mapping undecided.
type usersWithout struct {
	verifiedUsers
	skip string
}

func (u usersWithout) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	p, err := u.verifiedUsers.Plan(ctx, in)
	p.Items = slices.DeleteFunc(p.Items, func(it review.Item) bool { return it.ApprovalFor == u.skip })
	return p, err
}

// Each schedule advances from its own state without a schedule mode per
// pass: a new one is staged, a fully staged one is compared, and one that
// needs a decision waits without holding back the others.
func TestAutoAdvancesEachScheduleFromItsOwnState(t *testing.T) {
	ctx := t.Context()
	now := at("2027-01-01T00:00:00Z")
	clock := func() time.Time { return now }
	src, site := pdfake.New(t, "test-key"), newSite(t)
	fixture := teamFixture()
	serve := func(schedules ...pdSchedule) {
		var listed []any
		for _, s := range schedules {
			listed = append(listed, reference{s.ID})
			src.Answer("/schedules/"+s.ID, map[string]any{"schedule": s})
			src.Answer("/schedules/"+s.ID+"/overrides", map[string]any{"overrides": s.Overrides.Entries})
		}
		src.List("/schedules", "schedules", listed)
	}
	serve(fixture)
	src.List("/v3/schedules", "schedules", nil)
	path := site.OpsPath(schedulesPath)
	site.List("GET", path, "values", nil)
	step := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud"), Auto: true, UsersVerified: true, now: clock}
	engine := journalEngine(t, clock, verifiedUsers{}, mappedTeam{}, &step)
	plan := func() run.PlanResult {
		t.Helper()
		pd, err := engine.Read(ctx, review.PagerDuty)
		if err != nil {
			t.Fatal(err)
		}
		jsm, err := engine.Read(ctx, review.JSM)
		if err != nil {
			t.Fatal(err)
		}
		got, err := engine.Plan(ctx, pd, jsm)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	items := func(v *run.PlanVersion, prefix string) map[string]review.Item {
		out := map[string]review.Item{}
		for _, it := range v.Plan.Items {
			if it.Key == prefix || strings.HasPrefix(it.Key, prefix+"/") {
				out[it.Key] = it
			}
		}
		return out
	}
	enables := func(v *run.PlanVersion) bool {
		return slices.ContainsFunc(v.Plan.Items, func(it review.Item) bool { return it.Action == review.Update })
	}

	t.Run("without verified users the plan only previews", func(t *testing.T) {
		step.UsersVerified = false
		defer func() { step.UsersVerified = true }()
		v := plan().Version
		for key, it := range items(v, "schedules/S") {
			if it.Action != review.Skip {
				t.Fatalf("%s proposes %s in a preview", key, it.Action)
			}
		}
		if !slices.ContainsFunc(v.Plan.Messages, func(m messages.Message) bool { return m.Code == "schedules_auto_needs_provisioning" }) {
			t.Fatalf("no explanation: %+v", v.Plan.Messages)
		}
		// No item of a preview holds the window, so a later read of the
		// same schedules is the same plan.
		start := now
		now = now.Add(time.Second)
		defer func() { now = start }()
		if again := plan(); !again.Unchanged || again.Version.Version != v.Version {
			t.Fatalf("a later read of a preview: unchanged=%v, v%d after v%d", again.Unchanged, again.Version.Version, v.Version)
		}
	})

	first := plan().Version
	staged := items(first, "schedules/S")
	if len(staged) != 5 || enables(first) {
		t.Fatalf("expected schedule, two rotations and two overrides: %+v %v", staged, first.Plan.Messages)
	}
	// The exclusion that hides the lower layer is ongoing, so it waits for
	// the enable and is no object the staging pass is missing.
	deferred := "schedules/S/rotation/B/1/open/suppress"
	for key, it := range staged {
		want := review.Create
		if key == deferred {
			want = review.Skip
		}
		if it.Action != want || it.PagerDuty.Type == timelineKind {
			t.Fatalf("first pass proposes %s for %s", it.Action, key)
		}
	}
	if next := strings.Join(staged["schedules/S"].Details, " "); !strings.Contains(next, "Next: apply stages the listed objects disabled") {
		t.Fatalf("next step not explained: %s", next)
	}

	parent := scheduleBody{ID: "J", Name: "Support", Zone: "Etc/UTC", Enabled: new(bool), Description: stagedDescription + "S", Team: "JT"}
	site.Answer("POST", path, 201, parent)
	site.Answer("GET", path+"/J", 200, parent)
	rots, ovs := path+"/J/rotations", path+"/J/overrides"
	var saved []any
	for j, id := range []string{"R1", "R2"} {
		p, err := decode(first.Plan.Items[6+j])
		if err != nil || p.Rotation == nil {
			t.Fatalf("rotation proposal %v: %v", j, err)
		}
		u := p.Rotation.Participants[0]
		body := p.Rotation.body(run.Results{userKey(u): {JSM: &review.Ref{Type: "user", ID: "account-" + u}}})
		body.ID = id
		saved = append(saved, body)
		site.Fail("POST", rots, jsmfake.Fault{Status: 201, Body: body})
		site.Answer("GET", rots+"/"+id, 200, body)
	}
	site.List("GET", rots, "values", saved)
	site.List("GET", ovs, "values", nil)
	e := fixture.Overrides.Entries[0]
	global := overrideBody{Alias: "whole", Start: e.Start, End: e.End, Responder: responder{"user", "account-D"}}
	site.Answer("POST", ovs, 201, global)
	site.Answer("GET", ovs+"/whole", 200, global)
	var decisions []review.MappingDecision
	for _, id := range []string{"A", "B", "C", "D"} {
		decisions = append(decisions, review.MappingDecision{PagerDutyID: id, Decision: "accept", AccountID: "account-" + id})
	}
	if _, err := engine.SaveMappingApproval(ctx, first, "admin", decisions); err != nil {
		t.Fatal(err)
	}
	result, err := engine.Apply(ctx, first, review.Confirmation{PlanVersion: first.Version, PlanHash: first.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil || result.Record.State != review.Completed || result.Record.Counts().Done != 10 {
		t.Fatalf("staging: %v %+v", err, result.Record.Entries)
	}
	writes := len(site.Requests())

	// A new schedule and one with two owner teams appear beside the staged one.
	billing, shared := teamFixture(), teamFixture()
	billing.ID, billing.Name = "S2", "Billing"
	shared.ID, shared.Name, shared.Teams = "S3", "Shared", []reference{{"T"}, {"U"}}
	serve(fixture, billing, shared)
	site.List("GET", path, "values", []any{parent})
	site.List("GET", ovs, "values", []any{global})
	second := plan().Version
	if enables(second) {
		t.Fatalf("an unattended plan enables a schedule: %+v", second.Plan.Items)
	}
	checked := items(second, "schedules/S")
	check, found := checked["schedules/S/verify"]
	if len(checked) != 5 || !found || check.Action != review.Verify || check.PagerDuty.Type != timelineKind || check.JSM == nil || check.JSM.ID != "J" {
		t.Fatalf("expected the staged timeline comparison: %+v %v", checked, second.Plan.Messages)
	}
	for key, it := range checked {
		if it.Action != review.Verify || it.JSM == nil {
			t.Fatalf("%s has no saved ID: %+v", key, it)
		}
		if key != check.Key && !slices.Contains(check.DependsOn, key) {
			t.Fatalf("comparison does not wait for %s: %v", key, check.DependsOn)
		}
	}
	// The ongoing exclusion stays reserved for the enable. The comparison
	// projects it and neither waits for it nor writes it.
	if _, planned := checked[deferred]; planned || slices.Contains(check.DependsOn, deferred) ||
		!strings.Contains(strings.Join(check.Details, " "), "Keep routing on PagerDuty") {
		t.Fatalf("ongoing exclusion: %+v", check)
	}
	fresh := items(second, "schedules/S2")
	if len(fresh) != 5 || fresh["schedules/S2"].Action != review.Create || fresh["schedules/S2/rotation/B/1/open/suppress"].Action != review.Skip {
		t.Fatalf("new schedule not staged beside the staged one: %+v", fresh)
	}
	for key, it := range fresh {
		if it.PagerDuty.Type == timelineKind {
			t.Fatalf("comparison %s depends on objects without a saved ID", key)
		}
	}
	waiting := items(second, "schedules/S3")
	if len(waiting) != 1 || waiting["schedules/S3"].Action != review.Manual ||
		!slices.ContainsFunc(second.Plan.Messages, func(m messages.Message) bool {
			return m.Item == "schedules/S3" && strings.Contains(m.Text, "--schedule-owners S3=TEAM")
		}) {
		t.Fatalf("ambiguous owner: %+v %+v", waiting, second.Plan.Messages)
	}

	// An override whose user has no verified account is left to the
	// operator. Apply cannot stage it, so the next step names it and
	// promises no comparison it would not get.
	engine.Steps[0] = usersWithout{skip: "D"}
	held := plan().Version
	engine.Steps[0] = verifiedUsers{}
	// The unchanged replan below is measured against the plan made once
	// every user is verified again.
	second = plan().Version
	for id, want := range map[string]string{"S": "Next: nothing is left for apply to stage", "S2": "Next: apply stages the listed objects disabled. After that, the timeline comparison waits"} {
		group := items(held, "schedules/"+id)
		var manual []string
		for key, it := range group {
			if it.Action == review.Manual {
				manual = append(manual, key)
			}
			if it.PagerDuty.Type == timelineKind {
				t.Fatalf("%s is compared before %v is resolved", key, manual)
			}
		}
		next := strings.Join(group["schedules/"+id].Details, " ")
		if len(manual) != 1 || !strings.Contains(next, want) || !strings.Contains(next, manual[0]) || strings.Contains(next, "A fresh plan then compares") {
			t.Fatalf("%s with %v left to the operator: %s", id, manual, next)
		}
	}

	if again := plan(); !again.Unchanged || again.Version.Hash != second.Hash {
		t.Fatalf("replanning unchanged state made another plan: %+v", again.Version.Plan.Items)
	}
	// The reviewed window opens at the read, so a read at a later time is
	// another plan with a review of its own, even with both sides as they were.
	now = now.Add(time.Second)
	if moved := plan(); moved.Unchanged || moved.Version.Version != second.Version+1 {
		t.Fatalf("a later read kept the reviewed window: unchanged=%v, v%d after v%d", moved.Unchanged, moved.Version.Version, second.Version)
	}
	// What the operator decides by is on the comparison item.
	facts := strings.Join(check.Details, " ")
	for _, want := range []string{"Destination: JSM schedule J.", "Owner from teams/T.", "escalation policies that wait for this schedule: P", "--activate-schedules S"} {
		if !strings.Contains(facts+" "+strings.Join(checked["schedules/S"].Details, " "), want) {
			t.Fatalf("review facts lack %q: %s", want, facts)
		}
	}

	// The choice enables the one schedule that is ready, says why another
	// is not, and is gone from the plan after it.
	step.Enable = map[string]bool{"S": true, "S2": true, "S9": true}
	chosen := plan().Version
	var updates []string
	for _, it := range chosen.Plan.Items {
		if it.Action == review.Update {
			updates = append(updates, it.Key)
			if got := strings.Join(it.Details, " "); !strings.Contains(got, "Destination: JSM schedule J.") {
				t.Fatalf("enable item lacks its facts: %s", got)
			}
		}
	}
	// The ongoing exclusion is written after the enable, so the enable has
	// its own receipt and the activation is verified by the handoff.
	if !slices.Equal(updates, []string{"schedules/S/enable"}) {
		t.Fatalf("expected only the chosen, fully staged schedule to be enabled: %v %+v", updates, chosen.Plan.Messages)
	}
	said := map[string]string{}
	for _, m := range chosen.Plan.Messages {
		said[m.Code] += m.Item + " " + m.Text + " "
	}
	if !strings.Contains(said["schedule_not_enabled"], "schedules/S2 ") || strings.Contains(said["schedule_not_enabled"], "schedules/S ") ||
		strings.Contains(said["schedule_not_enabled"], "S3") || !strings.Contains(said["invalid_schedule_activation"], "S9") {
		t.Fatalf("choices that took no effect: %+v", chosen.Plan.Messages)
	}
	// Apply goes by the reviewed item alone and knows no schedule mode. The
	// chosen schedule's items carry what an explicit activation plan's do,
	// so every check that blocks an enable there blocks this one too.
	step.Auto, step.Cutover, step.Enable = false, "activate", nil
	explicit := items(plan().Version, "schedules/S")
	step.Auto, step.Cutover, step.Enable = true, "", map[string]bool{"S": true}
	compared := 0
	for key, it := range items(chosen, "schedules/S") {
		if it.PagerDuty.Type != timelineKind {
			continue
		}
		compared++
		want, ok := explicit[key]
		if !ok || it.Action != want.Action || string(it.Payload) != string(want.Payload) || !slices.Equal(it.DependsOn, want.DependsOn) ||
			it.JSM == nil || want.JSM == nil || *it.JSM != *want.JSM {
			t.Fatalf("%s differs from the explicit activation plan's item: %+v\nwant %+v", key, it, want)
		}
	}
	if compared == 0 {
		t.Fatal("no enable items to compare")
	}
	step.Enable = nil
	if later := plan().Version; enables(later) || later.Hash == chosen.Hash {
		t.Fatalf("the choice outlived its plan: %+v", later.Plan.Items)
	}
	step.Auto, step.Stage, step.Enable = false, true, map[string]bool{"S": true}
	if v := plan().Version; enables(v) || !slices.ContainsFunc(v.Plan.Messages, func(m messages.Message) bool { return m.Code == "unused_schedule_activation" }) {
		t.Fatalf("a stage plan took the choice: %+v", v.Plan.Messages)
	}
	// Beside the mode that enables every matching schedule the choice is
	// refused: S2 is named and not ready, and S, not named, would be enabled.
	step.Cutover, step.Enable = "activate", map[string]bool{"S2": true}
	pd, err := engine.Read(ctx, review.PagerDuty)
	if err != nil {
		t.Fatal(err)
	}
	jsm, err := engine.Read(ctx, review.JSM)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := engine.Plan(ctx, pd, jsm); err == nil {
		t.Fatalf("a narrower choice was planned as a bulk activation: %+v", got.Version.Plan.Items)
	}

	for _, r := range site.Requests()[writes:] {
		if r.Method != "GET" {
			t.Fatalf("planning wrote to JSM: %s %s", r.Method, r.Path)
		}
	}
}

// A shift-based schedule has responders on call at the same time, and an
// absence that empties one of them alone. It advances like any other: the
// lanes and both scoped overrides are staged, then compared together, and
// the enable still waits for the operator's choice.
func TestAutoAdvancesConcurrentShiftsWithAScopedAbsence(t *testing.T) {
	ctx := t.Context()
	now := at("2027-01-03T00:00:00Z")
	clock := func() time.Time { return now }
	src, site := pdfake.New(t, "test-key"), newSite(t)
	src.List("/schedules", "schedules", nil)
	src.List("/v3/schedules", "schedules", []any{reference{"P1"}})
	src.Answer("/v3/schedules/P1", shiftJSON(t, "based"))
	plain, _ := shiftFixture(t)
	plain.Custom, plain.Final = nil, rendered{}
	src.Fail("/v3/schedules/P1", pdfake.Fault{Status: 200, Body: map[string]any{"schedule": plain}})
	src.Answer("/v3/schedules/P1/overrides", shiftJSON(t, "overrides"))
	path := site.OpsPath(schedulesPath)
	site.List("GET", path, "values", nil)
	step := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud"), JSMPlan: "premium", Auto: true, UsersVerified: true, now: clock}
	engine := journalEngine(t, clock, verifiedUsers{}, &step)
	first := refreshShiftPlan(t, engine)
	lanes := []string{"schedules/P1/rotation/R1/event/E1", "schedules/P1/rotation/R2/event/E2", "schedules/P1/custom/CS"}
	swap, absence := "schedules/P1/override/O1", "schedules/P1/override/O2"
	created := map[string]review.Item{}
	for _, it := range first.Plan.Items {
		if strings.HasPrefix(it.Key, "schedules/P1") {
			if it.Action != review.Create || it.PagerDuty.Type == timelineKind {
				t.Fatalf("first pass proposes %s for %s", it.Action, it.Key)
			}
			created[it.Key] = it
		}
	}
	if len(created) != 6 {
		t.Fatalf("expected the schedule, three lanes and two scoped overrides: %v %+v", len(created), first.Plan.Messages)
	}
	// The absence empties the custom shift alone, so it names that lane
	// and no user. The other lanes keep their responders.
	gone, err := decode(created[absence])
	if err != nil || gone.Override == nil || gone.Override.User != noOne || gone.Override.RotationKey != lanes[2] {
		t.Fatalf("scoped absence: %+v %v", created[absence], err)
	}
	if held, err := decode(created[swap]); err != nil || held.Override == nil || held.Override.User != "B" || held.Override.RotationKey != lanes[0] {
		t.Fatalf("scoped replacement: %+v %v", created[swap], err)
	}

	deps := run.Results{}
	var decisions []review.MappingDecision
	for _, id := range []string{"A", "B", "C", "D"} {
		decisions = append(decisions, review.MappingDecision{PagerDutyID: id, Decision: "accept", AccountID: "account-" + id})
		deps[userKey(id)] = run.Result{State: review.Done, JSM: &review.Ref{Type: "user", ID: "account-" + id}}
	}
	parent := scheduleBody{ID: "S1", Name: "Support", Zone: "Etc/UTC", Description: stagedDescription + "P1", Enabled: new(bool)}
	site.Answer("POST", path, 201, parent)
	site.Answer("GET", path+"/S1", 200, parent)
	rots, ovs := path+"/S1/rotations", path+"/S1/overrides"
	var saved []any
	var creates []jsmfake.Fault
	for j, key := range lanes {
		p, err := decode(created[key])
		if err != nil || p.Rotation == nil {
			t.Fatalf("%s: %v", key, err)
		}
		body := p.Rotation.body(deps)
		body.ID = []string{"J1", "J2", "J3"}[j]
		saved = append(saved, body)
		creates = append(creates, jsmfake.Fault{Status: 201, Body: body})
		site.Answer("GET", rots+"/"+body.ID, 200, body)
	}
	site.Fail("POST", rots, creates...)
	site.List("GET", rots, "values", saved)
	site.List("GET", ovs, "values", nil)
	cover := overrideBody{Alias: "swap", Responder: responder{"user", "account-B"}, Start: at("2027-01-04T11:00:00Z"), End: at("2027-01-04T13:00:00Z"), RotationIDs: []string{"J1"}}
	empty := overrideBody{Alias: "empty", Responder: responder{Type: "noone"}, Start: at("2027-01-04T12:00:00Z"), End: cover.End, RotationIDs: []string{"J3"}}
	site.Fail("POST", ovs, jsmfake.Fault{Status: 201, Body: cover}, jsmfake.Fault{Status: 201, Body: empty})
	site.Answer("GET", ovs+"/swap", 200, cover)
	site.Answer("GET", ovs+"/empty", 200, empty)
	if _, err := engine.SaveMappingApproval(ctx, first, "admin", decisions); err != nil {
		t.Fatal(err)
	}
	result, err := engine.Apply(ctx, first, review.Confirmation{PlanVersion: first.Version, PlanHash: first.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
	if err != nil || result.Record.State != review.Completed || result.Record.Counts().Done != len(first.Plan.Items) {
		t.Fatalf("staging: %v %+v", err, result.Record.Entries)
	}
	writes := len(site.Requests())

	site.List("GET", path, "values", []any{parent})
	site.List("GET", ovs, "values", []any{cover, empty})
	second := planReadingOnly(t, engine, review.JSM)
	var check review.Item
	for _, it := range second.Plan.Items {
		if it.Action == review.Update || it.Action == review.Create {
			t.Fatalf("the second pass writes %s", it.Key)
		}
		if it.Key == "schedules/P1/verify" {
			check = it
		}
	}
	if check.Action != review.Verify || check.PagerDuty == nil || check.PagerDuty.Type != timelineKind {
		t.Fatalf("no comparison of the staged lanes: %+v", second.Plan.Messages)
	}
	// One comparison reads every lane, so a lane that lost its responder
	// cannot hide behind another that is still staffed.
	for _, key := range append(lanes, swap, absence) {
		if !slices.Contains(check.DependsOn, key) {
			t.Fatalf("comparison does not wait for %s: %v", key, check.DependsOn)
		}
	}
	p, err := decode(check)
	if err != nil || len(p.Timeline.Rotations) != len(lanes) {
		t.Fatalf("comparison covers %d lanes: %v", len(p.Timeline.Rotations), err)
	}

	step.Enable = map[string]bool{"P1": true}
	var updates []string
	for _, it := range planReadingOnly(t, engine, review.JSM).Plan.Items {
		if it.Action == review.Update {
			updates = append(updates, it.Key)
		}
	}
	if len(updates) != 1 || !strings.HasPrefix(updates[0], "schedules/P1/") {
		t.Fatalf("expected one enable of the chosen schedule: %v", updates)
	}
	for _, r := range site.Requests()[writes:] {
		if r.Method != "GET" {
			t.Fatalf("planning wrote to JSM: %s %s", r.Method, r.Path)
		}
	}
}
