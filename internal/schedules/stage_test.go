package schedules

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func TestOwnerDecisions(t *testing.T) {
	for _, bad := range []string{"S=x,S=y", "S", "S=x,", "S=x/y", "=x", "S=x=y"} {
		if _, err := ParseOwners(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	earlier := map[string]review.Item{"teams/A": {Action: review.Map}, "teams/B": {Action: review.Create}, "teams/B/operations": {Action: review.Create}}
	for _, tc := range []struct {
		plan         string
		teams        []reference
		choice, want string
	}{
		{"premium", nil, "", "blocked"},
		{"standard", []reference{}, "", ""},
		{"free", []reference{}, "", "blocked"},
		{"free", []reference{}, "S=A", "teams/A"},
		{"premium", []reference{{"A"}}, "", "teams/A"},
		{"free", []reference{{"B"}}, "", "teams/B/operations"},
		{"standard", []reference{{"A"}}, "S=B", "blocked"},
		{"standard", []reference{{"A"}, {"B"}}, "", "blocked"},
		{"standard", []reference{{"A"}, {"B"}}, " S = B ", "teams/B/operations"},
		{"standard", []reference{{"X"}}, "", "blocked"},
	} {
		owners, err := ParseOwners(tc.choice)
		if err != nil {
			t.Fatal(err)
		}
		got, reason := (Step{Owners: owners, JSMPlan: tc.plan}).owner("S", inventory{Owners: tc.teams}, earlier)
		if reason != "" {
			got = "blocked"
		}
		if got != tc.want {
			t.Errorf("%+v: %s (%s)", tc, got, reason)
		}
	}
}

func TestDeclinedTeamOperationsBlocksSchedule(t *testing.T) {
	const owner = "teams/T/operations"
	d := destination{Source: "S", Name: "Support", Zone: "Etc/UTC", OwnerKey: owner}
	raw, err := json.Marshal(proposal{destination: d})
	if err != nil {
		t.Fatal(err)
	}
	item := review.Item{Key: scheduleKey("S"), Action: review.Create, PagerDuty: &review.Ref{Type: "schedule", ID: "S"},
		DependsOn: []string{owner}, Payload: raw}
	site := newSite(t)
	step := Step{Ops: ops.New(site.Client(), "cloud")}
	out, err := step.Apply(t.Context(), item, run.Results{owner: {State: review.Declined}})
	if err != nil || !out.Declined || len(out.Messages) != 1 || !strings.Contains(out.Messages[0].Text, owner) || len(site.Requests()) != 0 {
		t.Fatalf("schedule with deferred Operations: %+v, %v", out, err)
	}
}

func TestPlannerRefusesUnsafeStages(t *testing.T) {
	src, w := overlapFixture(true)
	p := src.convert(w, src.Overrides.Entries)
	if p.Problem != "" {
		t.Fatal(p.Problem)
	}
	i := inventory{Model: "v2", Name: "Support", Owners: []reference{}, Zone: src.Zone, Preview: &p, Policies: []reference{{"Escalation"}}}
	s := Step{Stage: true, JSMPlan: "premium"}
	prior := map[string]review.Item{}
	for _, id := range []string{"Lee", "Sam", "Kim", "Pat"} {
		prior[userKey(id)] = review.Item{Action: review.Verify, ApprovalFor: id}
	}
	plan := func(targets map[string]inventory) run.Planned {
		t.Helper()
		result := run.Planned{Items: []review.Item{{Key: scheduleKey("S"), PagerDuty: &review.Ref{Type: "schedule", ID: "S"}}}}
		if err := s.stage(&result, run.PlanInput{Earlier: prior}, map[string]inventory{"S": i}, targets); err != nil {
			t.Fatal(err)
		}
		return result
	}
	check := func(got run.Planned, reason string) {
		t.Helper()
		if len(got.Items) != 1 || got.Items[0].Action != review.Manual || len(got.Messages) != 1 ||
			!strings.Contains(got.Messages[0].Text, reason) || !strings.Contains(got.Messages[0].Text, "Dependent policies") {
			t.Fatalf("expected %q, got %+v", reason, got)
		}
	}
	check(plan(map[string]inventory{"J1": {Name: " SUPPORT "}}), "J1")
	p.Problem = "different responders"
	check(plan(nil), "unverified")
	p.Problem = ""
	// Even though the other layer completely masks Lee, the layer needs a mapping.
	delete(prior, "users/Lee")
	check(plan(nil), "Lee")
	prior["users/Lee"] = review.Item{Action: review.Verify, ApprovalFor: "Lee"}
	delete(prior, "users/Pat")
	got := plan(nil)
	if len(got.Items) != 3 || got.Items[0].Action != review.Create || got.Items[2].Action != review.Manual {
		t.Fatalf("missing override responder: %+v", got)
	}
	o := got.Items[2]
	if o.PagerDuty == nil || o.PagerDuty.Type != overrideKind || o.PagerDuty.ID != strings.TrimPrefix(o.Key, "schedules/") ||
		len(got.Messages) != 1 || got.Messages[0].Class != messages.ManualTask || got.Messages[0].Item != o.Key || !strings.Contains(got.Messages[0].Text, "Pat") {
		t.Fatalf("missing override task or reference: %+v %+v", o, got.Messages)
	}
	s.Owners = map[string]string{"S9": "T", "S2": "T"}
	if bad := plan(nil).Messages[0]; bad.Code != "invalid_schedule_owner" || bad.Class != messages.Warning || !strings.Contains(bad.Text, "S2, S9") {
		t.Fatalf("unmatched owner settings: %+v", bad)
	}
}

func TestRotationIdentitySurvivesLayerBoundaries(t *testing.T) {
	src, w := overlapFixture(false)
	for _, boundary := range []string{"start", "end"} {
		t.Run(boundary, func(t *testing.T) {
			layers := slices.Clone(src.Layers)
			atChange := w.Start.Add(24 * time.Hour)
			if boundary == "start" {
				layers[0].Start = atChange
			} else {
				layers[0].End = atChange
			}
			rotations := func(start time.Time) map[string]string {
				t.Helper()
				rs, _, err := planRotations(layers, period{start, w.End}, time.UTC)
				if err != nil {
					t.Fatal(err)
				}
				got := map[string]string{}
				for _, r := range rs {
					if r.EndDate == nil {
						got[r.Layer] = r.Name + "/" + r.SourceKey
					}
				}
				return got
			}
			before, after := rotations(w.Start), rotations(atChange)
			if before["PRIMARY"] == "" || before["PRIMARY"] != after["PRIMARY"] {
				t.Fatalf("surviving layer renamed: %v -> %v", before, after)
			}
		})
	}
}

func TestFailedSuppressionOnlyBlocksUntilItsEnd(t *testing.T) {
	end := at("2027-01-03T00:00:00Z")
	key := "schedules/S/rotation/B/1/open/suppress"
	p := proposal{Override: &assignment{MaskEnds: map[string]time.Time{key: end}}}
	item := review.Item{DependsOn: []string{key, "users/D"}}
	deps := run.Results{
		key:       {State: review.Failed},
		"users/D": {State: review.Done, JSM: &review.Ref{Type: "user", ID: "account-D"}},
	}
	if reason := p.ready(item, deps, end.Add(-time.Nanosecond)); !strings.Contains(reason, key) {
		t.Fatalf("ignored a live suppression: %q", reason)
	}
	if reason := p.ready(item, deps, end); reason != "" {
		t.Fatalf("expired suppression blocked the override: %q", reason)
	}
	delete(deps, "users/D")
	if reason := p.ready(item, deps, end); !strings.Contains(reason, "users/D") {
		t.Fatalf("missing user after expiry: %q", reason)
	}
}

func TestOverrideKeepsHorizonOverflowAndCoversGap(t *testing.T) {
	w := period{at("2027-01-01T00:00:00Z"), at("2028-01-01T00:00:00Z")}
	o := entry{w.End.Add(-time.Hour), w.End.Add(3 * time.Hour), reference{"Pat"}}
	source := pdSchedule{Zone: "Etc/UTC", Overrides: rendered{Entries: []entry{o}}, Final: rendered{Entries: []entry{o}}}
	p := source.convert(w, source.Overrides.Entries)
	if p.Problem != "" || len(p.Rotations) != 0 || len(p.Overrides) != 1 || p.Overrides[0] != o {
		t.Fatalf("gap: %+v", p)
	}
}

func TestRotationScopeAndOverrideLookup(t *testing.T) {
	now := at("2027-01-01T09:00:00Z")
	deps := run.Results{
		"schedules/S":            {State: review.Done, JSM: &review.Ref{Type: staged, ID: "J1"}},
		"schedules/S/rotation/1": {State: review.Done, JSM: &review.Ref{Type: rotationKind, ID: "R1"}},
		"schedules/S/rotation/2": {State: review.Done, JSM: &review.Ref{Type: rotationKind, ID: "R2"}},
		"users/Pat":              {State: review.Done, JSM: &review.Ref{Type: "user", ID: "pat-account"}},
	}
	deps["schedules/S/enable"] = deps["schedules/S"]
	d := destination{Source: "S", Name: "Support", Zone: "Etc/UTC", Active: true}
	p := proposal{destination: d, Override: &assignment{RotationKey: "schedules/S/rotation/2", End: now.Add(8 * time.Hour)}}
	mask, err := p.item(run.PlanInput{}, "schedules/S/rotation/2/suppress", overrideKind, "mask", []string{"schedules/S", "schedules/S/rotation/1", "schedules/S/rotation/2", "schedules/S/enable"})
	if err != nil {
		t.Fatal(err)
	}
	site := newSite(t)
	s := Step{Ops: ops.New(site.Client(), "cloud"), now: func() time.Time { return now }}
	path := site.OpsPath(schedulesPath + "/J1")
	parent := d.body(deps)
	parent.ID = "J1"
	*parent.Enabled = true
	site.Answer("GET", path, 200, parent)
	// Stage-time creates must still refuse an enabled schedule.
	future := p
	future.Active = false
	future.Override = &assignment{User: "Pat", Start: now.Add(time.Hour), End: now.Add(2 * time.Hour)}
	stagedItem, err := future.item(run.PlanInput{}, "schedules/S/future", overrideKind, "future", []string{"schedules/S", "users/Pat"})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := s.Apply(t.Context(), stagedItem, deps); err != nil || !out.Declined || len(site.Requests()) != 1 || site.Requests()[0].Method != "GET" {
		t.Fatalf("staging on enabled parent: %+v %v", out, err)
	}
	ids := []any{reference{"R2"}, reference{"R1"}}
	site.List("GET", path+"/rotations", "values", ids)
	site.List("GET", path+"/overrides", "values", nil)
	made := overrideBody{Alias: "mask-2", Start: now, End: now.Add(8 * time.Hour), Responder: responder{Type: "noone"}, RotationIDs: []string{"R2"}}
	site.Answer("POST", path+"/overrides", 201, made)
	result, err := s.Apply(t.Context(), mask, deps)
	if err != nil || result.JSM == nil || result.JSM.ID != made.Alias {
		t.Fatalf("%+v %v", result, err)
	}
	requests := site.Requests()
	var body overrideBody
	if err := json.Unmarshal(requests[len(requests)-1].Body, &body); err != nil || body.Responder.Type != "noone" || !slices.Equal(body.RotationIDs, []string{"R2"}) {
		t.Fatalf("%+v %v", body, err)
	}
	if got := requests[len(requests)-1].Create; got != "schedule_override" {
		t.Fatalf("the create named the kind %q, want schedule_override", got)
	}
	wrong := made
	wrong.RotationIDs = []string{"R1"}
	site.List("GET", path+"/overrides", "values", []any{wrong})
	if got, err := s.Lookup(t.Context(), mask, deps, nil); err != nil || got.Outcome != run.LookupNotFound {
		t.Fatalf("wrong scope: %+v %v", got, err)
	}
	site.List("GET", path+"/overrides", "values", []any{made, made})
	if got, err := s.Lookup(t.Context(), mask, deps, nil); err != nil || got.Outcome != run.LookupUnattributed {
		t.Fatalf("ambiguous: %+v %v", got, err)
	}
	before := len(site.Requests())
	site.List("GET", path+"/rotations", "values", []any{reference{"replaced"}})
	if out, err := s.Apply(t.Context(), mask, deps); err != nil || !out.Declined {
		t.Fatalf("changed IDs: %+v %v", out, err)
	}
	*parent.Enabled = false
	site.Answer("GET", path, 200, parent)
	if out, err := s.Apply(t.Context(), mask, deps); err != nil || !out.Declined || !strings.Contains(out.Messages[0].Text, "name") || !strings.Contains(out.Messages[0].Text, "description") {
		t.Fatalf("disabled: %+v %v", out, err)
	}
	for _, req := range site.Requests()[before:] {
		if req.Method != "GET" {
			t.Fatalf("unexpected mutation: %+v", req)
		}
	}
}

func TestScheduleAndRotationRecoveryRequiresAttribution(t *testing.T) {
	ctx := t.Context()
	site := newSite(t)
	src := pdfake.New(t, "test-key")
	src.Answer("/schedules/S", map[string]any{"schedule": map[string]string{"id": "S", "type": "schedule"}})
	s := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud")}
	d := destination{Source: "S", Name: "Support", Zone: "Europe/Zurich", Window: period{at("2027-01-01T00:00:00Z"), at("2028-01-01T00:00:00Z")}, OwnerKey: "teams/A"}
	deps := run.Results{"teams/A": {State: review.Done, JSM: &review.Ref{Type: "team", ID: "TA"}}}
	raw, err := json.Marshal(proposal{destination: d})
	if err != nil {
		t.Fatal(err)
	}
	it := review.Item{Action: review.Create, Key: scheduleKey("S"), PagerDuty: &review.Ref{Type: "schedule", ID: "S"}, DependsOn: []string{"teams/A"}, Payload: raw}
	path := site.OpsPath(schedulesPath)
	parent := d.body(deps)
	parent.ID = "J1"
	parent.Zone = "Europe/Belgrade"
	site.List("GET", path, "values", []any{parent})
	site.List("GET", path+"/J1/rotations", "values", nil)
	site.List("GET", path+"/J1/overrides", "values", nil)
	before := read(t, s, review.JSM)
	if out, err := s.Apply(ctx, it, deps); err != nil || !out.Declined {
		t.Fatalf("new name collision: %+v %v", out, err)
	}
	if got, err := s.Lookup(ctx, it, deps, before); err != nil || got.Outcome != run.LookupUnattributed {
		t.Fatalf("adopted existing schedule: %+v %v", got, err)
	}
	parent.ID = "J2"
	site.List("GET", path, "values", []any{parent})
	got, err := s.Lookup(ctx, it, deps, before)
	if err != nil || got.Outcome != run.LookupFound || got.JSM.ID != "J2" {
		t.Fatalf("missing new schedule: %+v %v", got, err)
	}
	deps[it.Key] = run.Result{State: review.Done, JSM: got.JSM}
	deps["users/A"] = run.Result{State: review.Done, JSM: &review.Ref{Type: "user", ID: "account-A"}}
	site.Answer("GET", path+"/J2", 200, parent)
	r := rotation{Name: "Rotation 1 (L)", StartDate: at("2027-01-01T00:00:00Z"), Type: "daily", Length: 1, Participants: []string{"A"}}
	p := proposal{destination: d, Rotation: &r}
	rot, err := p.item(run.PlanInput{}, it.Key+"/rotation/1", rotationKind, r.Name, []string{it.Key, "users/A"})
	if err != nil {
		t.Fatal(err)
	}
	body := r.body(deps)
	body.ID = "R1"
	site.List("GET", path+"/J2/rotations", "values", []any{body})
	if got, err := s.Lookup(ctx, rot, deps, before); err != nil || got.Outcome != run.LookupFound || got.JSM.ID != "R1" {
		t.Fatalf("missing rotation: %+v %v", got, err)
	}
	body.Participants[0].ID = "account-other"
	site.List("GET", path+"/J2/rotations", "values", []any{body})
	if got, err := s.Lookup(ctx, rot, deps, before); err != nil || got.Outcome != run.LookupUnattributed {
		t.Fatalf("accepted changed rotation: %+v %v", got, err)
	}
	for _, req := range site.Requests() {
		if req.Method != "GET" {
			t.Fatalf("unexpected mutation: %+v", req)
		}
	}
}

func TestRotationReceiptWeekdayRestrictionOrder(t *testing.T) {
	windows := func(days ...string) []clockWindow {
		var result []clockWindow
		for _, day := range days {
			result = append(result, clockWindow{StartDay: day, EndDay: day, StartHour: 9, EndHour: 17})
		}
		return result
	}
	end := at("2026-12-31T09:00:00Z")
	want := rotationBody{
		Name: "Weekday rotation", Type: "daily", Length: 1, Start: at("2026-12-28T09:00:00Z"), End: &end,
		Participants: []responder{{"user", "A"}, {"user", "B"}},
		Restriction:  &timeRestriction{Type: "weekday-and-time-of-day", Weekly: windows("monday", "tuesday", "wednesday", "thursday", "friday")},
	}
	// The staging API returned these five windows in this order on create and readback.
	got := want
	got.ID = "R1"
	got.Restriction = &timeRestriction{Type: want.Restriction.Type, Weekly: windows("thursday", "friday", "tuesday", "monday", "wednesday")}
	if !got.matches(want) {
		t.Error("rejected the same weekday windows in JSM readback order")
	}
	got.Participants = []responder{{"user", "B"}, {"user", "A"}}
	if got.matches(want) {
		t.Error("accepted a different participant order")
	}
	got.Participants = want.Participants
	got.Restriction.Weekly[0].EndMin = 30
	if got.matches(want) {
		t.Error("accepted a changed restriction end")
	}
	got.Restriction.Weekly[0] = got.Restriction.Weekly[1]
	if got.matches(want) {
		t.Error("accepted a duplicate Friday in place of Thursday")
	}
	got.Restriction.Weekly = got.Restriction.Weekly[1:]
	if got.matches(want) {
		t.Error("accepted a missing weekday")
	}
}

func TestOverrideIdentity(t *testing.T) {
	now := at("2027-01-01T09:00:00Z")
	want := overrideBody{Start: now.Add(time.Hour), End: now.Add(8 * time.Hour), Responder: responder{"user", "A"}}
	got := want
	got.Alias = "alias"
	if !got.matches(want, now) {
		t.Fatal("future match missed")
	}
	got.Start = now.Add(2 * time.Hour)
	if got.matches(want, now) {
		t.Fatal("matched different future start")
	}
	now = now.Add(3 * time.Hour)
	if !got.matches(want, now) {
		t.Fatal("missed clamped assignment")
	}
	got.Responder.ID = "B"
	if got.matches(want, now) {
		t.Fatal("matched different user")
	}
	got.Responder.ID = "A"
	got.End = got.End.Add(time.Second)
	if got.matches(want, now) {
		t.Fatal("matched different end")
	}
}
