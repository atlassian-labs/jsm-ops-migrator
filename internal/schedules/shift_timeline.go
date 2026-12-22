package schedules

import (
	"cmp"
	"fmt"
	"slices"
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

func (p *preview) verifyShifts(final []computedShift, overrides []shiftOverride, loc *time.Location) error {
	base := make([]timeline, len(p.Rotations))
	targets := make(map[string]int, len(base))
	for i, r := range p.Rotations {
		base[i] = r.render(loc, p.Window)
		targets[r.SourceKey] = i
	}
	var scoped []scopedShift
	slices.SortFunc(overrides, func(a, b shiftOverride) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End), cmp.Compare(a.ID, b.ID))
	})
	seen := map[string]bool{}
	for _, o := range overrides {
		if !validID(o.ID) || seen[o.ID] || o.Start.IsZero() || !o.Start.Before(o.End) {
			return fmt.Errorf("invalid shift override identity or dates")
		}
		seen[o.ID] = true
		if !o.End.After(p.Window.Start) || !o.Start.Before(p.Window.End) {
			continue
		}
		pieces, err := o.assignments(p, base, loc)
		if err != nil {
			return err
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
			return fmt.Errorf("overlapping overrides on %s require review", o.Rotation)
		}
		masks[i].add(period{start, end}, o.User)
	}
	p.Scoped = scoped

	// Compare per source before taking the union. One rotation otherwise
	// hides a missing shift on another when they have the same responder.
	got := map[string]timeline{}
	for i, r := range p.Rotations {
		lane := combine(p.Window, []timeline{masks[i], base[i]}, false)
		got[r.Layer] = append(got[r.Layer], lane...)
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
		if err := normalizeShifts(actual, r.Layer); err != nil {
			return err
		}
		if diff := difference("Converted final for "+r.Layer, p.Window, expected, actual); diff != "" {
			return fmt.Errorf("%s", diff)
		}
	}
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
		if err := normalizeShifts(lane, key); err != nil {
			return nil, err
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
			if err := normalizeShifts(lane, key); err != nil {
				return nil, err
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
			lanes[key] = clipped
		} else {
			delete(lanes, key)
		}
	}
	return lanes, nil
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
			lane = r.render(loc, period{p.Window.Start, o.End})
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
				Start: start, End: end, Piece: end.Before(o.End)})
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
