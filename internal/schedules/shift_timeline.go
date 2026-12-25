package schedules

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// A v3 override replaces one member on one rotation or custom shift. The
// other concurrent rotations must continue to contribute their responders.
func shiftKey(rotation, custom string) (string, error) {
	switch {
	case custom == "" && validID(rotation):
		return "rotation/" + rotation, nil
	case rotation == "" && validID(custom):
		return "custom/" + custom, nil
	default:
		return "", fmt.Errorf("missing or ambiguous shift source")
	}
}

func (p *preview) shiftMasks(overrides []shiftOverride, base []timeline, loc *time.Location) ([]timeline, error) {
	targets := make(map[string]int, len(base))
	for i, r := range p.Rotations {
		targets[r.SourceKey] = i
	}
	var scoped []scopedShift
	slices.SortFunc(overrides, func(a, b shiftOverride) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End), cmp.Compare(a.ID, b.ID))
	})
	seen := map[string]bool{}
	for _, o := range overrides {
		if !validID(o.ID) || seen[o.ID] || o.Start.IsZero() || !o.Start.Before(o.End) {
			return nil, fmt.Errorf("invalid shift override identity or dates")
		}
		seen[o.ID] = true
		if !o.End.After(p.Window.Start) || !o.Start.Before(p.Window.End) {
			continue
		}
		pieces, err := o.assignments(p, base, loc)
		if err != nil {
			return nil, err
		}
		scoped = append(scoped, pieces...)
	}
	slices.SortFunc(scoped, func(a, b scopedShift) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Rotation, b.Rotation))
	})
	masks := make([]timeline, len(base))
	for _, o := range scoped {
		i := targets[o.Rotation]
		start, end := o.Start, o.End
		if end.After(p.Window.End) {
			end = p.Window.End
		}
		if m := masks[i]; len(m) > 0 && m[len(m)-1].End.After(start) {
			return nil, fmt.Errorf("overlapping overrides on %s require review", o.Rotation)
		}
		masks[i].add(period{start, end}, o.User)
	}
	p.Scoped = scoped

	return masks, nil
}

func (p *preview) verifyShifts(final []computedShift, overrides []shiftOverride, loc *time.Location) error {
	base := make([]timeline, len(p.Rotations))
	for i, r := range p.Rotations {
		base[i] = r.assignments(loc, p.Window)
	}
	masks, err := p.shiftMasks(overrides, base, loc)
	if err != nil {
		return err
	}
	// Compare per source before taking the union. One rotation otherwise
	// hides a missing shift on another when they have the same responder.
	for i := range base {
		base[i] = combine(p.Window, []timeline{masks[i], base[i]}, false)
	}
	got, err := p.rotationCoverage(base)
	if err != nil {
		return err
	}
	want, err := p.computedTimelines(final, overrides, loc)
	if err != nil {
		return err
	}
	for key := range want {
		if _, ok := got[key]; !ok {
			return fmt.Errorf("computed shift names an unknown source %s", key)
		}
	}
	for _, r := range p.Rotations {
		actual, found := got[r.Layer]
		if !found {
			continue
		}
		delete(got, r.Layer)
		expected := want[r.Layer]
		if diff := difference("Converted final for "+r.Layer, p.Window, expected, actual); diff != "" {
			return fmt.Errorf("%s", diff)
		}
	}
	p.Coverage = (rendered{Assignments: final}).coveredPeriods(want)
	return nil
}

func (p preview) computedTimelines(final []computedShift, overrides []shiftOverride, loc *time.Location) (map[string]timeline, error) {
	if final == nil {
		return nil, fmt.Errorf("PagerDuty did not return computed shift assignments")
	}
	lanes := map[string]timeline{}
	for _, a := range final {
		if a.Start.IsZero() || !a.Start.Before(a.End) {
			return nil, fmt.Errorf("invalid computed shift interval")
		}
		if len(p.Timing) == 0 && (!a.End.After(p.Window.Start) || !a.Start.Before(p.Window.End)) {
			continue
		}
		key, err := shiftKey(a.Source.Rotation, a.Source.Shift)
		if err != nil {
			return nil, fmt.Errorf("computed shift: %w", err)
		}
		who, err := a.Member.participant()
		if err != nil {
			return nil, fmt.Errorf("computed shift: %w", err)
		}
		lanes[key] = append(lanes[key], interval{period{a.Start, a.End}, who})
	}
	bySource := map[string][]shiftOverride{}
	if len(p.Timing) > 0 {
		for _, o := range overrides {
			key, err := shiftKey(o.Rotation, o.Shift)
			if err != nil || !validID(o.ID) || o.Start.IsZero() || !o.Start.Before(o.End) {
				return nil, fmt.Errorf("invalid scoped override while checking time changes")
			}
			bySource[key] = append(bySource[key], o)
		}
	}
	// Check the original render before moving either edge. Rounding must
	// never make a contradictory source render appear well formed.
	for key, lane := range lanes {
		concurrent := slices.ContainsFunc(p.Rotations, func(r rotation) bool { return r.Layer == key && r.ConcurrentEvent != "" })
		if !concurrent {
			if err := normalizeShifts(lane, key); err != nil {
				return nil, err
			}
		}
		if len(p.Timing) > 0 {
			for i, x := range lane {
				span, err := p.Timing.project(key, x.period, loc)
				if err != nil {
					return nil, err
				}
				if span != x.period {
					for _, o := range bySource[key] {
						if crossesOverrideEdge(x.Start, span.Start, o) || crossesOverrideEdge(x.End, span.End, o) {
							return nil, fmt.Errorf("time change crosses scoped override %s; review manually", o.ID)
						}
					}
					lane[i].period = span
				}
			}
			if !concurrent {
				if err := normalizeShifts(lane, key); err != nil {
					return nil, err
				}
			}
		}
		// Preserve the source key even for an in-window empty-member shift.
		var clipped timeline
		for _, x := range lane {
			if span, ok := intersect(x.period, p.Window); ok {
				clipped = append(clipped, interval{span, x.who})
			}
		}
		if len(clipped) > 0 {
			if concurrent {
				var err error
				clipped, err = p.concurrentTimeline(key, clipped, loc)
				if err != nil {
					return nil, err
				}
			}
			lanes[key] = clipped
		} else {
			delete(lanes, key)
		}
	}
	return lanes, nil
}

// Preserve the source rotation when checking coverage. Only members of the
// same all-members event may overlap within that source.
func (p preview) rotationCoverage(lanes []timeline) (map[string]timeline, error) {
	type eventKey struct{ source, event string }
	events := map[eventKey][]timeline{}
	sources := map[string]timeline{}
	for i, r := range p.Rotations {
		if r.ConcurrentEvent == "" {
			sources[r.Layer] = append(sources[r.Layer], lanes[i]...)
			continue
		}
		lane := slices.Clone(lanes[i])
		if err := normalizeShifts(lane, r.SourceKey); err != nil {
			return nil, err
		}
		k := eventKey{r.Layer, r.ConcurrentEvent}
		events[k] = append(events[k], lane)
	}
	for k, members := range events {
		sources[k.source] = append(sources[k.source], combine(p.Window, members, true)...)
	}
	for key, lane := range sources {
		if err := normalizeShifts(lane, key); err != nil {
			return nil, err
		}
	}
	return sources, nil
}

// PagerDuty identifies the source rotation on computed assignments, including
// replacements. Two member-scoped overrides can converge on the same user.
func (p preview) concurrentTimeline(source string, shifts timeline, loc *time.Location) (timeline, error) {
	type change struct {
		at     time.Time
		member string // Empty for the start or end of an available all-members assignment.
		delta  int
	}
	var edges []change
	add := func(span period, member string) {
		edges = append(edges, change{span.Start, member, 1}, change{span.End, member, -1})
	}
	for _, x := range shifts {
		add(x.period, x.who)
	}
	for _, r := range p.Rotations {
		if r.Layer == source && r.ConcurrentEvent != "" {
			for _, x := range r.assignments(loc, p.Window) {
				add(x.period, "")
			}
		}
	}
	slices.SortFunc(edges, func(a, b change) int { return a.at.Compare(b.at) })
	var result timeline
	active := map[string]int{}
	count, available := 0, 0
	for i := 0; i < len(edges); {
		start := edges[i].at
		for i < len(edges) && edges[i].at.Equal(start) {
			e := edges[i]
			i++
			if e.member == "" {
				available += e.delta
				continue
			}
			count += e.delta
			if e.member != noOne {
				active[e.member] += e.delta
				if active[e.member] == 0 {
					delete(active, e.member)
				}
			}
		}
		if count > 1 && count > available {
			return nil, fmt.Errorf("overlapping assignments within %s exceed the available simultaneous members", source)
		}
		if i < len(edges) && len(active) > 0 {
			result.add(period{start, edges[i].at}, strings.Join(slices.Sorted(maps.Keys(active)), ", "))
		}
	}
	return result, nil
}

func crossesOverrideEdge(a, b time.Time, o shiftOverride) bool {
	if a.Equal(b) {
		return false
	}
	if a.After(b) {
		a, b = b, a
	}
	return (!o.Start.Before(a) && !o.Start.After(b)) || (!o.End.Before(a) && !o.End.After(b))
}

func normalizeShifts(lane timeline, key string) error {
	slices.SortFunc(lane, func(a, b interval) int { return a.Start.Compare(b.Start) })
	for i, x := range lane {
		if i > 0 && x.Start.Before(lane[i-1].End) {
			return fmt.Errorf("overlapping assignments within %s require review", key)
		}
		if x.who == noOne {
			lane[i].who = ""
		}
	}
	return nil
}

// assignments intersects a source override with the shifts of its original member.
func (o shiftOverride) assignments(p *preview, base []timeline, loc *time.Location) ([]scopedShift, error) {
	key, err := shiftKey(o.Rotation, o.Shift)
	if err != nil {
		return nil, fmt.Errorf("override %s: %w", o.ID, err)
	}
	from, err := o.From.participant()
	if err != nil {
		return nil, fmt.Errorf("override %s: %w", o.ID, err)
	}
	to, err := o.To.participant()
	if err != nil {
		return nil, fmt.Errorf("override %s: %w", o.ID, err)
	}
	if o.End.After(p.Window.End.AddDate(1, 0, 0)) {
		return nil, fmt.Errorf("override %s extends beyond the supported range", o.ID)
	}
	var pieces []scopedShift
	for i, r := range p.Rotations {
		if r.Layer != key {
			continue
		}
		lane := base[i]
		if o.End.After(p.Window.End) {
			lane = r.assignments(loc, period{p.Window.Start, o.End})
		}
		for _, x := range lane {
			if x.who != from || !x.End.After(o.Start) || !x.Start.Before(o.End) {
				continue
			}
			start, end := x.Start, x.End
			if start.Before(o.Start) {
				start = o.Start
			}
			if end.After(o.End) {
				end = o.End
			}
			pieces = append(pieces, scopedShift{ID: o.ID, Rotation: r.SourceKey, User: to,
				SourceStart: o.Start, Start: start, End: end, Piece: end.Before(o.End)})
		}
	}
	slices.SortFunc(pieces, func(a, b scopedShift) int { return a.Start.Compare(b.Start) })
	for i := 1; i < len(pieces); i++ {
		if pieces[i].Start.Before(pieces[i-1].End) {
			return nil, fmt.Errorf("override %s matches overlapping assignments", o.ID)
		}
	}
	if len(pieces) == 0 && !o.Start.Before(p.Window.Start) {
		return nil, fmt.Errorf("override %s does not match one member on %s", o.ID, key)
	}
	remainingStart := o.Start
	if remainingStart.Before(p.Window.Start) {
		remainingStart = p.Window.Start
	}
	if o.End.After(p.Window.End) && (len(pieces) != 1 || pieces[0].Start.After(remainingStart) || !pieces[0].End.Equal(o.End)) {
		return nil, fmt.Errorf("override %s spans multiple shifts beyond the verified window", o.ID)
	}
	return pieces, nil
}
