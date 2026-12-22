package schedules

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func assignmentAt(start, end time.Time, user string) computedShift {
	a := computedShift{Start: start, End: end, Member: shiftMember{"user_member", user}}
	a.Source.Rotation = "R1"
	return a
}

func eventFixture(event shiftEvent, assignments []computedShift) pdSchedule {
	return pdSchedule{Rotations: []shiftRotation{{reference{"R1"}, []shiftEvent{event}}}, Custom: []customShift{}, Final: rendered{Assignments: assignments}}
}

func TestInvalidAllMembersEventsRequireReview(t *testing.T) {
	anchor := at("2027-01-04T09:00:00Z")
	a := shiftMember{"user_member", "A"}
	many := make([]shiftMember, maxScheduleRotations/2+1)
	for i := range many {
		many[i] = shiftMember{"user_member", "M" + strconv.Itoa(i)}
	}
	for _, tc := range []struct {
		name    string
		turns   int
		members []shiftMember
		reason  string
	}{
		{"missing members", 0, nil, "invalid all-members"},
		{"turns", 1, []shiftMember{a}, "invalid all-members"},
		{"invalid member", 0, []shiftMember{a, {Type: "user_member"}}, "invalid shift member"},
		{"duplicate", 0, []shiftMember{a, a}, "duplicate all-members"},
		{"rotation limit after splitting", 0, many, "exceeds the JSM rotation limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCutoverEvent(anchor, 2*time.Hour, "UTC", "FREQ=DAILY")
			e.Strategy = shiftStrategy{Type: "every_member_assignment_strategy", Turns: tc.turns, Members: tc.members}
			e.Recurrence = append(e.Recurrence, "EXDATE:20270105T090000Z")
			p := preview{Window: period{anchor.Add(-time.Hour), anchor.AddDate(0, 0, 7)}}
			_, _, err := p.shiftRotations(eventFixture(e, nil), time.UTC)
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want %q, got %v", tc.reason, err)
			}
		})
	}
}

func TestAllMembersOverrideFillsOnlyEmptySlot(t *testing.T) {
	start := at("2027-01-04T09:00:00Z")
	empty := shiftMember{Type: "empty_member"}
	fill := shiftOverride{reference: reference{"O"}, Rotation: "R1", Start: start.Add(time.Hour), End: start.Add(2 * time.Hour), From: empty, To: shiftMember{"user_member", "B"}}
	for _, peer := range []bool{false, true} {
		e := newCutoverEvent(start, 8*time.Hour, "UTC", "FREQ=DAILY;COUNT=1")
		e.Strategy = shiftStrategy{Type: "every_member_assignment_strategy", Members: []shiftMember{empty}}
		final := []computedShift{assignmentAt(fill.Start, fill.End, "B")}
		if peer {
			e.Strategy.Members = append(e.Strategy.Members, shiftMember{"user_member", "A"})
			final = append(final, assignmentAt(start, e.End.Date, "A"))
		}
		p := preview{Window: period{start.Add(-time.Hour), start.AddDate(0, 0, 1)}}
		if err := p.convertShifts(eventFixture(e, final), []shiftOverride{fill}, time.UTC); err != nil {
			t.Fatalf("peer=%v: %v", peer, err)
		}
		covered := period{fill.Start, fill.End}
		if peer {
			covered = period{start, e.End.Date}
		}
		if len(p.Coverage) != 1 || p.Coverage[0] != covered {
			t.Fatalf("peer=%v: final coverage %+v", peer, p.Coverage)
		}
		if len(p.Scoped) != 1 || p.Scoped[0].Rotation != "rotation/R1/event/E1/empty" || p.Scoped[0].User != "B" {
			t.Fatalf("peer=%v: %+v", peer, p.Scoped)
		}
	}
}

func TestAllMembersEmptyShiftCutover(t *testing.T) {
	start := at("2027-01-04T09:00:00Z")
	empty := shiftMember{Type: "empty_member"}
	e := newCutoverEvent(start, 8*time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1")
	e.Strategy = shiftStrategy{Type: "every_member_assignment_strategy", Members: []shiftMember{empty}}
	fill := shiftOverride{reference: reference{"O"}, Rotation: "R1", Start: start, End: e.End.Date, From: empty, To: shiftMember{"user_member", "X"}}
	rows := []entry{{start, e.End.Date, reference{"X"}}}
	data := stagedEvent{final: map[string][]entry{"rotation/R1/event/E1/empty": rows}, overrides: []shiftOverride{fill}}
	now := start.Add(-time.Hour)
	t.Run("upcoming", func(t *testing.T) {
		checkEventCutover(t, cutoverTimes{planned: now, start: now}, e, e, []reference{}, rows, data, "")
	})
	t.Run("expired during verification", func(t *testing.T) {
		checkEventCutover(t, cutoverTimes{planned: now, start: now, lastPage: e.End.Date}, e, e, []reference{}, rows, data, "No active or upcoming shifts")
	})
}

func TestAllMembersEmptyOverrideSkipsNonEventDays(t *testing.T) {
	mon := at("2027-01-04T09:00:00Z")
	wed := mon.AddDate(0, 0, 2)
	empty := shiftMember{Type: "empty_member"}
	e := newCutoverEvent(mon, 8*time.Hour, "Etc/UTC", "FREQ=DAILY;INTERVAL=2;COUNT=2")
	e.Strategy = shiftStrategy{Type: "every_member_assignment_strategy", Members: []shiftMember{{"user_member", "A"}, empty}}
	fill := shiftOverride{reference: reference{"O"}, Rotation: "R1", Start: mon, End: wed.Add(8 * time.Hour), From: empty, To: shiftMember{"user_member", "X"}}
	var final []computedShift
	for _, day := range []time.Time{mon, wed} {
		final = append(final, assignmentAt(day, day.Add(8*time.Hour), "A"), assignmentAt(day, day.Add(8*time.Hour), "X"))
	}
	p := preview{Window: period{mon.Add(-time.Hour), wed.AddDate(0, 0, 1)}}
	if err := p.convertShifts(eventFixture(e, final), []shiftOverride{fill}, time.UTC); err != nil {
		t.Fatal(err)
	}
	if len(p.Scoped) != 2 {
		t.Fatal(p.Scoped)
	}
	for i, day := range []time.Time{mon, wed} {
		got := p.Scoped[i]
		if got.Rotation != "rotation/R1/event/E1/empty" || got.User != "X" || !got.Start.Equal(day) || !got.End.Equal(day.Add(8*time.Hour)) {
			t.Fatal(got)
		}
	}
}

func TestAllMembersKeepWindowAndScopedOverride(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	end := a.Add(8 * time.Hour)
	p := preview{Window: period{a.Add(-time.Hour), end.Add(time.Hour)}}
	e := newCutoverEvent(a, 8*time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "A", "B")
	e.Strategy.Type, e.Strategy.Turns = "every_member_assignment_strategy", 0
	lo, hi := a.Add(3*time.Hour), a.Add(4*time.Hour)
	o := shiftOverride{reference: reference{"O"}, Rotation: "R1", Start: lo, End: hi, From: shiftMember{"user_member", "A"}, To: shiftMember{"user_member", "C"}}
	data := eventFixture(e, []computedShift{assignmentAt(a, end, "B"), assignmentAt(a, lo, "A"), assignmentAt(lo, hi, "C"), assignmentAt(hi, end, "A")})
	if err := p.convertShifts(data, []shiftOverride{o}, time.UTC); err != nil {
		t.Fatal(err)
	}
	if len(p.Rotations) != 2 || len(p.Scoped) != 1 {
		t.Fatal(p)
	}
	for _, r := range p.Rotations {
		if len(r.Participants) != 1 || (p.Scoped[0].Rotation == r.SourceKey) != (r.Participants[0] == "A") {
			t.Fatal(r, p.Scoped)
		}
	}
	data.Final.Assignments = data.Final.Assignments[1:]
	if err := p.convertShifts(data, []shiftOverride{o}, time.UTC); err == nil {
		t.Fatal("missing peer accepted")
	}
}

func TestAllMembersShareWeeklyRestrictions(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	e := newCutoverEvent(a, 8*time.Hour, "Etc/UTC", "FREQ=WEEKLY;BYDAY=MO,WE;COUNT=4", "B", "A")
	e.Strategy.Type, e.Strategy.Turns = "every_member_assignment_strategy", 0
	e.Recurrence = append(e.Recurrence, "EXDATE:20270106T090000Z", "RDATE:20270109T090000Z")
	p := preview{Window: period{a.Add(-time.Hour), a.AddDate(0, 0, 14)}}
	var final []computedShift
	for _, day := range []int{0, 5, 7, 9} {
		start := a.AddDate(0, 0, day)
		for _, who := range []string{"A", "B"} {
			final = append(final, assignmentAt(start, start.Add(8*time.Hour), who))
		}
	}
	data := eventFixture(e, final)
	if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err != nil {
		t.Fatal(err)
	}
	if len(p.Rotations) != 6 {
		t.Fatalf("want two restricted segments and one extra per member, got %d rotations", len(p.Rotations))
	}
	for _, r := range p.Rotations {
		if !strings.HasSuffix(r.SourceKey, "/member/"+r.Participants[0]) || !strings.Contains(r.SourceKey, "/extra/") && len(r.Restrictions.Windows) == 0 {
			t.Fatal(r)
		}
	}
}

func TestAllMembersDoNotAuthorizeOtherOverlaps(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	end := a.Add(time.Hour)
	e := newCutoverEvent(a, time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "A", "B")
	e.Strategy.Type, e.Strategy.Turns = "every_member_assignment_strategy", 0
	late := newCutoverEvent(end, time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "B")
	late.ID = "E2"
	later := assignmentAt(end, end.Add(time.Hour), "B")
	src := eventFixture(e, []computedShift{assignmentAt(a, end, "A"), assignmentAt(a, end, "B"), later})
	src.Rotations[0].Events = append(src.Rotations[0].Events, late)
	p := preview{Window: period{a.Add(-time.Hour), a.AddDate(0, 0, 1)}}
	if err := p.convertShifts(src, []shiftOverride{}, time.UTC); err != nil {
		t.Fatal(err)
	}
	src.Final.Assignments = append(src.Final.Assignments, later)
	if err := p.convertShifts(src, []shiftOverride{}, time.UTC); err == nil || !strings.Contains(err.Error(), "overlapping assignments") {
		t.Fatal("duplicate return on an ordinary shift accepted", err)
	}
}

func TestAllMembersCutover(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	end, lo, hi := a.Add(8*time.Hour), a.Add(3*time.Hour), a.Add(4*time.Hour)
	times := cutoverTimes{planned: a.Add(-time.Hour), start: a.Add(-time.Hour)}
	e := newCutoverEvent(a, 8*time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "A", "B")
	e.Strategy.Type, e.Strategy.Turns = "every_member_assignment_strategy", 0
	o := shiftOverride{reference: reference{"O"}, Rotation: "R1", Start: lo, End: hi, From: shiftMember{"user_member", "A"}, To: shiftMember{"user_member", "C"}}
	const prefix = "rotation/R1/event/E1/member/"
	base := map[string][]entry{prefix + "A": {{a, end, reference{"A"}}}, prefix + "B": {{a, end, reference{"B"}}}}
	covered := []entry{{a, lo, reference{"A"}}, {lo, hi, reference{"C"}}, {hi, end, reference{"A"}}}
	peer := base[prefix+"B"]
	pd := append(slices.Clone(covered), peer...)
	for _, tc := range []struct {
		name, reason string
		a, b         []entry
	}{
		{"scoped replacement", "", covered, peer},
		{"missing peer", "Final timeline for rotation/R1 differs", covered, nil},
		{"same responders on swapped rotations", "Final timeline for " + prefix + "A differs", peer, covered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			staged := stagedEvent{base: base, final: map[string][]entry{prefix + "A": tc.a, prefix + "B": tc.b}, overrides: []shiftOverride{o}}
			checkEventCutover(t, times, e, e, []reference{}, pd, staged, tc.reason)
		})
	}
}

func TestExceptionHandoffsAtCutover(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	times := cutoverTimes{planned: a.Add(-time.Hour), start: a.Add(-time.Hour)}
	e := newCutoverEvent(a, 8*time.Hour, "Etc/UTC", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR;COUNT=7", "A", "B")
	e.Recurrence = append(e.Recurrence, "EXDATE:20270107T090000Z", "RDATE:20270109T090000Z")
	const prefix = "rotation/R1/event/E1"
	shift := func(day int, who string) entry {
		start := a.AddDate(0, 0, day)
		return entry{start, start.Add(8 * time.Hour), reference{who}}
	}
	pd := []entry{shift(0, "A"), shift(1, "B"), shift(2, "A"), shift(4, "B"), shift(5, "A"), shift(7, "B"), shift(8, "A")}
	friday := prefix + "/from/2027-01-08T09:00:00Z"
	rows := map[string][]entry{prefix: pd[:3], friday: pd[3:4], prefix + "/extra/2027-01-09T09:00:00Z": pd[4:5], prefix + "/from/2027-01-11T09:00:00Z": pd[5:]}
	checkEventCutover(t, times, e, e, []reference{}, pd, stagedEvent{base: rows, final: rows}, "")
	rows[friday] = []entry{shift(4, "A")}
	checkEventCutover(t, times, e, e, []reference{}, pd, stagedEvent{base: rows, final: rows}, "Base timeline for rotation/R1 differs")
}

func TestExceptionDatesAfterFiniteRecurrence(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	start := a.AddDate(0, 0, 2)
	extra := a.AddDate(0, 0, 4)
	e := newCutoverEvent(a, 2*time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "A", "B")
	e.Recurrence = append(e.Recurrence, "RDATE:20270108T090000Z,20270108T090000Z", "EXDATE:20270109T090000Z", "RDATE:20270109T090000Z")
	// The initial A turn expired before the refresh. The next actual shift is B.
	p := preview{Window: period{start, start.AddDate(1, 0, 0)}}
	data := eventFixture(e, []computedShift{assignmentAt(extra, extra.Add(2*time.Hour), "B")})
	for _, windowStart := range []time.Time{start, extra.Add(time.Hour)} {
		p.Window.Start = windowStart
		if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err != nil || len(p.Rotations) != 1 || p.Rotations[0].Participants[0] != "B" {
			t.Fatal(windowStart, p.Rotations, err)
		}
	}
}

func TestExceptionDatesGroupedTurns(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	e := newCutoverEvent(a, 2*time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=6", "A", "B")
	e.Strategy.Turns = 2
	e.Recurrence = append(e.Recurrence, "EXDATE:20270105T090000Z", "RDATE:20270107T140000Z")
	p := preview{Window: period{a.Add(-time.Hour), a.AddDate(0, 0, 10)}}
	var final []computedShift
	for i, start := range []time.Time{a, a.AddDate(0, 0, 2), a.AddDate(0, 0, 3), a.AddDate(0, 0, 3).Add(5 * time.Hour), a.AddDate(0, 0, 4), a.AddDate(0, 0, 5)} {
		final = append(final, assignmentAt(start, start.Add(2*time.Hour), []string{"A", "A", "B", "B", "A", "A"}[i]))
	}
	data := eventFixture(e, final)
	if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err != nil {
		t.Fatal(err)
	}
	key := p.Rotations[len(p.Rotations)-1].SourceKey
	p.Window.Start = a.AddDate(0, 0, 4)
	if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err != nil || len(p.Rotations) != 1 || p.Rotations[0].SourceKey != key {
		t.Fatal(p.Rotations, err)
	}
}

func TestExceptionDateReviewLimits(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	for _, tc := range []struct{ line, reason string }{
		{"EXDATE:20270106T090000Z,20270108T090000Z,20270110T090000Z,20270112T090000Z", "more than 4"},
		{"EXDATE:20280107T090000Z", "beyond the verified horizon"},
		{"RDATE:20270107T100000Z", "overlaps another shift"},
		{"RDATE;TZID=Europe/Berlin:20270108T140000", "time zone"},
	} {
		e := newCutoverEvent(a, 2*time.Hour, "Etc/UTC", "FREQ=DAILY", "A", "B")
		e.Recurrence = append(e.Recurrence, tc.line)
		p := preview{Window: period{a.Add(-time.Hour), a.AddDate(1, 0, 0)}}
		_, err := p.eventRotations("R1", e, time.UTC, new([]string))
		if err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("%s: %v", tc.line, err)
		}
	}
}

func TestDatedExceptionsPreserveNextTurn(t *testing.T) {
	a := at("2027-01-04T09:00:00Z")
	for _, members := range [][]string{{"A"}, {"A", "B"}} {
		e := newCutoverEvent(a, 8*time.Hour, "Etc/UTC", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR;COUNT=7", members...)
		e.Recurrence = append(e.Recurrence, "EXDATE;TZID=Etc/UTC:20270107T090000", "RDATE;TZID=Etc/UTC:20270109T090000")
		var final []computedShift
		for i, day := range []int{0, 1, 2, 4, 5, 7, 8} {
			s := a.AddDate(0, 0, day)
			final = append(final, assignmentAt(s, s.Add(8*time.Hour), members[i%len(members)]))
		}
		p := preview{Window: period{a.Add(-time.Hour), a.AddDate(0, 0, 15)}}
		data := eventFixture(e, final)
		if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err != nil {
			t.Fatal(err)
		}
		if len(p.Rotations) > 4 {
			t.Fatalf("one excluded and one extra occurrence need %d rotations", len(p.Rotations))
		}
		for _, day := range []int{3, 6, 9, 10} {
			for _, r := range p.Rotations {
				if who := r.render(time.UTC, p.Window).at(a.AddDate(0, 0, day)); who != "" {
					t.Fatalf("day %d: unexpected %s", day, who)
				}
			}
		}
		if len(members) > 1 {
			data.Final.Assignments = slices.Clone(final)
			data.Final.Assignments[3].Member.User = "A"
			if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err == nil || !strings.Contains(err.Error(), "differs") {
				t.Fatal("wrong Friday handoff accepted", err)
			}
		}
	}
}
