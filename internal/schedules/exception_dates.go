package schedules

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Bound the shape an operator has to review. Two separate date exceptions can
// produce a recurring prefix, a middle segment, one extra shift and a tail.
const maxDatedRotations = 4

// An exclusion wins when both properties name the same occurrence.
type exceptionDate struct{ exclude bool }

type datedExceptions map[time.Time]exceptionDate

// An RDATE can outlive a finite RRULE, including a shift already in progress
// at the start of verification. EXDATE alone never extends coverage.
func (dates datedExceptions) addsCoverageAfter(start, until time.Time, zone *time.Location, width time.Duration) bool {
	if !until.IsZero() && !until.After(start) {
		return false
	}
	for day, date := range dates {
		if date.exclude || (!until.IsZero() && !day.Before(until)) {
			continue
		}
		if firstLocal(civil(day.In(zone)).Add(width), zone).After(start) {
			return true
		}
	}
	return false
}

func (e shiftEvent) exceptionDates() ([]string, datedExceptions, error) {
	var rules []string
	dates := datedExceptions{}
	for _, line := range e.Recurrence {
		prefix, value, ok := strings.Cut(line, ":")
		kind, tz, zoned := strings.Cut(prefix, ";TZID=")
		if kind != "EXDATE" && kind != "RDATE" {
			rules = append(rules, line)
			continue
		}
		if !ok || (zoned && (tz == "" || tz != e.Start.Zone)) {
			return nil, nil, fmt.Errorf("unsupported %s time zone", kind)
		}
		for raw := range strings.SplitSeq(value, ",") {
			var date time.Time
			var err error
			if zoned {
				loc, zoneErr := time.LoadLocation(tz)
				if zoneErr != nil {
					return nil, nil, fmt.Errorf("invalid %s time zone", kind)
				}
				var wall time.Time
				wall, err = time.Parse("20060102T150405", raw)
				date = firstLocal(wall, loc)
				if !civil(date).Equal(wall) {
					return nil, nil, fmt.Errorf("%s falls in a missing local hour", kind)
				}
			} else {
				date, err = time.Parse("20060102T150405Z", raw)
			}
			if err != nil || date.IsZero() {
				return nil, nil, fmt.Errorf("invalid %s date-time", kind)
			}
			date = date.UTC()
			x := dates[date]
			if kind == "EXDATE" {
				x.exclude = true
			}
			dates[date] = x
		}
	}
	// Before DTSTART there is no ordinary turn to remove. Apply exclusion
	// precedence first so a cancelled addition cannot change the first turn.
	maps.DeleteFunc(dates, func(at time.Time, date exceptionDate) bool {
		return date.exclude && at.Before(e.Start.Date)
	})
	return rules, dates, nil
}

// The supported compact case is a daily or weekly shift on selected weekdays.
// Counting complete weeks keeps historical exceptions independent of today's
// verification window and avoids enumerating ordinary shifts.
type weekdayPattern struct {
	anchor  time.Time
	days    [7]bool
	perWeek int
}

func (p weekdayPattern) clockOn(day time.Time) time.Time {
	return civil(day).Truncate(24 * time.Hour).Add(clockOf(p.anchor))
}

func (p weekdayPattern) before(day time.Time) int {
	wall := civil(day.In(p.anchor.Location()))
	n := int((wall.Truncate(24*time.Hour).Unix() - civil(p.anchor).Truncate(24*time.Hour).Unix()) / 86400)
	count := n / 7 * p.perWeek
	for i := 0; i < n%7; i++ {
		if p.days[(int(p.anchor.Weekday())+i)%7] {
			count++
		}
	}
	if p.days[wall.Weekday()] && clockOf(wall) > clockOf(p.anchor) {
		count++
	}
	return count
}

// Advance on the local calendar. A nonexistent handoff must not silently
// shift every subsequent rotation anchor.
func (p weekdayPattern) nextAfter(day time.Time) (time.Time, error) {
	wall := p.clockOn(day)
	if !wall.After(civil(day)) {
		wall = wall.AddDate(0, 0, 1)
	}
	for !p.days[wall.Weekday()] {
		wall = wall.AddDate(0, 0, 1)
	}
	next := firstLocal(wall, p.anchor.Location())
	if !civil(next).Equal(wall) || !roundDate(next).Equal(next) {
		return time.Time{}, fmt.Errorf("resumed shift has an unrepresentable start")
	}
	return next, nil
}

func clockOf(t time.Time) time.Duration {
	wall := civil(t)
	return wall.Sub(wall.Truncate(24 * time.Hour))
}

func (e shiftEvent) datedRotations(base rotation, dates datedExceptions, changes timingChanges, w period) ([]rotation, error) {
	rule, err := parseRecurrence(e.Recurrence)
	if err != nil {
		return nil, err
	}
	zone, err := time.LoadLocation(e.Start.Zone)
	if err != nil {
		return nil, err
	}
	anchor := e.Start.Date.In(zone)
	width := civil(e.End.Date.In(zone)).Sub(civil(anchor))
	if rule.interval != 1 || (rule.frequency != "DAILY" && rule.frequency != "WEEKLY") || len(changes) != 0 || width <= 0 || width >= 24*time.Hour || anchor.YearDay() != e.End.Date.In(zone).YearDay() {
		return nil, fmt.Errorf("EXDATE/RDATE needs a grid-aligned daily or weekly shift within one local day; review manually")
	}
	pattern := weekdayPattern{anchor: anchor, days: rule.days}
	if pattern.days == [7]bool{} {
		for i := range pattern.days {
			pattern.days[i] = rule.frequency == "DAILY" || time.Weekday(i) == anchor.Weekday()
		}
	}
	for _, active := range pattern.days {
		if active {
			pattern.perWeek++
		}
	}
	var parts []rotation
	// A new segment begins on a real ordinary shift. Rotate the member list to
	// preserve the count of active occurrences, including earlier exceptions.
	next := anchor
	delta := 0
	appendRegular := func(end *time.Time) {
		if base.EndDate != nil && (end == nil || base.EndDate.Before(*end)) {
			end = base.EndDate
		}
		if end != nil && (!next.Before(*end) || !end.After(w.Start) || !end.After(e.Since)) {
			return
		}
		part := base
		part.StartDate, part.EndDate = next.UTC(), end
		if !next.Equal(anchor) {
			part.SourceKey += "/from/" + stamp(next)
			part.Name += " from " + stamp(next)
			index := (pattern.before(next) + delta) % len(base.Participants)
			part.Participants = append(slices.Clone(base.Participants[index:]), base.Participants[:index]...)
		}
		if part.SuppressUntil != nil && !part.SuppressUntil.After(part.StartDate) {
			part.SuppressUntil = nil
		}
		parts = append(parts, part)
	}
	var previousExtraEnd time.Time
	for _, date := range slices.SortedFunc(maps.Keys(dates), time.Time.Compare) {
		d := date.In(zone)
		if d.Before(anchor) {
			return nil, fmt.Errorf("RDATE before the first event start requires manual review")
		}
		if !e.Until.IsZero() && !d.Before(e.Until) {
			continue
		}
		ordinary := firstLocal(pattern.clockOn(d), zone)
		onDay := pattern.days[d.Weekday()] && (base.EndDate == nil || ordinary.Before(*base.EndDate))
		exclude := dates[date].exclude
		// Excluding a non-occurrence or re-adding a regular occurrence is a no-op.
		if exclude != (onDay && ordinary.Equal(d)) {
			continue
		}
		if !d.Before(w.End) {
			return nil, fmt.Errorf("EXDATE/RDATE on %s is beyond the verified horizon; review manually", stamp(d))
		}
		if !roundDate(date).Equal(date) || !firstLocal(civil(d), zone).Equal(d) {
			return nil, fmt.Errorf("unrepresentable EXDATE/RDATE boundary")
		}
		// An added shift with a constant responder needs only a bounded
		// rotation. The ordinary rotation keeps running through that date.
		split := exclude || (len(e.Strategy.Members) > 1 && (base.EndDate == nil || d.Before(*base.EndDate)))
		if split {
			appendRegular(&date)
		}
		if exclude {
			delta--
		} else {
			until := firstLocal(civil(d).Add(width), zone)
			if !civil(until).Equal(civil(d).Add(width)) || !roundDate(until).Equal(until) || until.In(zone).YearDay() != d.YearDay() {
				return nil, fmt.Errorf("RDATE has an unrepresentable shift boundary")
			}
			if !e.Until.IsZero() && until.After(e.Until) {
				until = e.Until
			}
			ordinaryEnd := firstLocal(pattern.clockOn(d).Add(width), zone)
			// A replacement may cover the time of an excluded ordinary shift.
			// Other additions on that day still cannot overlap one another.
			ordinaryPresent := onDay && !dates[ordinary.UTC()].exclude
			if d.Before(previousExtraEnd) || (ordinaryPresent && ordinary.Before(until) && d.Before(ordinaryEnd)) {
				return nil, fmt.Errorf("RDATE overlaps another shift; review manually")
			}
			previousExtraEnd = until
			cutoff := d
			if base.EndDate != nil && cutoff.After(*base.EndDate) {
				cutoff = *base.EndDate
			}
			turn := pattern.before(cutoff) + delta
			member := e.Strategy.Members[(turn/e.Strategy.Turns)%len(e.Strategy.Members)]
			who, err := member.participant()
			if err != nil {
				return nil, err
			}
			start := date
			if e.Since.After(start) {
				start = e.Since
			}
			if start.Before(until) && until.After(w.Start) {
				if !roundDate(start).Equal(start) || !roundDate(until).Equal(until) {
					return nil, fmt.Errorf("RDATE effective boundary needs manual review")
				}
				until = until.UTC()
				extra := rotation{Name: base.Name + " on " + stamp(date), Layer: base.Layer, SourceKey: base.SourceKey + "/extra/" + stamp(date), Type: "daily", Length: 1, StartDate: start.UTC(), EndDate: &until, Participants: []string{who}}
				parts = append(parts, extra)
			}
			delta++
		}
		if split {
			next, err = pattern.nextAfter(d)
			if err != nil {
				return nil, err
			}
		}
		if len(parts) > maxDatedRotations {
			return nil, fmt.Errorf("EXDATE/RDATE needs more than %d rotations per sequence; review manually", maxDatedRotations)
		}
	}
	appendRegular(base.EndDate)
	if len(parts) > maxDatedRotations {
		return nil, fmt.Errorf("EXDATE/RDATE needs more than %d rotations per sequence; review manually", maxDatedRotations)
	}
	return parts, nil
}
