package schedules

import (
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func TestMovedOccurrencePreservesResponderAndNextTurn(t *testing.T) {
	anchor := at("2027-01-04T09:00:00Z")
	for _, tc := range []struct {
		name, added string
		offset      time.Duration
	}{
		{"earlier", "RDATE:20270107T070000Z", -2 * time.Hour},
		{"later", "RDATE:20270107T140000Z", 5 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCutoverEvent(anchor, 8*time.Hour, "Etc/UTC", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR;COUNT=7", "A", "B")
			e.Recurrence = append(e.Recurrence, tc.added, "EXDATE:20270107T090000Z")
			var assignments []computedShift
			for i, day := range []int{0, 1, 2, 3, 4, 7, 8} {
				start := anchor.AddDate(0, 0, day)
				if day == 3 {
					start = start.Add(tc.offset)
				}
				assignments = append(assignments, assignmentAt(start, start.Add(8*time.Hour), []string{"A", "B"}[i%2]))
			}
			p := preview{Window: period{anchor.Add(-time.Hour), anchor.AddDate(0, 0, 9)}}
			if err := p.convertShifts(eventFixture(e, assignments), []shiftOverride{}, time.UTC); err != nil {
				t.Fatal(err)
			}
			if len(p.Rotations) > maxDatedRotations {
				t.Fatalf("move needs %d rotations", len(p.Rotations))
			}
			// A second addition overlaps the replacement, even with Thursday excluded.
			e.Recurrence = append(e.Recurrence, "RDATE:20270107T143000Z")
			if err := p.convertShifts(eventFixture(e, assignments), []shiftOverride{}, time.UTC); err == nil || !strings.Contains(err.Error(), "overlaps another shift") {
				t.Fatalf("overlapping replacements: %v", err)
			}
		})
	}
}

func TestRoundedAllMembersReadBeyondHorizon(t *testing.T) {
	now := at("2027-01-04T09:05:00Z")
	end := now.AddDate(1, 0, 0)
	anchor := end.AddDate(0, 0, -1).Add(5 * time.Minute)
	e := newCutoverEvent(anchor, time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=2", "A", "B")
	e.Strategy.Type, e.Strategy.Turns = "every_member_assignment_strategy", 0
	var final []computedShift
	for _, start := range []time.Time{anchor, anchor.AddDate(0, 0, 1)} {
		for _, who := range []string{"A", "B"} {
			final = append(final, assignmentAt(start, start.Add(time.Hour), who))
		}
	}
	src := eventFixture(e, final)
	src.ID, src.Type, src.Zone, src.Teams = "S", "schedule_v3", "Etc/UTC", []reference{}
	pd := pdfake.New(t, "test-key")
	pd.Answer("/v3/schedules/S", map[string]any{"schedule": src})
	pd.Answer("/v3/schedules/S/overrides", map[string]any{"overrides": []shiftOverride{}})
	s := Step{PD: pd.Client()}
	item, err := s.readSchedule(t.Context(), shiftAPI, "S", src.Zone, now)
	if err != nil || item.Preview == nil || item.Preview.Problem != "" {
		t.Fatalf("preview=%+v err=%v", item.Preview, err)
	}
	w := item.Preview.Window
	cov, err := s.sourceTimelines(t.Context(), proposal{Source: "S", Model: "v3", Zone: src.Zone, Timeline: &timelineCheck{Timing: item.Preview.Timing}}, w, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	lane := cov.final["rotation/R1"]
	if !w.End.Equal(end) || lane.at(end.Add(-time.Second)) != "A, B" || lane.at(end) != "" {
		t.Fatal(w, lane)
	}
	for _, req := range pd.Requests() {
		if !at(req.Query.Get("until")).After(anchor.AddDate(0, 0, 1)) {
			t.Errorf("%s read omits the 09:10 opening that rounds to 09:00: %v", req.Path, req.Query)
		}
	}
	// An override at the original 09:10 start would cross the rounded edge.
	lastStart := anchor.AddDate(0, 0, 1)
	override := shiftOverride{reference: reference{"O"}, Rotation: "R1", Start: lastStart, End: lastStart.Add(time.Hour), From: shiftMember{"user_member", "A"}, To: shiftMember{"user_member", "C"}}
	pd.Answer("/v3/schedules/S/overrides", map[string]any{"overrides": []shiftOverride{override}})
	_, err = s.sourceTimelines(t.Context(), proposal{Source: "S", Model: "v3", Zone: src.Zone, Timeline: &timelineCheck{Timing: item.Preview.Timing}}, w, time.UTC)
	if err == nil || !strings.Contains(err.Error(), "crosses scoped override") {
		t.Fatalf("unreviewed move across an override: %v", err)
	}
	pd.Answer("/v3/schedules/S/overrides", map[string]any{"overrides": []shiftOverride{}})
	// The longer read supplies evidence. Missing peer coverage still blocks the preview.
	src.Final.Assignments = src.Final.Assignments[:3]
	pd.Answer("/v3/schedules/S", map[string]any{"schedule": src})
	item, err = s.readSchedule(t.Context(), shiftAPI, "S", src.Zone, now)
	if err != nil || item.Preview == nil || !strings.Contains(item.Preview.Problem, "differs") {
		t.Fatalf("missing peer: preview=%+v err=%v", item.Preview, err)
	}
}

func TestExpiredEventOmitsConversionNotes(t *testing.T) {
	anchor := at("2027-01-04T08:00:00Z")
	e := newCutoverEvent(anchor, 2*time.Hour, "Europe/Berlin", "FREQ=DAILY;COUNT=2", "A")
	p := preview{Window: period{anchor.AddDate(0, 1, 0), anchor.AddDate(1, 1, 0)}}
	rs, notes, err := p.shiftRotations(eventFixture(e, []computedShift{}), time.UTC)
	if err != nil || len(rs) != 0 || len(notes) != 0 || len(p.Timing) != 0 {
		t.Fatalf("expired event: rotations=%d, notes=%v, changes=%v, err=%v", len(rs), notes, p.Timing, err)
	}
}

func TestExpiredExceptionsDoNotBlockActiveSchedules(t *testing.T) {
	w := period{at("2027-02-01T00:00:00Z"), at("2028-02-01T00:00:00Z")}
	for _, tc := range []struct{ name, anchor, rule, date string }{
		{"overnight exclusion", "2027-01-04T22:00:00Z", "FREQ=DAILY;COUNT=3", "EXDATE:20270105T220000Z"},
		{"interval exclusion", "2027-01-04T09:00:00Z", "FREQ=DAILY;INTERVAL=2;COUNT=3", "EXDATE:20270106T090000Z"},
		{"expired added shift", "2027-01-04T22:00:00Z", "FREQ=DAILY;COUNT=3", "RDATE:20270112T220000Z"},
		{"addition ending at window start", "2027-01-04T22:00:00Z", "FREQ=DAILY;COUNT=3", "RDATE:20270131T160000Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCutoverEvent(at(tc.anchor), 8*time.Hour, "Etc/UTC", tc.rule, "A", "B")
			e.Recurrence = append(e.Recurrence, tc.date)
			p := preview{Window: w}
			rs, notes, err := p.shiftRotations(eventFixture(e, []computedShift{}), time.UTC)
			if err != nil || len(rs) != 0 || len(notes) != 0 || len(p.Timing) != 0 {
				t.Fatalf("expired event: rotations=%d, notes=%v, changes=%v, err=%v", len(rs), notes, p.Timing, err)
			}
		})
	}
}

func TestExclusionBeforeFirstOccurrenceIsANoop(t *testing.T) {
	anchor := at("2027-01-04T09:00:00Z")
	e := newCutoverEvent(anchor, 8*time.Hour, "Etc/UTC", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR;COUNT=2", "A", "B")
	e.Recurrence = append(e.Recurrence, "EXDATE:20270102T090000Z")
	next := anchor.AddDate(0, 0, 1)
	assignments := []computedShift{assignmentAt(anchor, anchor.Add(8*time.Hour), "A"), assignmentAt(next, next.Add(8*time.Hour), "B")}
	p := preview{Window: period{anchor.Add(-time.Hour), anchor.AddDate(0, 0, 7)}}
	if err := p.convertShifts(eventFixture(e, assignments), []shiftOverride{}, time.UTC); err != nil || len(p.Rotations) != 1 {
		t.Fatalf("no-op exclusion: rotations=%d, err=%v", len(p.Rotations), err)
	}
	e.Recurrence[1] = "RDATE:20270102T090000Z"
	if _, err := p.eventRotations("R1", e, time.UTC, new([]string)); err == nil || !strings.Contains(err.Error(), "before the first event start") {
		t.Fatalf("addition before the anchor: %v", err)
	}
}

func TestHistoricalEffectiveStartWithFutureException(t *testing.T) {
	anchor := at("2027-01-04T09:00:00Z")
	start := at("2027-02-01T09:00:00Z")
	for _, tc := range []struct {
		name, date string
		days       []int
	}{
		{"skip Thursday", "EXDATE:20270204T090000Z", []int{0, 1, 2, 4, 7}},
		{"add Saturday", "RDATE:20270206T090000Z", []int{0, 1, 2, 3, 4, 5, 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCutoverEvent(anchor, 8*time.Hour, "Etc/UTC", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR", "A", "B")
			e.Since = at("2027-01-05T10:17:43Z")
			e.Recurrence = append(e.Recurrence, tc.date)
			var assignments []computedShift
			for i, day := range tc.days {
				d := start.AddDate(0, 0, day)
				assignments = append(assignments, assignmentAt(d, d.Add(8*time.Hour), []string{"A", "B"}[i%2]))
			}
			p := preview{Window: period{start.Add(-time.Hour), start.AddDate(0, 0, 7).Add(9 * time.Hour)}}
			if err := p.convertShifts(eventFixture(e, assignments), []shiftOverride{}, time.UTC); err != nil || len(p.Timing) != 0 {
				t.Fatalf("historical effective start: timing=%v, err=%v", p.Timing, err)
			}
			for _, r := range p.Rotations {
				if r.SuppressUntil != nil {
					t.Fatalf("expired suppression on %s: %v", r.SourceKey, r.SuppressUntil)
				}
			}
			e.Since = start.Add(77*time.Minute + 43*time.Second)
			if _, err := p.eventRotations("R1", e, time.UTC, new([]string)); err == nil {
				t.Fatal("in-window effective start rounding with a dated exception was accepted")
			}
		})
	}
}

func TestUnsupportedDatedEventsRequireReview(t *testing.T) {
	const shape = "grid-aligned daily or weekly shift within one local day"
	const extra = "RDATE:20270109T130000Z"
	for _, tc := range []struct {
		name, rule, start, zone, date, reason string
	}{
		{"interval", "FREQ=DAILY;INTERVAL=2", "09:00", "UTC", extra, shape},
		{"hourly", "FREQ=HOURLY;INTERVAL=2", "09:00", "UTC", extra, shape},
		{"off grid", "FREQ=DAILY", "09:10", "UTC", extra, shape},
		{"overnight", "FREQ=DAILY", "23:00", "UTC", extra, shape},
		{"ends at midnight", "FREQ=DAILY", "22:00", "UTC", extra, shape},
		{"off-grid addition", "FREQ=DAILY", "09:00", "UTC", "RDATE:20270109T131000Z", "unrepresentable EXDATE/RDATE boundary"},
		{"overnight addition", "FREQ=DAILY", "09:00", "UTC", "RDATE:20270109T230000Z", "unrepresentable shift boundary"},
		{"bad zone", "FREQ=DAILY", "09:00", "Bad/Zone", "RDATE;TZID=Bad/Zone:20270109T130000", "invalid RDATE time zone"},
		{"missing hour", "FREQ=DAILY", "09:00", "Europe/Berlin", "EXDATE;TZID=Europe/Berlin:20270328T023000", "missing local hour"},
		{"invalid local date", "FREQ=DAILY", "09:00", "Europe/Berlin", "RDATE;TZID=Europe/Berlin:20270230T130000", "invalid RDATE date-time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := at("2027-01-04T" + tc.start + ":00Z")
			e := newCutoverEvent(start, 2*time.Hour, tc.zone, tc.rule, "A", "B")
			e.Recurrence = append(e.Recurrence, tc.date)
			p := preview{Window: period{start.Add(-time.Hour), start.AddDate(1, 0, 0)}}
			_, _, err := p.shiftRotations(eventFixture(e, nil), time.UTC)
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want %q, got %v", tc.reason, err)
			}
		})
	}
}

func TestDatedShiftCannotResumeInMissingLocalHour(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2027, 3, 27, 2, 30, 0, 0, zone)
	e := newCutoverEvent(anchor, 2*time.Hour, zone.String(), "FREQ=DAILY", "A", "B")
	e.Recurrence = append(e.Recurrence, "EXDATE;TZID=Europe/Berlin:20270327T023000")
	p := preview{Window: period{anchor.Add(-time.Hour), anchor.AddDate(0, 0, 7)}}
	if _, err := p.eventRotations("R1", e, zone, new([]string)); err == nil || !strings.Contains(err.Error(), "unrepresentable start") {
		t.Fatalf("resumed March 28 at a nonexistent 02:30: %v", err)
	}
}

func TestAddedShiftRespectsEffectiveDates(t *testing.T) {
	anchor := at("2027-01-04T09:00:00Z")
	e := newCutoverEvent(anchor, 8*time.Hour, "UTC", "FREQ=WEEKLY;BYDAY=MO", "A")
	e.Recurrence = append(e.Recurrence, "RDATE;TZID=UTC:20270106T090000,20270106T150000,20270107T090000")
	e.Since, e.Until = at("2027-01-06T10:00:00Z"), at("2027-01-06T15:00:00Z")
	p := preview{Window: period{anchor.Add(-time.Hour), anchor.AddDate(0, 0, 7)}}
	data := eventFixture(e, []computedShift{assignmentAt(e.Since, e.Until, "A")})
	if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err != nil {
		t.Fatal(err)
	}
	var extras []rotation
	for _, r := range p.Rotations {
		if strings.Contains(r.SourceKey, "/extra/") {
			extras = append(extras, r)
		}
	}
	if len(extras) != 1 || !extras[0].StartDate.Equal(e.Since) || extras[0].EndDate == nil || !extras[0].EndDate.Equal(e.Until) {
		t.Fatalf("expected one shift clipped to the effective dates, got %+v", extras)
	}
	// The shift is running at refresh, so its original effective boundary
	// must still be representable in the staged rotation.
	e.Since = e.Since.Add(time.Minute)
	p.Window.Start = e.Since.Add(time.Hour)
	if _, err := p.eventRotations("R1", e, time.UTC, new([]string)); err == nil || !strings.Contains(err.Error(), "RDATE effective boundary") {
		t.Fatalf("off-grid effective boundary: %v", err)
	}
}

func TestExcludedOnlyOccurrenceOmitsRotationAndNotes(t *testing.T) {
	anchor := at("2027-01-04T09:00:00Z")
	e := newCutoverEvent(anchor, 2*time.Hour, "Europe/Berlin", "FREQ=DAILY;COUNT=1", "A")
	e.Recurrence = append(e.Recurrence, "EXDATE;TZID=Europe/Berlin:20270104T100000")
	p := preview{Window: period{anchor.Add(-time.Hour), anchor.AddDate(0, 0, 7)}}
	rs, notes, err := p.shiftRotations(eventFixture(e, nil), time.UTC)
	if err != nil || len(rs) != 0 || len(notes) != 0 {
		t.Fatalf("excluded event: rotations=%d, notes=%v, err=%v", len(rs), notes, err)
	}
}

func TestAddedShiftSendsBothRotationDatesInUTC(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2027, 3, 26, 9, 0, 0, 0, zone)
	e := newCutoverEvent(anchor, 8*time.Hour, zone.String(), "FREQ=WEEKLY;BYDAY=FR;COUNT=1", "A")
	e.Recurrence = append(e.Recurrence, "RDATE;TZID=Europe/Berlin:20270329T090000")
	p := preview{Window: period{anchor.Add(-time.Hour), anchor.AddDate(1, 0, 0)}}
	rs, err := p.eventRotations("R1", e, zone, new([]string))
	if err != nil || len(rs) != 2 {
		t.Fatalf("rotations=%v err=%v", rs, err)
	}
	for _, r := range rs {
		b := r.body(run.Results{userKey("A"): {JSM: &review.Ref{Type: "user", ID: "account-A"}}})
		if b.Start.Location() != time.UTC || b.End == nil || b.End.Location() != time.UTC {
			t.Fatalf("rotation %s sends start %s, end %v", r.SourceKey, b.Start, b.End)
		}
	}
}
