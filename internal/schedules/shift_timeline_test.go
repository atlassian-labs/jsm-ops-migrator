package schedules

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func shiftFixture(t *testing.T) (pdSchedule, []shiftOverride) {
	t.Helper()
	var detail struct{ Schedule pdSchedule }
	var exceptions struct{ Overrides []shiftOverride }
	if err := json.Unmarshal(shiftJSON(t, "based"), &detail); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(shiftJSON(t, "overrides"), &exceptions); err != nil {
		t.Fatal(err)
	}
	return detail.Schedule, exceptions.Overrides
}

func TestShiftReadFailuresKeepInventoryAndBlockStaging(t *testing.T) {
	for _, tc := range []struct {
		name, problem string
		change        func(*pdSchedule, *pdfake.Fake)
	}{
		{"missing assignments", "computed shift assignments", func(s *pdSchedule, _ *pdfake.Fake) { s.Final.Assignments = nil }},
		{"missing overrides", "incomplete", func(_ *pdSchedule, src *pdfake.Fake) { src.Answer("/v3/schedules/P1/overrides", map[string]any{}) }},
		{"override read", "Could not read shift overrides", func(_ *pdSchedule, src *pdfake.Fake) {
			src.Fail("/v3/schedules/P1/overrides", pdfake.Fault{Status: 403})
		}},
		{"custom read", "Could not read custom shifts", func(s *pdSchedule, src *pdfake.Fake) {
			s.Custom = nil
			src.Fail("/v3/schedules/P1/custom_shifts", pdfake.Fault{Status: 403})
		}},
		{"missing shift", "expected nobody, got C", func(s *pdSchedule, _ *pdfake.Fake) { s.Final.Assignments = slices.Delete(s.Final.Assignments, 3, 4) }},
		{"wrong handoff", "2027-01-04T10:59:59Z", func(s *pdSchedule, _ *pdfake.Fake) {
			s.Final.Assignments[0].End = s.Final.Assignments[0].End.Add(-time.Second)
		}},
		{"unsupported recurrence", "monthly", func(s *pdSchedule, _ *pdfake.Fake) {
			s.Rotations[1].Events[0].Recurrence = []string{"RRULE:FREQ=MONTHLY"}
		}},
		{"failed render", "could not render", func(_ *pdSchedule, src *pdfake.Fake) { src.Fail("/v3/schedules/P1", pdfake.Fault{Status: 400}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := pdfake.New(t, "test-key")
			data, _ := shiftFixture(t)
			src.Answer("/v3/schedules/P1/overrides", shiftJSON(t, "overrides"))
			tc.change(&data, src)
			src.Answer("/v3/schedules/P1", map[string]any{"schedule": data})
			s := Step{PD: src.Client(), Stage: true, JSMPlan: "premium"}
			item, err := s.readSchedule(t.Context(), scheduleAPI{"/v3/schedules", "schedule_v3", "v3"}, "P1", "Etc/UTC", at("2027-01-03T00:00:00Z"))
			if err != nil || item.Model != "v3" || item.Name != "Support" || item.Preview == nil || !item.Preview.ShiftBased || !strings.Contains(item.Preview.Problem, tc.problem) {
				t.Fatalf("inventory: %+v preview: %+v error: %v", item, item.Preview, err)
			}
			if tc.name == "unsupported recurrence" && (len(item.Preview.Rotations) > 0 || len(item.Preview.Notes) > 0) {
				t.Fatalf("partial proposal: %+v", item.Preview)
			}
			plan := run.Planned{Items: []review.Item{{Key: scheduleKey("P1"), PagerDuty: &review.Ref{Type: "schedule", ID: "P1"}}}}
			if err := s.stage(&plan, run.PlanInput{}, map[string]inventory{"P1": item}, nil); err != nil || len(plan.Items) != 1 || plan.Items[0].Action != review.Manual || !strings.Contains(plan.Messages[0].Text, "unverified") {
				t.Fatalf("stage: %+v %v", plan, err)
			}
		})
	}
}

func TestOverrideCanFillEmptyTurnAndRequiresItsOwnMapping(t *testing.T) {
	data, overrides := shiftFixture(t)
	// The empty turn belongs to the event even though PagerDuty omits it
	// from the computed assignments. The substitute is not a participant.
	fill := shiftOverride{reference: reference{"O3"}, Rotation: "R1", Start: at("2027-01-05T10:00:00Z"), End: at("2027-01-05T11:00:00Z"),
		From: shiftMember{Type: "empty_member"}, To: shiftMember{"user_member", "X"}}
	a := computedShift{Start: fill.Start, End: fill.End, Member: fill.To}
	a.Source.Rotation = fill.Rotation
	data.Final.Assignments = append(data.Final.Assignments, a)
	p := preview{ShiftBased: true, Window: period{at("2027-01-03T00:00:00Z"), at("2027-01-05T10:30:00Z")}}
	if err := p.convertShifts(data, append(overrides, fill), time.UTC); err != nil {
		t.Fatal(err)
	}
	if len(p.Scoped) != 3 || !p.Scoped[2].End.Equal(fill.End) {
		t.Fatal(p.Scoped)
	}
	earlier := map[string]review.Item{}
	for _, id := range []string{"A", "B", "C", "D"} {
		earlier[userKey(id)] = review.Item{Action: review.Verify, ApprovalFor: id}
	}
	earlier["teams/T"] = review.Item{Action: review.Map}
	s := Step{Stage: true, JSMPlan: "premium", Owners: map[string]string{"P1": "T"}}
	i := inventory{Model: "v3", Name: "Support", Owners: []reference{}, Zone: data.Zone, Preview: &p}
	plan := func() run.Planned {
		t.Helper()
		v := run.Planned{Items: []review.Item{{Key: scheduleKey("P1"), PagerDuty: &review.Ref{Type: "schedule", ID: "P1"}}}}
		if err := s.stage(&v, run.PlanInput{Earlier: earlier}, map[string]inventory{"P1": i}, nil); err != nil {
			t.Fatal(err)
		}
		return v
	}
	got := plan()
	if len(got.Items) != 7 || !slices.Contains(got.Items[0].DependsOn, "teams/T") {
		t.Fatal(got)
	}
	o := got.Items[6]
	if o.Action != review.Manual || o.Key != "schedules/P1/override/O3" || o.PagerDuty == nil ||
		*o.PagerDuty != (review.Ref{Type: overrideKind, ID: "P1/override/O3"}) ||
		len(got.Messages) != 1 || got.Messages[0].Class != messages.ManualTask || got.Messages[0].Item != o.Key {
		t.Fatalf("missing shift override task or reference: %+v %+v", o, got.Messages)
	}
	earlier[userKey("X")] = review.Item{Action: review.Verify, ApprovalFor: "X"}
	if items := plan().Items; len(items) != 7 || items[6].Action != review.Create || !slices.Contains(items[6].DependsOn, userKey("X")) {
		t.Fatal(items)
	}
	delete(earlier, userKey("D"))
	if items := plan().Items; len(items) != 1 || items[0].Action != review.Manual {
		t.Fatal(items)
	}
}

func TestScopedOverrideTracksSuppressionExpiry(t *testing.T) {
	end := at("2027-01-04T10:00:00Z")
	const event = "rotation/R1/event/E1"
	p := preview{
		Rotations: []rotation{{SourceKey: event, SuppressUntil: &end}},
		Scoped:    []scopedShift{{ID: "O1", Rotation: event, User: noOne, Start: end, End: end.Add(time.Hour)}},
	}
	parent := review.Item{Key: scheduleKey("P1")}
	d := destination{Source: "P1", Name: "Support", Zone: "Etc/UTC"}
	items, reason, err := d.children(run.PlanInput{}, parent, &p, inventory{})
	if err != nil || reason != "" || len(items) != 4 {
		t.Fatalf("children: %+v %s %v", items, reason, err)
	}
	scoped, err := decode(items[3])
	if err != nil {
		t.Fatal(err)
	}
	mask := parent.Key + "/" + event + "/suppress"
	deps := run.Results{
		parent.Key:               {State: review.Done, JSM: &review.Ref{Type: staged, ID: "S1"}},
		parent.Key + "/" + event: {State: review.Done, JSM: &review.Ref{Type: rotationKind, ID: "J1"}},
		mask:                     {State: review.Failed},
	}
	if reason := scoped.ready(items[3], deps, end.Add(-time.Nanosecond)); !strings.Contains(reason, mask) {
		t.Fatalf("ignored a live suppression: %q", reason)
	}
	if reason := scoped.ready(items[3], deps, end); reason != "" {
		t.Fatalf("expired suppression blocked the scoped override: %q", reason)
	}
}

func TestReadSeparateCustomShifts(t *testing.T) {
	data, _ := shiftFixture(t)
	src := pdfake.New(t, "test-key")
	src.Answer("/v3/schedules/P1/custom_shifts", map[string]any{"custom_shifts": data.Custom})
	data.Custom = nil
	src.Answer("/v3/schedules/P1", map[string]any{"schedule": data})
	src.Answer("/v3/schedules/P1/overrides", shiftJSON(t, "overrides"))
	s := Step{PD: src.Client()}
	item, err := s.readSchedule(t.Context(), scheduleAPI{"/v3/schedules", "schedule_v3", "v3"}, "P1", "Etc/UTC", at("2027-01-04T12:15:00Z"))
	if err != nil || item.Preview == nil || item.Preview.Problem != "" || len(item.Preview.Scoped) != 2 || len(item.Preview.Rotations) != 3 {
		t.Fatalf("preview: %+v %v", item.Preview, err)
	}
	reqs := src.Requests()
	if len(reqs) != 3 || reqs[1].Query.Encode() != reqs[2].Query.Encode() {
		t.Fatal(reqs)
	}
}

func TestShiftsRejectAmbiguousInputs(t *testing.T) {
	for _, tc := range []struct {
		problem string
		change  func(*pdSchedule, []shiftOverride)
	}{
		{"does not match one member", func(_ *pdSchedule, o []shiftOverride) { o[0].From.User = "D" }},
		{"differs", func(_ *pdSchedule, o []shiftOverride) { o[0].End = at("2027-01-04T17:00:01Z") }},
		{"ambiguous", func(_ *pdSchedule, o []shiftOverride) { o[1].Rotation = "R1" }},
		{"overlapping overrides", func(_ *pdSchedule, o []shiftOverride) { o[1] = o[0]; o[1].ID = "O2" }},
		{"identity", func(_ *pdSchedule, o []shiftOverride) { o[1].ID = o[0].ID }},
		{"invalid custom shift", func(s *pdSchedule, _ []shiftOverride) { s.Custom[0].Assignments = nil }},
		{"overlapping assignments", func(s *pdSchedule, _ []shiftOverride) {
			e := s.Rotations[0].Events[0]
			e.ID = "E3"
			s.Rotations[0].Events = append(s.Rotations[0].Events, e)
		}},
		{"unknown source", func(s *pdSchedule, _ []shiftOverride) { s.Final.Assignments[1].Source.Shift = "unknown" }},
		{"overlapping assignments", func(s *pdSchedule, _ []shiftOverride) {
			s.Final.Assignments = append(s.Final.Assignments, s.Final.Assignments[0])
		}},
	} {
		t.Run(tc.problem, func(t *testing.T) {
			data, overrides := shiftFixture(t)
			tc.change(&data, overrides)
			p := preview{Window: period{at("2027-01-03T00:00:00Z"), at("2028-01-03T00:00:00Z")}}
			if err := p.convertShifts(data, overrides, time.UTC); err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Fatalf("expected %q, got %v", tc.problem, err)
			}
		})
	}
}

// A concurrent rotation with the same user would hide a missing assignment
// if comparison only considered the union of responders.
func TestShiftComparisonKeepsSourcesSeparate(t *testing.T) {
	data, overrides := shiftFixture(t)
	data.Rotations[1].Events[0].Strategy.Members[0].User = "B"
	data.Final.Assignments[3].Member.User = "B"
	data.Final.Assignments[3].Start = at("2027-01-04T13:00:00Z")
	p := preview{Window: period{at("2027-01-03T00:00:00Z"), at("2028-01-03T00:00:00Z")}}
	if err := p.convertShifts(data, overrides, time.UTC); err == nil || !strings.Contains(err.Error(), "rotation/R2 differs from 2027-01-04T12:00:00Z to 2027-01-04T13:00:00Z") {
		t.Fatal(err)
	}
}

func TestShiftChangeTargetsOnlyTheEffectiveEvent(t *testing.T) {
	data, overrides := shiftFixture(t)
	old := twoMembers("2027-01-02T09:00:00Z", "2027-01-02T17:00:00Z", "Etc/UTC", "FREQ=DAILY", 1)
	old.ID, old.Until = "OLD", at("2027-01-04T00:00:00Z")
	data.Rotations[0].Events = append(data.Rotations[0].Events, old)
	data.Rotations[0].Events[0].Since = at("2027-01-04T10:00:00Z")
	data.Final.Assignments[0].Start = at("2027-01-04T10:00:00Z")
	slices.Reverse(data.Rotations)
	slices.Reverse(data.Final.Assignments)
	slices.Reverse(overrides)
	for _, start := range []string{"2027-01-03T18:00:00Z", "2027-01-04T00:00:00Z"} {
		p := preview{Window: period{at(start), at("2028-01-03T00:00:00Z")}}
		if err := p.convertShifts(data, overrides, time.UTC); err != nil {
			t.Fatal(err)
		}
		if len(p.Scoped) != 2 || p.Scoped[0].Rotation != "rotation/R1/event/E1" || p.Scoped[1].Rotation != "custom/CS" {
			t.Fatal(p.Scoped)
		}
		r := p.Rotations[len(p.Rotations)-3]
		if r.SuppressUntil == nil || !r.SuppressUntil.Equal(data.Final.Assignments[len(data.Final.Assignments)-1].Start) {
			t.Fatal(r)
		}
	}
}
