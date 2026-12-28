package schedules

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func TestWideningNeedsExplicitScheduleChoice(t *testing.T) {
	start := at("2027-01-04T00:00:00Z")
	w := period{start, start.Add(24 * time.Hour)}
	// B covers the gaps around A. The widened half-hour changes B to A.
	early := entry{start.Add(9 * time.Hour), start.Add(9*time.Hour + 30*time.Minute), reference{"A"}}
	all := entry{start, w.End, reference{"B"}}
	layerFor := func(id string, e entry, restrict []restriction) layer {
		return layer{reference: reference{id}, rendered: rendered{Entries: []entry{e}}, Start: start, End: w.End, Anchor: start, Turn: 86400, Users: []layerUser{{e.User}}, Restrictions: restrict}
	}
	src := pdSchedule{Zone: "Etc/UTC", Layers: []layer{layerFor("L1", early, []restriction{{Type: "daily_restriction", Start: "09:00:00", Duration: 1800}}), layerFor("L2", all, []restriction{})},
		Overrides: rendered{Entries: []entry{}}, Final: rendered{Entries: []entry{{start, early.Start, all.User}, early, {early.End, w.End, all.User}}}}
	p := src.convert(w, nil)
	onlyEarly := src
	onlyEarly.Layers = onlyEarly.Layers[:1]
	onlyEarly.Final.Entries = []entry{early}
	only := onlyEarly.convert(w, nil)
	if only.Problem != "" || !slices.Equal(only.Coverage, []period{{early.Start, early.End}}) {
		t.Fatalf("widening must not hide a PagerDuty coverage gap: %+v %s", only.Coverage, only.Problem)
	}
	if p.Problem != "" || !p.Timing.needsWidening() || !strings.Contains(strings.Join(p.details(src.Zone), " "), "09:00:00–09:30:00 to 09:00:00–10:00:00") {
		t.Fatalf("preview %+v", p)
	}
	pd, site := pdfake.New(t, "test-key"), newSite(t)
	if !strings.Contains(strings.Join(p.Notes, " "), "lower layer L2") {
		t.Fatalf("preview must identify whose on-call coverage changes: %v", p.Notes)
	}
	src.ID, src.Type, src.Name, src.Teams = "S", "schedule", "Primary", []reference{}
	pd.List("/schedules", "schedules", []any{reference{"S"}})
	pd.List("/v3/schedules", "schedules", nil)
	pd.Answer("/schedules/S", map[string]any{"schedule": src})
	pd.Answer("/schedules/S/overrides", map[string]any{"overrides": []entry{}})
	site.List("GET", site.OpsPath("/v1/schedules"), "values", nil)
	s := Step{PD: pd.Client(), Ops: ops.New(site.Client(), "cloud"), Stage: true, JSMPlan: "premium"}
	snap, err := discover.Read(t.Context(), testkit.NewStore(t), review.PagerDuty, review.MigrationAccount{ID: "example.pagerduty.com"}, []discover.Reader{s}, func() time.Time { return start })
	if err != nil || !snap.Complete() {
		t.Fatalf("persisted read: %+v, %v", snap, err)
	}
	input := run.PlanInput{Earlier: map[string]review.Item{}, PagerDuty: snap, JSM: read(t, s, review.JSM)}
	for _, user := range []string{"A", "B"} {
		input.Earlier[userKey(user)] = review.Item{Action: review.Verify, ApprovalFor: user}
	}
	s.Stage = false
	s.Widen = map[string]bool{"OTHER": true, "S": true}
	pl, err := s.Plan(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	var unused, unmatched bool
	for _, msg := range pl.Messages {
		unused = unused || msg.Code == "unused_schedule_widening"
		unmatched = unmatched || msg.Code == "invalid_schedule_widening" && strings.Contains(msg.Text, "OTHER")
	}
	if !unused || !unmatched || !strings.Contains(strings.Join(pl.SchedulePreviews[0].Details, " "), "--widen-schedule-windows S.") {
		t.Fatal(pl)
	}
	s.Stage = true
	for _, choice := range []string{"", "OTHER", "S"} {
		s.Widen, err = ParseWiden(choice)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := s.Plan(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		report := string(review.RenderSchedulePreviews(snap.Read(), plan.SchedulePreviews))
		if !strings.Contains(report, "09:00:00–09:30:00 to 09:00:00–10:00:00") || !strings.Contains(report, "Review the original and proposed times for") {
			t.Fatal(report)
		}
		if choice != "S" {
			if len(plan.Items) != 1 || plan.Items[0].Action != review.Manual || !strings.Contains(plan.Messages[len(plan.Messages)-1].Text, "--widen-schedule-windows S") {
				t.Fatalf("choice=%q: %+v", choice, plan)
			}
			continue
		}
		if len(plan.Items) != 3 || plan.Items[0].Action != review.Create || !slices.Contains(plan.Items[0].Details, p.Notes[0]) {
			t.Fatalf("approved: %+v", plan.Items)
		}
		want := early.End.Add(time.Minute)
		if got := p.Rotations[0].render(time.UTC, w).at(want); got != "A" {
			t.Fatalf("widened responder %q", got)
		}
		if got := p.Rotations[1].render(time.UTC, w).at(want); got != "" {
			t.Fatalf("lower layer also pages %q", got)
		}
	}
}

func TestRepresentableHalfHourNeedsNoChoice(t *testing.T) {
	start := at("2027-01-04T00:00:00Z")
	w := period{start, start.AddDate(0, 0, 7)}
	base := layer{reference: reference{"L"}, Start: start, Anchor: start, Turn: 86400, Users: []layerUser{{reference{"A"}}}, Restrictions: []restriction{{Type: "daily_restriction", Start: "09:30:00", Duration: 1800}}}
	if _, changes, _, err := planLayerTimes([]layer{base}, w, time.UTC); err != nil || len(changes) != 0 {
		t.Fatalf("09:30–10:00: %v %v", changes, err)
	}
	base.Restrictions[0].Start = "09:00:00"
	// On Monday the preceding half-hour joins this restriction, so only
	// the other six weekdays need to end at 10:00.
	base.Restrictions = append(base.Restrictions, restriction{Type: "weekly_restriction", Day: 1, Start: "08:30:00", Duration: 1800})
	rotations, changes, _, err := planLayerTimes([]layer{base}, w, time.UTC)
	if err != nil || len(changes) != 6 || len(rotations) != 1 {
		t.Fatal(rotations, changes, err)
	}
	lane := rotations[0].render(time.UTC, w)
	if lane.at(start.Add(9*time.Hour+45*time.Minute)) != "" || lane.at(start.Add(33*time.Hour+45*time.Minute)) != "A" {
		t.Fatal(lane)
	}
}

func TestRoundedCustomShiftKeepsScopedOverrideEdges(t *testing.T) {
	data, overrides := shiftFixture(t)
	custom := &data.Custom[0]
	original := custom.Start.Add(10 * time.Minute)
	custom.Start = original
	for i := range data.Final.Assignments {
		a := &data.Final.Assignments[i]
		if a.Source.Shift == custom.ID && a.Start.Equal(original.Add(-10*time.Minute)) {
			a.Start = original
		}
	}
	p := preview{ShiftBased: true, Window: period{at("2027-01-03T00:00:00Z"), at("2027-01-08T00:00:00Z")}}
	if err := p.convertShifts(data, overrides, time.UTC); err != nil || len(p.Timing) != 1 || p.Timing.needsWidening() {
		t.Fatal(p, err)
	}
	if !strings.Contains(strings.Join(p.Notes, " "), "10:10:00Z") {
		t.Fatal(p.Notes)
	}
	// A scoped override moved into the ten minutes added by rounding.
	for i := range overrides {
		if overrides[i].Shift == custom.ID {
			overrides[i].Start = original.Add(-time.Minute)
		}
	}
	if _, err := p.computedTimelines(data.Final.Assignments, overrides, time.UTC); err == nil || !strings.Contains(err.Error(), "scoped override") {
		t.Fatal(err)
	}
}

func TestQuarterHourZoneKeepsRestrictedEventOpening(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kathmandu")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2027, 1, 4, 9, 0, 0, 0, loc)
	e := newCutoverEvent(start, 8*time.Hour, loc.String(), "FREQ=DAILY;COUNT=2", "A", "B")
	p := preview{Window: period{start.Add(-time.Hour), start.AddDate(0, 0, 2)}}
	source := pdSchedule{Rotations: []shiftRotation{{reference{"R1"}, []shiftEvent{e}}}, Custom: []customShift{}}
	for i, id := range []string{"A", "B"} {
		a := start.AddDate(0, 0, i)
		row := computedShift{Start: a, End: a.Add(8 * time.Hour), Member: shiftMember{"user_member", id}}
		row.Source.Rotation = "R1"
		source.Final.Assignments = append(source.Final.Assignments, row)
	}
	if err := p.convertShifts(source, []shiftOverride{}, loc); err != nil {
		t.Fatal(err)
	}
	if !p.Rotations[0].StartDate.Equal(start.Add(-15*time.Minute)) || !strings.Contains(strings.Join(p.Notes, " "), "03:15:00Z to 2027-01-04T03:00:00Z") {
		t.Fatal(p)
	}
}

func TestWidenedShiftStillRequiresExactLiveCoverage(t *testing.T) {
	now := at("2027-01-04T00:00:00Z")
	a := now.Add(9 * time.Hour)
	e := newCutoverEvent(a, slot, "Etc/UTC", "FREQ=DAILY;COUNT=2", "A", "B")
	b := a.AddDate(0, 0, 1)
	raw := []entry{{a, a.Add(slot), reference{"A"}}, {b, b.Add(slot), reference{"B"}}}
	want := []entry{{a, a.Add(time.Hour), reference{"A"}}, {b, b.Add(time.Hour), reference{"B"}}}
	inside := cutoverTimes{planned: now, start: a.Add(45 * time.Minute)}
	p := preview{Window: period{now, now.AddDate(0, 0, 3)}}
	data := eventFixture(e, []computedShift{assignmentAt(a, a.Add(slot), "A"), assignmentAt(b, b.Add(slot), "B")})
	if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err != nil || len(p.Coverage) != 2 || !p.Coverage[0].End.Equal(a.Add(slot)) {
		t.Fatalf("widening must not hide a PagerDuty coverage gap: %+v %v", p.Coverage, err)
	}
	base := map[string][]entry{"rotation/R1/event/E1": want}
	t.Run("activation inside widened tail", func(t *testing.T) {
		checkEventCutover(t, inside, e, e, []reference{}, raw, stagedEvent{base: base, final: base}, "")
	})
	t.Run("missing final coverage inside widened tail", func(t *testing.T) {
		final := map[string][]entry{"rotation/R1/event/E1": {raw[0], want[1]}}
		checkEventCutover(t, inside, e, e, []reference{}, raw, stagedEvent{base: base, final: final}, "Final timeline")
	})
	for _, tc := range []struct {
		name   string
		rows   []entry
		reason string
	}{
		{"reviewed widening", want, ""},
		{"unrelated gap", []entry{want[0], {b.Add(time.Second), b.Add(time.Hour), reference{"B"}}}, "Base timeline"},
		{"wrong responder inside widened half hour", []entry{{a, a.Add(slot), reference{"A"}}, {a.Add(slot), a.Add(time.Hour), reference{"B"}}, want[1]}, "Base timeline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkChangedEvent(t, cutoverTimes{planned: now, start: now}, e, e, []reference{}, raw, tc.rows, tc.reason)
		})
	}
}
