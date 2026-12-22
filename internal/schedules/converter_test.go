package schedules

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func at(s string) time.Time {
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return v
}

// The rendered inputs below are independent of the rotation simulator. The
// night layer hands off at midnight even while its daytime slots are masked.
func overlapFixture(swapped bool) (pdSchedule, period) {
	start := at("2026-03-02T00:00:00Z")
	h := func(n int) time.Time { return start.Add(time.Duration(n) * time.Hour) }
	e := func(a, b int, id string) entry { return entry{h(a), h(b), reference{id}} }
	day := layer{reference: reference{"DAY"}, Start: h(-24), Anchor: h(-24), Turn: 86400,
		Users: []layerUser{{reference{"Lee"}}}, Restrictions: []restriction{{Type: "daily_restriction", Start: "09:00:00", Duration: 8 * 3600}},
		rendered: rendered{Entries: []entry{e(9, 17, "Lee"), e(33, 41, "Lee")}}}
	night := layer{reference: reference{"PRIMARY"}, Start: h(-48), Anchor: h(-48), Turn: 86400,
		Users: []layerUser{{reference{"Sam"}}, {reference{"Kim"}}}, Restrictions: []restriction{},
		rendered: rendered{Entries: []entry{e(24, 48, "Kim"), e(0, 24, "Sam")}}}
	s := pdSchedule{Zone: "Etc/UTC", Layers: []layer{day, night}, Overrides: rendered{Entries: []entry{e(16, 18, "Pat")}},
		Final: rendered{Entries: []entry{e(0, 9, "Sam"), e(9, 16, "Lee"), e(16, 18, "Pat"), e(18, 24, "Sam"), e(24, 33, "Kim"), e(33, 41, "Lee"), e(41, 48, "Kim")}}}
	if swapped {
		s.Layers = []layer{night, day}
		s.Final = rendered{Entries: []entry{e(0, 16, "Sam"), e(16, 18, "Pat"), e(18, 24, "Sam"), e(24, 48, "Kim")}}
	}
	return s, period{h(0), h(48)}
}

func TestOverlappingLayersMatchRenderedFinalInBothOrders(t *testing.T) {
	for _, swapped := range []bool{false, true} {
		s, w := overlapFixture(swapped)
		p := s.convert(w, s.Overrides.Entries)
		if p.Problem != "" {
			t.Fatal(p.Problem)
		}
		if !slices.Equal(p.Coverage, []period{w}) {
			t.Fatalf("final coverage across handoffs: %+v", p.Coverage)
		}
		want := 2
		if swapped {
			want = 1
		}
		if len(p.Rotations) != want {
			t.Fatalf("swapped=%v: rotations %+v", swapped, p.Rotations)
		}
		r := p.Rotations[want-1]
		if !slices.Equal(r.Participants, []string{"Sam", "Kim"}) || !r.StartDate.Equal(s.Layers[want-1].Anchor) {
			t.Fatalf("lost participant order or phase: %+v", r)
		}
		if !swapped && (!r.Restrictions.Daily || !slices.Equal(r.Restrictions.Windows, []window{{34, 18}})) {
			t.Fatalf("expected overnight complement: %+v", r.Restrictions)
		}
	}

	s, w := overlapFixture(false)
	// Mimic a naive one-rotation-per-layer conversion: the extra person is
	// visible at the first overlap even though the expected person is present.
	p := s.convert(w, s.Overrides.Entries)
	p.Rotations[1].Restrictions = restrictions{}
	final, _ := s.Final.timeline(w)
	lanes := make([]timeline, 0, len(s.Layers))
	for _, l := range s.Layers {
		lane, _ := l.timeline(w)
		lanes = append(lanes, lane)
	}
	diff := p.verify(time.UTC, combine(w, lanes, false), final)
	if !strings.Contains(diff, "Converted final differs from 2026-03-02T09:00:00Z to 2026-03-02T16:00:00Z: expected Lee, got Lee, Sam.") {
		t.Fatal(diff)
	}
}

func TestPrecedenceGuardDetectsOneSecondInGap(t *testing.T) {
	s, w := overlapFixture(false)
	s.Layers = s.Layers[:1]
	s.Overrides = rendered{Entries: []entry{{w.Start.Add(time.Second), w.Start.Add(2 * time.Second), reference{"Pat"}}}}
	s.Final = rendered{Entries: append(slices.Clone(s.Layers[0].Entries), s.Overrides.Entries...)}
	if p := s.convert(w, s.Overrides.Entries); p.Problem != "" {
		t.Fatal(p.Problem)
	}
	s.Final = s.Layers[0].rendered
	p := s.convert(w, s.Overrides.Entries)
	if p.Problem != "PagerDuty layer replay differs from 2026-03-02T00:00:01Z to 2026-03-02T00:00:02Z: expected nobody, got Pat." || len(p.Rotations) != 0 {
		t.Fatalf("%+v", p)
	}
}

func TestBoundedHigherLayerDoesNotRestartLowerRotation(t *testing.T) {
	s, w := overlapFixture(false)
	start, end := w.Start.Add(12*time.Hour), w.Start.Add(36*time.Hour)
	s.Layers[0].Start, s.Layers[0].End = start, end
	s.Layers[0].Entries[0].Start = start
	s.Layers[0].Entries[1].End = end
	s.Final.Entries[0].End = start
	s.Final.Entries[1].Start = start
	s.Final.Entries[5].End = end
	s.Final.Entries[6].Start = end
	p := s.convert(w, s.Overrides.Entries)
	if p.Problem != "" || len(p.Rotations) != 4 {
		t.Fatalf("%+v", p)
	}
	last := p.Rotations[3]
	if last.SuppressUntil == nil || !last.SuppressUntil.Equal(end) || !last.StartDate.Equal(s.Layers[1].Anchor) {
		t.Fatalf("future clone would page early or restart: %+v", last)
	}
	if !strings.Contains(strings.Join(p.details(s.Zone), "\n"), "Needs a no-one override on this rotation from preview start until "+stamp(end)) {
		t.Fatal(p.details(s.Zone))
	}
}

func TestTuesdayOnlyLayerCannotShortenMondayCoverage(t *testing.T) {
	monday := at("2026-03-02T00:00:00Z")
	tuesday := monday.AddDate(0, 0, 1)
	w := period{monday, monday.AddDate(1, 0, 0)}
	lower := layer{reference: reference{"MON"}, Start: monday, Anchor: monday, Turn: 86400,
		Users:        []layerUser{{reference{"Lee"}}},
		Restrictions: []restriction{{Type: "weekly_restriction", Day: 1, Start: "09:00:00", Duration: 8 * 3600}}}
	for day := monday; day.Before(w.End); day = day.AddDate(0, 0, 7) {
		lower.Entries = append(lower.Entries, entry{day.Add(9 * time.Hour), day.Add(17 * time.Hour), reference{"Lee"}})
	}
	upper := layer{reference: reference{"TUE"}, Start: tuesday, End: tuesday.AddDate(0, 0, 1), Anchor: tuesday, Turn: 86400,
		Users:    []layerUser{{reference{"Kim"}}},
		rendered: rendered{Entries: []entry{{tuesday.Add(9*time.Hour + 30*time.Minute), tuesday.Add(17 * time.Hour), reference{"Kim"}}}}}
	// Both rules describe the same single Tuesday shift. A Monday 09:00–09:30
	// remainder in that segment would exist only on the repeating weekly mask.
	final := rendered{Entries: append(slices.Clone(lower.Entries), upper.Entries...)}
	for _, rule := range []restriction{
		{Type: "daily_restriction", Start: "09:30:00", Duration: 27000},
		{Type: "weekly_restriction", Day: 2, Start: "09:30:00", Duration: 27000},
	} {
		t.Run(rule.Type, func(t *testing.T) {
			s := pdSchedule{Zone: "Etc/UTC", Layers: []layer{upper, lower}, Final: final, Overrides: rendered{Entries: []entry{}}}
			s.Layers[0].Restrictions = []restriction{rule}
			if p := s.convert(w, s.Overrides.Entries); p.Problem != "" {
				t.Fatal(p.Problem)
			}
		})
	}
}

func TestBoundedWindowsKeepRealRestrictionsAcrossTheWeekBoundary(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// Only the first half-hour of Monday is in range. Clipping the overnight
	// rule to that segment would turn it into a rejected 00:00–00:30 rule.
	start := at("2026-03-02T05:00:00Z")
	w := period{start, start.AddDate(0, 0, 7)}
	l := layer{reference: reference{"NIGHT"}, Start: start, End: start.Add(slot), Anchor: start, Turn: 86400,
		Users: []layerUser{{reference{"Lee"}}},
		Restrictions: []restriction{
			{Type: "weekly_restriction", Day: 7, Start: "22:00:00", Duration: 4 * 3600},
			{Type: "weekly_restriction", Day: 1, Start: "09:00:00", Duration: 1800},
		}}
	rs, _, err := planRotations([]layer{l}, w, loc)
	if err != nil || len(rs) != 1 || !slices.Equal(rs[0].Restrictions.Windows, []window{{slotsPerWeek - 4, 4}}) {
		t.Fatalf("overnight restriction: %+v, %v", rs, err)
	}
	l.End = start.Add(9 * time.Hour)
	if _, _, err := planRotations([]layer{l}, w, loc); err != nil {
		t.Fatalf("exclusive end: %v", err)
	}
	l.End = l.End.Add(slot)
	if _, _, err := planRotations([]layer{l}, w, loc); err == nil || !strings.Contains(err.Error(), "same-hour") {
		t.Fatalf("expected rejection of the real Monday window, got %v", err)
	}
}

func TestRoundingAndMissingEvidenceAreVisible(t *testing.T) {
	s, w := overlapFixture(false)
	s.Layers[0].Restrictions[0].Start = "09:10:00"
	s.Layers[0].Restrictions[0].Duration -= 600
	for i := range s.Layers[0].Entries {
		s.Layers[0].Entries[i].Start = s.Layers[0].Entries[i].Start.Add(10 * time.Minute)
	}
	for _, idx := range []int{1, 5} {
		s.Final.Entries[idx].Start = s.Final.Entries[idx].Start.Add(10 * time.Minute)
		s.Final.Entries[idx-1].End = s.Final.Entries[idx].Start
	}
	p := s.convert(w, s.Overrides.Entries)
	if p.Problem != "" || len(p.Notes) != 1 || !strings.Contains(p.Notes[0], "09:10:00–17:00:00 to 09:00:00–17:00:00") {
		t.Fatalf("%+v", p)
	}
	s.Overrides = rendered{}
	if p := s.convert(w, s.Overrides.Entries); !strings.Contains(p.Problem, "override layer") {
		t.Fatal(p)
	}
	s.Overrides = rendered{Entries: []entry{}}
	s.Layers[0].Entries = nil
	if p := s.convert(w, s.Overrides.Entries); !strings.Contains(p.Problem, "layer DAY") {
		t.Fatal(p)
	}
}

func TestOverrideCannotHideAnIncorrectBase(t *testing.T) {
	s, w := overlapFixture(false)
	full := entry{w.Start, w.End, reference{"Pat"}}
	s.Final, s.Overrides = rendered{Entries: []entry{full}}, rendered{Entries: []entry{full}}
	s.Layers[0].Users[0].User.ID = "Kim"
	p := s.convert(w, s.Overrides.Entries)
	if !strings.HasPrefix(p.Problem, "Converted base differs") || strings.Contains(p.Problem, "Converted final differs") {
		t.Fatal(p.Problem)
	}
}

func TestQuarterHourZoneRoundsTheUTCAnchor(t *testing.T) {
	a := at("2026-03-02T09:00:00+05:45")
	w := period{a, a.Add(2 * time.Hour)}
	l := layer{reference: reference{"DAY"}, Start: a, Anchor: a, Turn: 3600, Users: []layerUser{{reference{"Lee"}}, {reference{"Kim"}}}, Restrictions: []restriction{},
		rendered: rendered{Entries: []entry{{a, a.Add(time.Hour), reference{"Lee"}}, {a.Add(time.Hour), w.End, reference{"Kim"}}}}}
	s := pdSchedule{Zone: "Asia/Kathmandu", Layers: []layer{l}, Final: l.rendered, Overrides: rendered{Entries: []entry{}}}
	p := s.convert(w, s.Overrides.Entries)
	if len(p.Notes) != 2 || !strings.Contains(p.Problem, "05:00:00Z to 2026-03-02T05:15:00Z: expected nobody, got Lee") {
		t.Fatalf("%+v", p)
	}
}

func TestHistoricalAnchorExplainsRoundedDailyHandoff(t *testing.T) {
	start := at("2026-03-02T09:00:00+05:45")
	anchor := start.AddDate(0, 0, -2)
	handoff := start.AddDate(0, 0, 1)
	w := period{start, start.AddDate(0, 0, 2)}
	l := layer{reference: reference{"DAY"}, Start: anchor, Anchor: anchor, Turn: 86400,
		Users: []layerUser{{reference{"Lee"}}, {reference{"Kim"}}}, Restrictions: []restriction{},
		rendered: rendered{Entries: []entry{{start, handoff, reference{"Lee"}}, {handoff, w.End, reference{"Kim"}}}}}
	s := pdSchedule{Zone: "Asia/Kathmandu", Layers: []layer{l}, Final: l.rendered, Overrides: rendered{Entries: []entry{}}}
	p := s.convert(w, s.Overrides.Entries)
	if !strings.Contains(p.Problem, "expected nobody, got Lee") {
		t.Fatalf("missing overflow evidence must still block: %s", p.Problem)
	}
	// The next responder starts outside the PD window but its rounded handoff falls inside.
	s.Layers[0].Entries = append(s.Layers[0].Entries, entry{w.End, w.End.AddDate(0, 0, 1), reference{"Lee"}})
	p = s.convert(w, s.Overrides.Entries)
	if p.Problem != "" {
		t.Fatal(p.Problem)
	}
	want := "Layer DAY: Rounded anchor from 2026-02-28T03:15:00Z to 2026-02-28T03:00:00Z."
	if !slices.Equal(p.Notes, []string{want}) {
		t.Fatalf("notes %q, want only %q", p.Notes, want)
	}
}

func TestDailyHandoffAtLocalTimeAcrossDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"2026-03-07T14:00:00Z", "2026-03-08T13:00:00Z"},
		{"2026-10-31T13:00:00Z", "2026-11-01T14:00:00Z"},
	} {
		a, b := at(pair[0]), at(pair[1])
		r := rotation{Type: "daily", Length: 1, StartDate: a, Participants: []string{"Sam", "Kim"}}
		end := b.Add(time.Hour)
		want := timeline{{period{a, b}, "Sam"}, {period{b, end}, "Kim"}}
		w := period{a, end}
		if diff := difference("daily", w, want, r.render(loc, w)); diff != "" {
			t.Fatal(diff)
		}
		r.Type = "hourly"
		r.Length = 24
		if diff := difference("hourly", w, want, r.render(loc, w)); diff != "" {
			t.Fatal(diff)
		}
	}
}

func TestWeeklyWindowsWrapAndSplitWithoutChangingPhase(t *testing.T) {
	s, w := overlapFixture(false)
	l := s.Layers[1]
	l.Users = append(l.Users, layerUser{reference{"Lee"}})
	l.Restrictions = []restriction{{Type: "weekly_restriction", Day: 7, Start: "22:00:00", Duration: 4 * 3600}}
	for day := 1; day <= 7; day++ {
		for _, clock := range []string{"04:00:00", "10:00:00", "16:00:00"} {
			l.Restrictions = append(l.Restrictions, restriction{Type: "weekly_restriction", Day: day, Start: clock, Duration: 3600})
		}
	}
	rs, _, err := planRotations([]layer{l}, w, time.UTC)
	if err != nil || len(rs) != 2 {
		t.Fatalf("%v: %+v", err, rs)
	}
	var windows int
	for _, r := range rs {
		if len(r.Restrictions.Windows) > 15 || !r.StartDate.Equal(l.Anchor) {
			t.Fatalf("%+v", r)
		}
		windows += len(r.Restrictions.Windows)
	}
	if windows != 22 {
		t.Fatalf("got %d windows", windows)
	}
	for day := range 21 {
		for halfHour := range slotsPerDay {
			instant := w.Start.AddDate(0, 0, day).Add(time.Duration(halfHour) * slot)
			check := period{instant, instant.Add(slot)}
			var responders []string
			for _, r := range rs {
				if got := r.render(time.UTC, check).at(instant); got != "" {
					responders = append(responders, got)
				}
			}
			active := halfHour/2 == 4 || halfHour/2 == 10 || halfHour/2 == 16 || day%7 == 6 && halfHour >= 44 || day%7 == 0 && halfHour < 4
			var want []string
			if active {
				want = []string{l.Users[(day+2)%3].User.ID}
			}
			if !slices.Equal(responders, want) {
				t.Fatalf("clone hand-off at %v: got %v, want %v", instant, responders, want)
			}
		}
	}
	for _, test := range []struct {
		at     string
		active bool
	}{{"2026-03-02T01:30:00Z", true}, {"2026-03-02T02:00:00Z", false}, {"2026-03-08T22:00:00Z", true}} {
		n := 0
		for _, r := range rs {
			if r.Restrictions.active(at(test.at)) {
				n++
			}
		}
		if n > 1 || (n == 1) != test.active {
			t.Fatalf("%s: %d active", test.at, n)
		}
	}
	l.Restrictions = []restriction{{Type: "daily_restriction", Start: "09:00:00", Duration: 1800}}
	if _, _, err := planRotations([]layer{l}, w, time.UTC); err == nil || !strings.Contains(err.Error(), "same-hour") {
		t.Fatalf("rejected window: %v", err)
	}
}
