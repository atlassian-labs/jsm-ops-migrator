package schedules

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Parse only recurrence components with an exact rotation representation.
// In particular, EXDATE and RDATE change the phase of later hand-offs.
type recurrence struct {
	frequency string
	interval  int
	days      [7]bool
	count     int
	until     time.Time
}

func parseRecurrence(lines []string) (recurrence, error) {
	rule := recurrence{interval: 1}
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "RRULE:") {
		return rule, fmt.Errorf("expected a single RRULE without EXDATE or RDATE exceptions")
	}
	seen := map[string]bool{}
	for part := range strings.SplitSeq(strings.TrimPrefix(lines[0], "RRULE:"), ";") {
		k, v, ok := strings.Cut(part, "=")
		if !ok || seen[k] || v == "" {
			return rule, fmt.Errorf("invalid or duplicate recurrence component")
		}
		seen[k] = true
		switch k {
		case "FREQ":
			rule.frequency = v
		case "INTERVAL", "COUNT":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 100000 || k == "INTERVAL" && n > 300 {
				return rule, fmt.Errorf("invalid or unsupported %s", k)
			}
			if k == "COUNT" {
				rule.count = n
			} else {
				rule.interval = n
			}
		case "UNTIL":
			t, err := time.Parse("20060102T150405Z", v)
			if err != nil || t.IsZero() {
				return rule, fmt.Errorf("expected a UTC UNTIL date-time")
			}
			rule.until = t
		case "BYDAY":
			names := map[string]int{"SU": 0, "MO": 1, "TU": 2, "WE": 3, "TH": 4, "FR": 5, "SA": 6}
			for token := range strings.SplitSeq(v, ",") {
				d, ok := names[token]
				if !ok || rule.days[d] {
					return rule, fmt.Errorf("invalid or unsupported BYDAY")
				}
				rule.days[d] = true
			}
		case "WKST":
			if v != "MO" {
				return rule, fmt.Errorf("unsupported week start")
			}
		default:
			return rule, fmt.Errorf("unsupported recurrence component")
		}
	}
	if rule.count > 0 && !rule.until.IsZero() {
		return rule, fmt.Errorf("COUNT and UNTIL cannot be combined")
	}
	switch rule.frequency {
	case "DAILY", "WEEKLY", "HOURLY":
	case "MONTHLY":
		return rule, fmt.Errorf("monthly events need manual review")
	default:
		return rule, fmt.Errorf("unsupported recurrence frequency")
	}
	if rule.frequency == "DAILY" && rule.days == [7]bool{true, true, true, true, true, true, true} {
		rule.days = [7]bool{}
	}
	return rule, nil
}

func (e shiftEvent) propose(w period, loc *time.Location, source string, changes *timingChanges, notes *[]string) (rotation, error) {
	var r rotation
	rule, err := parseRecurrence(e.Recurrence)
	if err != nil {
		return r, err
	}
	zone, err := time.LoadLocation(e.Start.Zone)
	if e.Start.Zone == "" || e.Start.Zone == "Local" || e.End.Zone != e.Start.Zone || err != nil {
		return r, fmt.Errorf("unknown or inconsistent event time zone")
	}
	anchor := e.Start.Date.In(zone)
	width := civil(e.End.Date.In(zone)).Sub(civil(anchor))
	if rule.count == 1 {
		width = e.End.Date.Sub(anchor)
	}
	if anchor.IsZero() || !e.End.Date.After(anchor) || width <= 0 {
		return r, fmt.Errorf("invalid shift duration")
	}
	r.StartDate = roundDate(anchor)
	unit := rule.turn(&r, anchor.Weekday())
	if rule.frequency == "WEEKLY" && rule.interval > 1 && r.Type == "daily" {
		return r, fmt.Errorf("INTERVAL with selected weekdays needs manual review")
	}
	if rule.count == 1 {
		r.EndDate = &e.End.Date
	} else {
		r.EndDate, err = rule.lastEnd(anchor, width, unit)
		if err != nil {
			return r, err
		}
	}
	if !e.Until.IsZero() && (r.EndDate == nil || e.Until.Before(*r.EndDate)) {
		r.EndDate = &e.Until
	}
	if r.EndDate != nil {
		if r.EndDate.Year() > 9999 || !r.EndDate.After(anchor) {
			return r, fmt.Errorf("invalid event end date")
		}
		if !r.EndDate.After(w.Start) {
			return r, nil
		}
		if !r.EndDate.After(e.Since) {
			return r, fmt.Errorf("invalid effective end")
		}
	}
	if e.Strategy.Type == "every_member_assignment_strategy" {
		return r, fmt.Errorf("all-members-on-call events need manual review")
	}
	if e.Strategy.Type != "rotating_member_assignment_strategy" || e.Strategy.Turns <= 0 || len(e.Strategy.Members) == 0 {
		return r, fmt.Errorf("missing or unsupported assignment strategy")
	}
	if width > 7*24*time.Hour {
		return r, fmt.Errorf("shift duration exceeds one week")
	}
	if !anchor.Before(w.End) || !e.Since.Before(w.End) {
		return r, fmt.Errorf("event starts beyond the verified window")
	}
	if rule.days != [7]bool{} && !rule.days[anchor.Weekday()] {
		return r, fmt.Errorf("event start does not match BYDAY")
	}
	// Preserve the phase relative to DTSTART even if the event becomes
	// effective in the middle of a turn.
	effectiveStart := roundDate(e.Since)
	if e.Since.After(anchor) && effectiveStart.After(w.Start) {
		r.SuppressUntil = &effectiveStart
	}
	since := anchor
	if e.Since.After(since) {
		since = e.Since
	}
	label := source + " event " + e.ID
	add := func(edge string, from, to time.Time, every time.Duration, widen bool) {
		bound := time.Time{}
		if r.EndDate != nil {
			bound = r.EndDate.UTC()
		}
		begin := since.UTC()
		// At the first opening and last closing the UTC date and local
		// restriction both apply. The one-off rules below describe their intersection.
		if every != 0 && edge == "start" && !since.After(anchor) {
			begin = anchor.UTC().Add(time.Nanosecond)
		}
		if every != 0 && edge == "end" && !bound.IsZero() {
			bound = bound.Add(-time.Nanosecond)
		}
		changes.add(timingChange{Source: source, Event: e.ID, Edge: edge, From: from, To: to, Every: every, Since: begin, Until: bound, Widen: widen})
	}
	wall := civil(anchor.In(loc))
	localStart := roundDate(wall)
	localEnd := roundDate(wall.Add(width))
	fullTurn := width == unit*time.Duration(rule.interval) && (rule.days == [7]bool{} || r.Type == "weekly")
	widen := rule.count != 1 && !fullTurn && localStart.Minute() == 0 && localEnd.Sub(localStart) == slot
	if widen {
		localEnd = localEnd.Add(slot)
	}
	if rule.count != 1 && !fullTurn && !localStart.Before(localEnd) {
		return r, fmt.Errorf("event %s rounds to an empty window: %s to %s local", e.ID, clockRange(wall, wall.Add(width)), clockRange(localStart, localEnd))
	}
	if e.Since.After(anchor) && (e.Since.After(w.Start) || effectiveStart.After(w.Start)) && !e.Since.Equal(effectiveStart) {
		add("start", e.Since.UTC(), effectiveStart, 0, false)
		*notes = append(*notes, fmt.Sprintf("%s: changed effective start from %s to %s.", label, stamp(e.Since), stamp(effectiveStart)))
	}
	if !anchor.Equal(r.StartDate) || (!fullTurn && rule.count != 1 && !wall.Equal(localStart)) {
		if !anchor.Equal(r.StartDate) {
			*notes = append(*notes, fmt.Sprintf("%s: rounded handoff from %s to %s.", label, stamp(anchor), stamp(r.StartDate)))
		}
		if fullTurn && rule.count != 1 {
			add("handoff", wall, wall.Add(r.StartDate.Sub(anchor)), unit*time.Duration(rule.interval), false)
		} else {
			first := r.StartDate
			// A rounded UTC start can precede the opening of the local restriction.
			if rule.count != 1 && !fullTurn {
				if opens := anchor.Add(localStart.Sub(wall)); opens.After(first) {
					first = opens.UTC()
				}
			}
			add("start", anchor.UTC(), first, 0, false)
		}
	}
	if rule.count != 1 && !fullTurn {
		if !wall.Equal(localStart) || !wall.Add(width).Equal(roundDate(wall.Add(width))) {
			*notes = append(*notes, fmt.Sprintf("%s: rounded window %s to %s local (%s).", label, clockRange(wall, wall.Add(width)), clockRange(localStart, roundDate(wall.Add(width))), loc))
		}
		if widen {
			*notes = append(*notes, fmt.Sprintf("%s: widen same-hour window %s to %s local (%s).", label, clockRange(localStart, localEnd.Add(-slot)), clockRange(localStart, localEnd), loc))
		}
		every := unit * time.Duration(rule.interval)
		offsets := []time.Duration{0}
		if rule.days != [7]bool{} && r.Type != "weekly" {
			every = 7 * 24 * time.Hour
			offsets = rule.weekOffsets(anchor)
		}
		for _, offset := range offsets {
			add("start", wall.Add(offset), localStart.Add(offset), every, false)
			add("end", wall.Add(width+offset), localEnd.Add(offset), every, widen)
		}
	}
	if r.EndDate != nil {
		end := roundDate(*r.EndDate)
		if widen && (e.Until.IsZero() || r.EndDate.Before(e.Until)) {
			end = roundDate(r.EndDate.Add(slot))
			if !e.Until.IsZero() && end.After(roundDate(e.Until)) {
				end = roundDate(e.Until)
			}
		}
		if !end.After(r.StartDate) || !end.After(effectiveStart) {
			return r, fmt.Errorf("rounded event end %s does not follow its start", stamp(end))
		}
		if !end.Equal(*r.EndDate) {
			*notes = append(*notes, fmt.Sprintf("%s: changed end from %s to %s.", label, stamp(*r.EndDate), stamp(end)))
		}
		closes := end
		if rule.count != 1 && !fullTurn {
			lastWall := civil(r.EndDate.In(loc))
			if lastWall.Sub(wall.Add(width))%unit == 0 {
				localClose := r.EndDate.Add(localEnd.Sub(wall.Add(width)))
				if localClose.Before(closes) {
					closes = localClose
				}
			}
		}
		add("end", r.EndDate.UTC(), closes.UTC(), 0, widen)
		r.EndDate = &end
	}
	if rule.count == 1 {
		// The explicit instants already bound one continuous assignment. A
		// weekly restriction would introduce a gap when the clock repeats.
		user, err := e.Strategy.Members[0].participant()
		if err != nil {
			return r, err
		}
		r.Type, r.Length, r.Participants = "daily", 1, []string{user}
		return r, nil
	}
	if !fixedDifference(zone, loc, anchor, w, r.EndDate) {
		return r, fmt.Errorf("event and schedule time zones change their relative UTC offset")
	}
	stride, err := rule.restrict(&r, anchor, width, unit, localStart, localEnd.Sub(localStart))
	if err != nil {
		return r, err
	}
	// A hand-off counts active occurrences. Do not advance the member on
	// weekdays absent from the rule. A skipped calendar interval does need
	// an explicit empty turn when the restriction repeats every interval.
	turns := e.Strategy.Turns
	if len(r.Restrictions.Windows) == 0 && stride == 1 && turns <= 10000 {
		r.Length *= turns
		turns = 1
	}
	if turns > 300 || stride > 300 || len(e.Strategy.Members) > 300/(stride*turns) {
		return r, fmt.Errorf("event needs more than 300 participants")
	}
	for _, m := range e.Strategy.Members {
		user, err := m.participant()
		if err != nil {
			return r, err
		}
		for range turns {
			r.Participants = append(r.Participants, user)
			for range stride - 1 {
				r.Participants = append(r.Participants, noOne)
			}
		}
	}
	// In a quarter-hour zone the UTC rotation handoff can fall inside the
	// local restriction. Two distinct participants would split that shift.
	if !fullTurn && civil(r.StartDate.In(loc)).After(localStart) && slices.ContainsFunc(r.Participants, func(id string) bool { return id != r.Participants[0] }) {
		return r, fmt.Errorf("the rounded UTC handoff at %s falls after the %s local opening in %s; set up this rotation manually to preserve the responder change", stamp(r.StartDate), localStart.Format("15:04"), loc)
	}
	return r, nil
}

// Check both sets of zone transitions. Comparing offsets only at the two
// ends misses regions that switch to summer time on different dates.
func fixedDifference(zone, loc *time.Location, anchor time.Time, w period, end *time.Time) bool {
	if zone == loc || zone.String() == loc.String() {
		return true
	}
	offset := func(at time.Time) int {
		_, a := at.In(zone).Zone()
		_, b := at.In(loc).Zone()
		return a - b
	}
	want := offset(anchor)
	for _, z := range []*time.Location{zone, loc} {
		for t := anchor; t.Before(w.End) && (end == nil || t.Before(*end)); {
			if offset(t) != want {
				return false
			}
			_, next := t.In(z).ZoneBounds()
			if next.IsZero() {
				break
			}
			if !next.After(t) {
				return false
			}
			t = next
		}
	}
	return true
}

// A weekly rule with multiple weekdays advances once per selected day.
// Use the same calendar step for restriction windows and finite recurrences.
func (rule *recurrence) turn(r *rotation, start time.Weekday) time.Duration {
	r.Length = 1
	if rule.frequency == "HOURLY" {
		r.Type = "hourly"
		return time.Hour
	}
	var onlyStart [7]bool
	onlyStart[start] = true
	if rule.frequency == "WEEKLY" && (rule.days == [7]bool{} || rule.days == onlyStart) {
		rule.days = onlyStart
		r.Type = "weekly"
		return 7 * 24 * time.Hour
	}
	r.Type = "daily"
	return 24 * time.Hour
}

func (rule recurrence) restrict(r *rotation, anchor time.Time, width, unit time.Duration, local time.Time, roundedWidth time.Duration) (int, error) {
	if rule.interval > 1 && rule.days != [7]bool{} && r.Type == "daily" {
		return 0, fmt.Errorf("INTERVAL with selected weekdays needs manual review")
	}
	stride := rule.interval
	if width == unit*time.Duration(stride) {
		r.Length = stride
		stride = 1
		if rule.days == [7]bool{} || r.Type == "weekly" {
			return stride, nil
		}
	} else if width > unit && rule.frequency != "HOURLY" {
		return 0, fmt.Errorf("shift spans more than one restricted turn")
	}

	var mask week
	if rule.frequency == "HOURLY" {
		if 24%rule.interval != 0 || width > time.Duration(rule.interval)*time.Hour {
			return 0, fmt.Errorf("hourly pattern does not repeat on a daily grid")
		}
		r.Length, stride = rule.interval, 1
	}
	for _, offset := range rule.weekOffsets(anchor) {
		start := local.Add(offset)
		for n := range int(roundedWidth / slot) {
			mask[(weekSlot(start)+n)%slotsPerWeek] = true
		}
	}
	var all week
	for i := range all {
		all[i] = true
	}
	chunks, err := mask.chunks(all)
	if err != nil {
		return 0, err
	}
	if len(chunks) != 1 {
		return 0, fmt.Errorf("event exceeds the restriction limit for one rotation")
	}
	r.Restrictions = chunks[0]
	return stride, nil
}

// Calendar offsets keep weekday restrictions fixed across DST.
func (rule recurrence) weekOffsets(anchor time.Time) []time.Duration {
	step := 24 * time.Hour
	if rule.frequency == "HOURLY" {
		step = time.Duration(rule.interval) * time.Hour
	}
	var offsets []time.Duration
	for d := time.Duration(0); d < 7*24*time.Hour; d += step {
		if rule.days == [7]bool{} || rule.days[civil(anchor).Add(d).Weekday()] {
			offsets = append(offsets, d)
		}
	}
	return offsets
}

// RFC 5545 uses the first occurrence of a repeated local time. time.Date
// may choose either side of the transition, and a rollback can be shorter
// than an hour. Use the actual offset change and confirm the wall time.
func firstLocal(t time.Time, loc *time.Location) time.Time {
	local := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc)
	begin, _ := local.ZoneBounds()
	if !begin.IsZero() {
		_, before := begin.Add(-time.Nanosecond).Zone()
		_, after := local.Zone()
		if before > after {
			first := local.Add(time.Duration(after-before) * time.Second)
			if civil(first).Equal(t) {
				return first
			}
		}
	}
	return local
}

// COUNT and UNTIL bound recurrence starts. Include the whole last occurrence.
func (rule recurrence) lastEnd(start time.Time, width, unit time.Duration) (*time.Time, error) {
	if rule.count == 0 && rule.until.IsZero() {
		return nil, nil
	}
	if rule.until.Before(start) && !rule.until.IsZero() {
		return nil, fmt.Errorf("UNTIL precedes the first shift")
	}
	step := unit * time.Duration(rule.interval)
	var last time.Time
	count := 0
	for t, n := civil(start), 0; ; t, n = t.Add(step), n+1 {
		if n > 100000 {
			return nil, fmt.Errorf("finite recurrence too long to check")
		}
		if !rule.until.IsZero() && firstLocal(t, start.Location()).After(rule.until) {
			break
		}
		if rule.days != [7]bool{} && !rule.days[t.Weekday()] {
			continue
		}
		last = firstLocal(t.Add(width), start.Location()).UTC()
		count++
		if count == rule.count {
			break
		}
	}
	if last.IsZero() {
		return nil, fmt.Errorf("no occurrence before UNTIL")
	}
	return &last, nil
}
