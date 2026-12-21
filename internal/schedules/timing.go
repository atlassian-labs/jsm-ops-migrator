package schedules

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Rules change an observed source edge, never the responder or an entire
// interval. Repeating edges use the schedule's wall clock across DST.
type timingChange struct {
	Source       string
	Event        string        `json:",omitempty"`
	Edge         string        // start, end or handoff
	From         time.Time     `json:"originalTime"`
	To           time.Time     `json:"proposedTime"`
	Every        time.Duration `json:",omitempty"`
	Since, Until time.Time     `json:",omitzero"`
	Widen        bool          `json:",omitempty"`
}

type timingChanges []timingChange

func (c *timingChanges) add(rule timingChange) {
	if !rule.From.Equal(rule.To) && !slices.Contains(*c, rule) {
		*c = append(*c, rule)
	}
}

func (c timingChanges) needsWidening() bool {
	return slices.ContainsFunc(c, func(rule timingChange) bool { return rule.Widen })
}

// A shift that ended before verification began can still be on call after
// an approved edge moves forward. Read it before clipping to the real window.
func (c timingChanges) sourceWindow(w period) period {
	var lookback time.Duration
	for _, rule := range c {
		lookback = max(lookback, rule.To.Sub(rule.From))
	}
	w.Start = w.Start.Add(-lookback)
	return w
}

func (c timingChanges) approvedBy(approved timingChanges) bool {
	for _, rule := range c {
		if !slices.Contains(approved, rule) {
			return false
		}
	}
	return true
}

func (c timingChanges) move(source, edge string, at time.Time, loc *time.Location) (time.Time, error) {
	out := at
	for _, rule := range c {
		if rule.Source != source || (rule.Edge != edge && rule.Edge != "handoff") ||
			(!rule.Since.IsZero() && at.Before(rule.Since)) || (!rule.Until.IsZero() && at.After(rule.Until)) {
			continue
		}
		if rule.Every == 0 {
			if !at.Equal(rule.From) {
				continue
			}
		} else if civil(at.In(loc)).Sub(rule.From)%rule.Every != 0 {
			continue
		}
		next := at.Add(rule.To.Sub(rule.From))
		if rule.Every != 0 && !civil(next.In(loc)).Equal(civil(at.In(loc)).Add(rule.To.Sub(rule.From))) {
			return at, fmt.Errorf("clock change crosses a DST transition at %s; review manually", stamp(at))
		}
		if rule.Widen && rule.Event == "" && !rule.Until.IsZero() && next.After(rule.Until) {
			// A lower layer regains its original coverage when precedence changes.
			next = rule.Until
			if next.Equal(at) {
				continue
			}
		}
		if !out.Equal(at) && !out.Equal(next) {
			return at, fmt.Errorf("conflicting changes for %s at %s", source, stamp(at))
		}
		out = next
	}
	return out, nil
}

func (c timingChanges) project(source string, span period, loc *time.Location) (period, error) {
	start, err := c.move(source, "start", span.Start, loc)
	if err != nil {
		return period{}, err
	}
	end, err := c.move(source, "end", span.End, loc)
	if err != nil {
		return period{}, err
	}
	if !start.Before(end) {
		return period{}, fmt.Errorf("rounding removes or reverses coverage for %s from %s to %s", source, stamp(span.Start), stamp(span.End))
	}
	return period{start, end}, nil
}

// Work from the independent per-layer render. Moving a handoff retains the
// responders on both sides; a different responder still fails comparison.
func (c timingChanges) layerBase(layers []layer, w period, loc *time.Location) (timeline, error) {
	var lanes []timeline
	source := c.sourceWindow(w)
	for _, l := range layers {
		if !l.End.IsZero() && !l.End.After(source.Start) {
			continue
		}
		r := rendered{Entries: slices.Clone(l.Entries)}
		for i, e := range r.Entries {
			span, err := c.project(l.ID, period{e.Start, e.End}, loc)
			if err != nil {
				return nil, err
			}
			r.Entries[i].Start, r.Entries[i].End = span.Start, span.End
		}
		lane, err := r.timeline(w)
		if err != nil {
			return nil, err
		}
		lanes = append(lanes, lane)
	}
	return combine(w, lanes, false), nil
}

func clockRange(start, end time.Time) string {
	s := start.Format("15:04:05.999999999") + "–" + end.Format("15:04:05.999999999")
	days := int(end.Truncate(24*time.Hour).Sub(start.Truncate(24*time.Hour)) / (24 * time.Hour))
	if days > 0 {
		s += fmt.Sprintf(" (+%dd)", days)
	}
	return s
}

// Prefer the exact flattened rotations. An isolated half-hour in a source
// layer may already disappear under a higher-precedence layer or a date bound.
func planLayerTimes(layers []layer, w period, loc *time.Location) ([]rotation, timingChanges, []string, error) {
	return buildRotations(layers, w, loc, true)
}

// A widening changes precedence only while this set of layers is active.
// Resolve higher layers first so each added slot also masks the lower layers.
func segmentCoverage(p prepared, span, w period, loc *time.Location, claimed, slots week, lower []prepared, allowWiden bool) (week, timingChanges, []string, error) {
	requested := map[int]bool{}
	for {
		mask, changes, notes, err := roundedLayer(p.source, w, loc, requested)
		if err != nil {
			return week{}, nil, nil, err
		}
		for i := range mask {
			mask[i] = mask[i] && !claimed[i]
		}
		_, err = mask.chunks(slots)
		if refused, ok := err.(*sameHourWindows); ok && allowWiden {
			count := len(requested)
			for _, x := range refused.windows {
				requested[x.To] = true
			}
			if len(requested) == count {
				return week{}, nil, nil, fmt.Errorf("layer %s: the widened window would conflict with layer precedence; review the schedule manually", p.source.ID)
			}
			continue
		}
		if err != nil {
			return week{}, nil, nil, fmt.Errorf("layer %s: %w", p.source.ID, err)
		}
		for i, rule := range changes {
			if rule.Every != 0 && rule.Edge != "handoff" {
				changes[i].Since, changes[i].Until = span.Start.UTC(), span.End.UTC()
			}
		}
		if len(requested) > 0 {
			dates := "from " + stamp(span.Start)
			if !span.End.IsZero() {
				dates += " until " + stamp(span.End)
			}
			for i, note := range notes {
				if strings.Contains(note, "same-hour window") {
					notes[i] = strings.TrimSuffix(note, ".") + ", " + dates + "."
				}
			}
			for _, other := range lower {
				if span.Start.Before(other.start) || (!other.end.IsZero() && !span.Start.Before(other.end)) {
					continue
				}
				for k := range requested {
					if mask[k] && slots[k] && other.mask[k] {
						notes = append(notes, "The added half-hour takes precedence over coverage from lower layer "+other.source.ID+".")
						break
					}
				}
			}
		}
		return mask, changes, notes, nil
	}
}

// Keep dates in UTC for rotation writes and weekly restriction clocks in
// local time. Their grids differ in zones with a quarter-hour offset.
func roundedLayer(l layer, w period, loc *time.Location, requested map[int]bool) (week, timingChanges, []string, error) {
	var changes timingChanges
	var notes []string
	monday := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, edge := range []struct {
		name string
		at   time.Time
	}{{"start", l.Start}, {"end", l.End}} {
		if !edge.at.IsZero() && (!edge.at.Before(w.Start) || roundDate(edge.at).After(w.Start)) {
			changes.add(timingChange{Source: l.ID, Edge: edge.name, From: edge.at.UTC(), To: roundDate(edge.at)})
		}
	}
	if l.Turn > 0 && !l.Anchor.IsZero() {
		from := civil(l.Anchor.In(loc))
		changes.add(timingChange{Source: l.ID, Edge: "handoff", From: from, To: from.Add(roundDate(l.Anchor).Sub(l.Anchor)), Every: time.Duration(l.Turn) * time.Second})
	}
	raw := l.Restrictions
	l.Restrictions = make([]restriction, 0, len(raw))
	for _, r := range raw {
		clock, _ := time.Parse("15:04:05", r.Start) // validated by coverage
		day, count := 0, 7
		if r.Type == "weekly_restriction" {
			day, count = r.Day-1, 1
		}
		from := monday.AddDate(0, 0, day).Add(time.Duration(clock.Hour()*3600+clock.Minute()*60+clock.Second())*time.Second + time.Duration(clock.Nanosecond()))
		to := from.Add(time.Duration(r.Duration) * time.Second)
		a, b := roundDate(from), roundDate(to)
		if !a.Before(b) {
			return week{}, nil, notes, fmt.Errorf("layer %s: %s rounds to the empty window %s local", l.ID, clockRange(from, to), clockRange(a, b))
		}
		// A daily restriction can be joined to another window on only
		// some weekdays. Widen only the isolated half-hours JSM rejects.
		widen := make([]bool, count)
		for d := range count {
			n := (weekSlot(b) + d*slotsPerDay) % slotsPerWeek
			widen[d] = requested[n]
		}
		daily := count == 7 && (!slices.Contains(widen, true) || !slices.Contains(widen, false))
		if daily {
			widen = widen[:1]
		}
		for d, extend := range widen {
			offset := time.Duration(d) * 24 * time.Hour
			every, label := 7*24*time.Hour, from.Add(offset).Weekday().String()
			proposed := restriction{Type: "weekly_restriction", Day: (int(a.Add(offset).Weekday())+6)%7 + 1, Start: a.Format("15:04:05")}
			if daily {
				every, label, proposed.Type, proposed.Day = 24*time.Hour, "daily", "daily_restriction", 0
			}
			end := b
			if !a.Equal(from) || !b.Equal(to) {
				notes = append(notes, fmt.Sprintf("Layer %s: rounded %s window %s to %s local (%s).", l.ID, label, clockRange(from, to), clockRange(a, b), loc))
			}
			if extend {
				end = b.Add(slot)
				notes = append(notes, fmt.Sprintf("Layer %s: widen %s same-hour window %s to %s local (%s).", l.ID, label, clockRange(b.Add(-slot), b), clockRange(b.Add(-slot), end), loc))
			}
			changes.add(timingChange{Source: l.ID, Edge: "start", From: from.Add(offset), To: a.Add(offset), Every: every})
			changes.add(timingChange{Source: l.ID, Edge: "end", From: to.Add(offset), To: end.Add(offset), Every: every, Widen: extend})
			proposed.Duration = int(end.Sub(a) / time.Second)
			l.Restrictions = append(l.Restrictions, proposed)
		}
	}
	mask, _, err := coverage(l.Restrictions)
	return mask, changes, notes, err
}
