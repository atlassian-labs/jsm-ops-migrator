package schedules

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func dailyTimingLayer(id, user, clock string, duration int, start, end time.Time) layer {
	return layer{reference: reference{id}, Start: start, End: end, Anchor: start, Turn: 86400, Users: []layerUser{{reference{user}}}, Restrictions: []restriction{{Type: "daily_restriction", Start: clock, Duration: duration}}}
}

func TestWideningStaysWithinPrecedenceSegment(t *testing.T) {
	start := at("2027-01-04T00:00:00Z")
	w := period{start, start.AddDate(0, 0, 21)}
	from, to := start.AddDate(0, 0, 7), start.AddDate(0, 0, 14)
	high := dailyTimingLayer("H", "A", "08:00:00", 3600, from, to)
	low := dailyTimingLayer("L", "B", "08:00:00", 5400, start, time.Time{})
	var final []entry
	for day := start; day.Before(w.End); day = day.AddDate(0, 0, 1) {
		eight, nine, half := day.Add(8*time.Hour), day.Add(9*time.Hour), day.Add(9*time.Hour+slot)
		l := entry{eight, half, reference{"B"}}
		low.Entries = append(low.Entries, l)
		if !day.Before(from) && day.Before(to) {
			h := entry{eight, nine, reference{"A"}}
			high.Entries = append(high.Entries, h)
			final = append(final, h, entry{nine, half, reference{"B"}})
		} else {
			final = append(final, l)
		}
	}
	src := pdSchedule{Zone: "Etc/UTC", Layers: []layer{high, low}, Overrides: rendered{Entries: []entry{}}, Final: rendered{Entries: final}}
	p := src.convert(w, nil)
	if p.Problem != "" || !p.Timing.needsWidening() {
		t.Fatalf("preview: %+v", p)
	}
	var lanes []timeline
	for _, r := range p.Rotations {
		lanes = append(lanes, r.render(time.UTC, w))
	}
	real := combine(w, lanes, true)
	for day := start; day.Before(w.End); day = day.AddDate(0, 0, 1) {
		want := ""
		if !day.Before(from) && day.Before(to) {
			want = "B"
		}
		mark := day.Add(9*time.Hour + 45*time.Minute)
		if got := real.at(mark); got != want {
			t.Fatalf("%s: got %q, want %q", stamp(mark), got, want)
		}
	}
}

func TestSharedOffGridEventHandoff(t *testing.T) {
	start := at("2027-01-04T09:00:00Z")
	for _, boundary := range []string{"2027-01-06T12:10:00Z", "2027-01-06T12:20:00Z"} {
		t.Run(boundary, func(t *testing.T) {
			cut := at(boundary)
			w := period{cut.Truncate(24 * time.Hour), cut.Truncate(24*time.Hour).AddDate(0, 0, 1)}
			a := newCutoverEvent(start, 8*time.Hour, "Etc/UTC", "FREQ=DAILY", "A")
			a.Until = cut
			b := newCutoverEvent(start, 8*time.Hour, "Etc/UTC", "FREQ=DAILY", "B")
			b.ID, b.Since = "E2", cut
			src := pdSchedule{Rotations: []shiftRotation{{reference{"R1"}, []shiftEvent{a, b}}}, Custom: []customShift{}}
			for _, row := range []entry{{w.Start.Add(9 * time.Hour), cut, reference{"A"}}, {cut, w.Start.Add(17 * time.Hour), reference{"B"}}} {
				x := computedShift{Start: row.Start, End: row.End, Member: shiftMember{"user_member", row.User.ID}}
				x.Source.Rotation = "R1"
				src.Final.Assignments = append(src.Final.Assignments, x)
			}
			p := preview{Window: w}
			if err := p.convertShifts(src, []shiftOverride{}, time.UTC); err != nil {
				t.Fatal(err)
			}
			var lanes []timeline
			for _, r := range p.Rotations {
				lanes = append(lanes, r.render(time.UTC, w))
			}
			got := combine(w, lanes, true)
			expected := roundDate(cut)
			if got.at(expected.Add(-time.Nanosecond)) != "A" || got.at(expected) != "B" {
				t.Fatalf("coverage must hand off from A to B at %s: %v", stamp(expected), got)
			}
		})
	}
}

func TestOffGridFiniteEventInQuarterHourZone(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kathmandu")
	if err != nil {
		t.Fatal(err)
	}
	for _, minute := range []int{10, 20, 40} {
		start := time.Date(2027, 1, 4, 9, minute, 0, 0, loc)
		e := newCutoverEvent(start, 8*time.Hour, loc.String(), "FREQ=DAILY;COUNT=2", "A", "B")
		p := preview{Window: period{start.Add(-time.Hour), start.AddDate(0, 0, 2)}}
		source := pdSchedule{Rotations: []shiftRotation{{reference{"R1"}, []shiftEvent{e}}}, Custom: []customShift{}}
		for i, id := range []string{"A", "B"} {
			a := start.AddDate(0, 0, i)
			row := computedShift{Start: a, End: a.Add(8 * time.Hour), Member: shiftMember{"user_member", id}}
			row.Source.Rotation = "R1"
			source.Final.Assignments = append(source.Final.Assignments, row)
		}
		err := p.convertShifts(source, []shiftOverride{}, loc)
		if minute == 20 {
			if err != nil {
				t.Fatalf("09:20 local: %v", err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "set up this rotation manually") {
			t.Fatalf("09:%02d local would split the next responder's shift: %v", minute, err)
		}
	}
}

func TestLiveV2ReadsPredecessorInsideWidenedWindow(t *testing.T) {
	day := at("2027-01-04T00:00:00Z")
	w := period{at("2027-01-04T09:55:00Z"), day.AddDate(0, 0, 2)}
	l := dailyTimingLayer("L", "A", "09:00:00", 16*60, day, time.Time{})
	open := day.Add(9 * time.Hour)
	closeAt := open.Add(16 * time.Minute)
	l.Entries = []entry{{open, closeAt, reference{"A"}}}
	src := pdSchedule{ID: "S", Type: "schedule", Zone: "Etc/UTC", Teams: []reference{}, Layers: []layer{l}, Overrides: rendered{Entries: []entry{}}, Final: l.rendered}
	_, changes, _, err := planLayerTimes(src.Layers, period{day, w.End}, time.UTC)
	if err != nil || !changes.needsWidening() {
		t.Fatal(changes, err)
	}
	pd := pdfake.New(t, "test-key")
	pd.Answer("/schedules/S", map[string]any{"schedule": src})
	pd.Answer("/schedules/S/overrides", map[string]any{"overrides": []entry{}})
	got, err := (Step{PD: pd.Client()}).sourceTimelines(t.Context(), proposal{Source: "S", Model: "v2", Zone: src.Zone, Timeline: &timelineCheck{Timing: changes}}, w, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if since := at(pd.Requests()[0].Query.Get("since")); !since.Before(closeAt) {
		t.Fatalf("read from %s would miss the original assignment ending %s", since, closeAt)
	}
	for _, lanes := range []map[string]timeline{got.base, got.final} {
		lane := lanes[""]
		if len(lane) != 1 || !lane[0].Start.Equal(w.Start) || !lane[0].End.Equal(open.Add(time.Hour)) || lane[0].who != "A" {
			t.Fatal(lane)
		}
	}
}

func TestLiveV2ReadsSuccessorOutsideRoundedHorizon(t *testing.T) {
	anchor := at("2027-01-04T00:10:00Z")
	w := period{at("2027-01-04T06:05:00Z"), at("2027-01-04T12:05:00Z")}
	l := layer{reference: reference{"L"}, Start: anchor, Anchor: anchor, Turn: 3600, Users: []layerUser{{reference{"A"}}, {reference{"B"}}}, Restrictions: []restriction{}}
	for h := 5; h <= 12; h++ {
		begin := anchor.Add(time.Duration(h) * time.Hour)
		l.Entries = append(l.Entries, entry{begin, begin.Add(time.Hour), l.Users[h%2].User})
	}
	src := pdSchedule{ID: "S", Type: "schedule", Zone: "Etc/UTC", Teams: []reference{}, Layers: []layer{l}, Overrides: rendered{Entries: []entry{}}, Final: l.rendered}
	p := src.convert(w, nil)
	if p.Problem != "" {
		t.Fatal(p.Problem)
	}
	pd := pdfake.New(t, "test-key")
	pd.Answer("/schedules/S", map[string]any{"schedule": src})
	pd.Answer("/schedules/S/overrides", map[string]any{"overrides": []entry{}})
	want, err := (Step{PD: pd.Client()}).sourceTimelines(t.Context(), proposal{Source: "S", Model: "v2", Zone: src.Zone, Timeline: &timelineCheck{Timing: p.Timing}}, w, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	req := pd.Requests()
	if len(req) != 2 || req[0].Query.Get("until") != "2027-01-04T12:21:00Z" || req[1].Query.Get("until") != stamp(w.End) {
		t.Fatal(req)
	}
	for _, lanes := range []map[string]timeline{want.base, want.final} {
		lane := lanes[""]
		if lane.at(at("2027-01-04T11:59:59Z")) != "B" || lane.at(at("2027-01-04T12:04:59Z")) != "A" || lane.at(w.End) != "" {
			t.Fatal(lane)
		}
	}
}

func TestUnrepresentableWideningDoesNotOfferAChoice(t *testing.T) {
	start := at("2027-01-04T00:00:00Z")
	high := dailyTimingLayer("H", "A", "09:30:00", 1800, start, time.Time{})
	low := dailyTimingLayer("L", "B", "09:00:00", 1800, start, time.Time{})
	_, changes, notes, err := planLayerTimes([]layer{high, low}, period{start, start.AddDate(1, 0, 0)}, time.UTC)
	if err == nil || !strings.Contains(err.Error(), "precedence") || changes.needsWidening() || len(notes) != 0 {
		t.Fatal(changes, notes, err)
	}
}

func TestApprovedWideningInLastFourDays(t *testing.T) {
	start := at("2027-01-04T00:00:00Z")
	end := start.AddDate(0, 0, 20)
	l := dailyTimingLayer("L", "A", "09:00:00", 1800, start.AddDate(0, 0, -30), end)
	plan := func(at time.Time) (rotation, timingChanges) {
		t.Helper()
		rs, c, _, err := planLayerTimes([]layer{l}, period{at, at.AddDate(1, 0, 0)}, time.UTC)
		if err != nil || len(rs) != 1 || !c.needsWidening() {
			t.Fatalf("rotations=%v changes=%v err=%v", rs, c, err)
		}
		return rs[0], c
	}
	initial, approved := plan(start)
	remaining, live := plan(end.AddDate(0, 0, -4))
	if !live.approvedBy(approved) {
		t.Errorf("remaining weekdays rejected by the approved plan: %+v", live)
	}
	if initial.Restrictions.Daily != remaining.Restrictions.Daily || !slices.Equal(initial.Restrictions.Windows, remaining.Restrictions.Windows) {
		t.Error("shortening the verification window changed the staged rotation")
	}
}
