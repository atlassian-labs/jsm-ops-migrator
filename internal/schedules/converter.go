package schedules

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

type layerUser struct {
	User reference `json:"user"`
}
type layer struct {
	reference
	rendered
	Start        time.Time     `json:"start"`
	End          time.Time     `json:"end"`
	Anchor       time.Time     `json:"rotation_virtual_start"`
	Turn         int           `json:"rotation_turn_length_seconds"`
	Users        []layerUser   `json:"users"`
	Restrictions []restriction `json:"restrictions"`
}

// Participants remain in PagerDuty identity space until the apply planner
// resolves them. SuppressUntil is a rotation-scoped noone override starting
// at the preview's start; moving StartDate instead would restart the cycle.
type rotation struct {
	Name, Layer, Type      string
	SourceKey              string
	ConcurrentEvent        string `json:",omitempty"` // Rotations belonging to one all-members event.
	Length                 int
	StartDate              time.Time
	EndDate, SuppressUntil *time.Time
	Participants           []string
	Restrictions           restrictions
	occurrenceStride       int // Only used when reconstructing assignments from live PagerDuty events.
}

type preview struct {
	ShiftBased bool `json:",omitempty"`
	Window     period
	Coverage   []period `json:",omitempty"` // Final on-call spans for policy planning.
	Rotations  []rotation
	Overrides  []entry // Resolved assignments intersecting the window, including overflow.
	// A clipped render can still have an unambiguous original start in the
	// override list. Use it for review only, never to change precedence.
	V2SourceStart time.Time `json:",omitzero"`
	Scoped        []scopedShift
	LayerUsers    []string // Includes participants hidden by a higher-priority layer.
	Notes         []string
	Timing        timingChanges `json:",omitempty"`
	Problem       string
}

const (
	maxScheduleRotations    = 500
	maxScheduleParticipants = 1000
)

func (p preview) details(zone string) []string {
	var lines []string
	if !p.Window.Start.IsZero() {
		label := "Layer-based (v2)"
		if p.ShiftBased {
			label = "Shift-based (v3)"
		}
		lines = append(lines, fmt.Sprintf("%s preview from %s to %s (UTC, end exclusive).", label, stamp(p.Window.Start), stamp(p.Window.End)))
	}
	if len(p.Timing) > 0 {
		lines = append(lines, "Review the original and proposed times before staging or activation.")
		lines = append(lines, p.Notes...)
	}
	if p.Problem != "" {
		lines = append(lines, "Coverage unverified. "+p.Problem)
	} else if len(p.Timing) > 0 {
		lines = append(lines, "The modeled coverage matches PagerDuty after the listed time changes.")
	} else if p.ShiftBased && len(p.Rotations) == 0 {
		lines = append(lines, emptyShiftPlan)
	} else if p.ShiftBased {
		lines = append(lines, "The modeled JSM rotations and scoped overrides match PagerDuty's computed shift assignments throughout this window.")
	} else {
		lines = append(lines, "The modeled JSM rotations match PagerDuty's base and final responders throughout this window.")
	}
	if len(p.Timing) == 0 {
		lines = append(lines, p.Notes...)
	}
	for _, o := range p.Overrides {
		lines = append(lines, fmt.Sprintf("Whole-schedule override from %s to %s: %s.", stamp(o.Start), stamp(o.End), o.User.ID))
	}
	for _, o := range p.Scoped {
		lines = append(lines, fmt.Sprintf("Override %s on %s from %s to %s: %s.", o.ID, o.Rotation, stamp(o.Start), stamp(o.End), o.User))
	}
	for _, r := range p.Rotations {
		s := fmt.Sprintf("%s uses %s × %d anchored at %s (UTC). Proposed participant order (PagerDuty IDs): %s.", r.Name, r.Type, r.Length, stamp(r.StartDate), strings.Join(r.Participants, ", "))
		if r.EndDate != nil {
			s += " Ends " + stamp(*r.EndDate) + "."
		}
		if r.SuppressUntil != nil {
			s += " Needs a no-one override on this rotation from preview start until " + stamp(*r.SuppressUntil) + "."
		}
		if len(r.Restrictions.Windows) == 0 {
			s += " All week."
		} else {
			s += " On-call windows in " + zone + " local time:"
		}
		for _, w := range r.Restrictions.Windows {
			edge := func(n int) string {
				if r.Restrictions.Daily {
					return slotClock(n)
				}
				day := (time.Monday + time.Weekday(n/slotsPerDay)) % 7
				return day.String() + " " + slotClock(n)
			}
			s += " " + edge(w.From) + "–" + edge(w.To) + "."
		}
		lines = append(lines, s)
	}
	return lines
}

func (p pdSchedule) convert(window period, records []entry) preview {
	result := preview{Window: window}
	loc, err := time.LoadLocation(p.Zone)
	if p.Zone == "" || p.Zone == "Local" || err != nil {
		result.Problem = "Unknown schedule time zone."
		return result
	}
	final, err := p.Final.timeline(window)
	if err != nil {
		result.Problem = "PagerDuty final schedule: " + err.Error()
		return result
	}
	overrides, err := p.Overrides.reconcileOverrides(window, records)
	if err != nil {
		result.Problem = "PagerDuty override layer: " + err.Error()
		return result
	}
	var lanes []timeline
	for _, l := range p.Layers {
		if !l.End.IsZero() && !l.End.After(window.Start) {
			continue
		}
		lane, err := l.timeline(window)
		if err != nil {
			result.Problem = "PagerDuty layer " + l.ID + ": " + err.Error()
			return result
		}
		lanes = append(lanes, lane)
		for _, u := range l.Users {
			result.LayerUsers = append(result.LayerUsers, u.User.ID)
		}
	}
	base := combine(window, lanes, false)
	replayed := combine(window, []timeline{overrides, base}, false)
	if result.Problem = difference("PagerDuty layer replay", window, final, replayed); result.Problem != "" {
		return result
	}
	result.Overrides = make([]entry, 0, len(overrides))
	// Compare only the preview window, but retain the original dates for
	// apply. A shift that spans the horizon must not lose its last day.
	for _, o := range p.Overrides.Entries {
		if o.End.After(window.Start) && o.Start.Before(window.End) {
			result.Overrides = append(result.Overrides, o)
		}
	}
	slices.SortFunc(result.Overrides, func(a, b entry) int { return a.Start.Compare(b.Start) })
	if len(result.Overrides) > 0 && result.Overrides[0].Start.Equal(window.Start) {
		for _, record := range records {
			if record.User != result.Overrides[0].User || record.Start.After(window.Start) || !record.End.After(window.Start) {
				continue
			}
			if !result.V2SourceStart.IsZero() && !record.Start.Equal(result.V2SourceStart) {
				// Several records can explain this winner. Show the rendered edge.
				result.V2SourceStart = time.Time{}
				break
			}
			result.V2SourceStart = record.Start
		}
	}

	result.Rotations, result.Timing, result.Notes, err = planLayerTimes(p.Layers, window, loc)
	if err != nil {
		result.Problem = err.Error()
		return result
	}
	if len(result.Timing) != 0 {
		base, err = result.Timing.layerBase(p.Layers, window, loc)
		if err != nil {
			result.Problem = err.Error()
			return result
		}
		final = combine(window, []timeline{overrides, base}, false)
	}
	result.Problem = result.verify(loc, base, final)
	if result.Problem == "" {
		result.Coverage = (rendered{Entries: p.Final.Entries}).coveredPeriods(map[string]timeline{"": final})
	}
	return result
}

type prepared struct {
	source             layer
	start, end, anchor time.Time
	rotation           rotation
	mask               week
}

func prepare(l layer, window period) (prepared, []string, error) {
	var p prepared
	if !validID(l.ID) || l.Anchor.IsZero() || l.Start.IsZero() || (!l.End.IsZero() && !l.End.After(l.Start)) {
		return p, nil, fmt.Errorf("invalid layer identity, dates or hand-off anchor")
	}
	r := rotation{Layer: l.ID, StartDate: roundDate(l.Anchor)}
	if l.Turn <= 0 || l.Turn%3600 != 0 {
		return p, nil, fmt.Errorf("unsupported turn length of %d seconds", l.Turn)
	}
	switch {
	case l.Turn%604800 == 0:
		r.Type, r.Length = "weekly", l.Turn/604800
	case l.Turn%86400 == 0:
		r.Type, r.Length = "daily", l.Turn/86400
	default:
		r.Type, r.Length = "hourly", l.Turn/3600
	}
	if len(l.Users) == 0 || len(l.Users) > 300 {
		return p, nil, fmt.Errorf("layer needs 1 to 300 participants")
	}
	for _, u := range l.Users {
		if !validID(u.User.ID) {
			return p, nil, fmt.Errorf("missing or invalid participant")
		}
		r.Participants = append(r.Participants, u.User.ID)
	}

	mask, _, err := coverage(l.Restrictions)
	var notes []string
	if err != nil {
		return p, notes, err
	}
	for _, edge := range []struct {
		name string
		t    time.Time
	}{{"start", l.Start}, {"end", l.End}} {
		if !edge.t.IsZero() && (!edge.t.Before(window.Start) || roundDate(edge.t).After(window.Start)) && !edge.t.Equal(roundDate(edge.t)) {
			notes = append(notes, fmt.Sprintf("Rounded %s from %s to %s.", edge.name, stamp(edge.t), stamp(roundDate(edge.t))))
		}
	}
	return prepared{source: l, start: roundDate(l.Start), end: roundDate(l.End), anchor: l.Anchor, rotation: r, mask: mask}, notes, nil
}

type segmentMask struct {
	start, end time.Time
	mask       week
}

func planRotations(layers []layer, window period, loc *time.Location) ([]rotation, []string, error) {
	rotations, _, notes, err := buildRotations(layers, window, loc, false)
	return rotations, notes, err
}

func buildRotations(layers []layer, window period, loc *time.Location, reviewTimes bool) ([]rotation, timingChanges, []string, error) {
	from := window.Start
	// Use source dates for the shape of the current segment. A moving
	// discovery horizon must not turn a daily restriction into four weekdays.
	var first time.Time
	for _, l := range layers {
		for _, t := range []time.Time{roundDate(l.Start), roundDate(l.End)} {
			if t.After(first) && !t.After(from) {
				first = t
			}
		}
	}
	var changes timingChanges
	var active []prepared
	var notes []string
	var points []time.Time
	if !first.IsZero() {
		points = append(points, first)
	}
	for _, l := range layers {
		if !l.End.IsZero() && !l.End.After(from) {
			continue
		}
		p, n, err := prepare(l, window)
		for _, note := range n {
			notes = append(notes, "Layer "+l.ID+": "+note)
		}
		if err != nil {
			return nil, nil, notes, fmt.Errorf("layer %s: %w", l.ID, err)
		}
		active = append(active, p)
		for _, t := range []time.Time{p.start, p.end} {
			if t.After(from) {
				points = append(points, t)
			}
		}
	}
	points = ordered(points)
	segments := make([][]segmentMask, len(active))
	for j, at := range points {
		var end time.Time // An open-ended last segment keeps recurring beyond the preview.
		if j+1 < len(points) {
			end = points[j+1]
		}
		var claimed week
		slots := slotsInSegment(at, end, loc)
		for i, p := range active {
			if at.Before(p.start) || (!p.end.IsZero() && !at.Before(p.end)) {
				continue
			}
			effective, rules, segmentNotes, err := segmentCoverage(p, period{at, end}, window, loc, claimed, slots, active[i+1:], reviewTimes)
			if err != nil {
				return nil, nil, nil, err
			}
			for _, rule := range rules {
				changes.add(rule)
			}
			for _, note := range segmentNotes {
				if !slices.Contains(notes, note) {
					notes = append(notes, note)
				}
			}
			for k, covered := range effective {
				claimed[k] = claimed[k] || covered
			}
			if effective == (week{}) {
				continue
			}
			previous := segments[i]
			if n := len(previous); n > 0 && previous[n-1].end.Equal(at) && previous[n-1].mask == effective {
				previous[n-1].end = end
			} else {
				segments[i] = append(previous, segmentMask{at, end, effective})
			}
		}
	}
	var out []rotation
	participantCount := 0
	for i, spans := range segments {
		p := active[i]
		before := len(out)
		for _, span := range spans {
			chunks, err := span.mask.chunks(slotsInSegment(span.start, span.end, loc))
			if err != nil {
				return nil, nil, notes, fmt.Errorf("layer %s: %w", p.rotation.Layer, err)
			}
			// Discovery advances the beginning of a segment. Its end and
			// layer stay fixed when earlier segments fall out of the window.
			end := "open"
			if !span.end.IsZero() {
				end = stamp(span.end)
			}
			for j, chunk := range chunks {
				r := p.rotation
				r.SourceKey = fmt.Sprintf("rotation/%s/%d/%s", r.Layer, j+1, end)
				r.Name = fmt.Sprintf("Rotation %d (%s)", j+1, r.Layer)
				r.Restrictions = chunk
				r.Participants, err = r.participantsForWindows(loc)
				if err != nil {
					return nil, nil, notes, err
				}
				if !span.end.IsZero() {
					r.EndDate = &span.end
					r.Name += " until " + end
				}
				if span.start.After(from) && span.start.After(r.StartDate) {
					r.SuppressUntil = &span.start
				}
				participantCount += len(r.Participants)
				if len(out) >= maxScheduleRotations || participantCount > maxScheduleParticipants {
					return nil, nil, notes, fmt.Errorf("conversion exceeds the JSM schedule limit of 500 rotations or 1000 participants")
				}
				out = append(out, r)
			}
		}
		// Even an anchor before discovery sets the phase of every future hand-off.
		if len(out) > before && !p.anchor.Equal(p.rotation.StartDate) {
			notes = append(notes, fmt.Sprintf("Layer %s: Rounded anchor from %s to %s.", p.rotation.Layer, stamp(p.anchor), stamp(p.rotation.StartDate)))
		}
	}
	return out, changes, notes, nil
}

func civil(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// JSM needs every participant turn, including noone padding between occurrences.
func (r rotation) render(loc *time.Location, window period) timeline {
	return r.renderTurns(loc, window, 1)
}

// Only real occurrences can be filled by a scoped override. Keep empty
// members on those turns while skipping the padding between them.
func (r rotation) assignments(loc *time.Location, window period) timeline {
	return r.renderTurns(loc, window, r.occurrenceStride)
}

// All JSM hand-offs follow the schedule's local clock. Visit both occurrences
// of a repeated local hour and count turns from the original rotation anchor.
func (r rotation) renderTurns(loc *time.Location, window period, stride int) timeline {
	start, end := window.Start, window.End
	if r.StartDate.After(start) {
		start = r.StartDate
	}
	if r.SuppressUntil != nil && r.SuppressUntil.After(start) {
		start = *r.SuppressUntil
	}
	if r.EndDate != nil && r.EndDate.Before(end) {
		end = *r.EndDate
	}
	turn := int64(r.turnSeconds())
	anchor := civil(r.StartDate.In(loc)).Unix()
	cycle := r.turnCycle(loc)
	var out timeline
	for t := start; t.Before(end); {
		local := t.In(loc)
		elapsed := civil(local).Unix() - anchor
		// Floor division also covers an anchor in the first occurrence of a folded hour.
		n, rem := elapsed/turn, elapsed%turn
		if rem < 0 {
			n--
			rem += turn
		}
		next := nextSlot(local)
		if end.Before(next) {
			next = end
		}
		// Only construct a timestamp if the turn ends before the next grid edge.
		if turn-rem <= 1800 {
			if handoff := time.Unix(t.Unix()+turn-rem, 0); handoff.Before(next) {
				next = handoff
			}
		}
		if r.Restrictions.active(local) {
			size := int64(len(r.Participants))
			index := (cycle.participantTurn(n)%size + size) % size
			if stride <= 1 || index%int64(stride) == 0 {
				out.add(period{t, next}, r.Participants[index])
			}
		}
		t = next
	}
	return out
}

func (p preview) verify(loc *time.Location, base, final timeline) string {
	window := p.Window
	overrides, err := (rendered{Entries: p.Overrides}).timeline(window)
	if err != nil {
		return "Converted overrides: " + err.Error()
	}
	var lanes []timeline
	for _, r := range p.Rotations {
		lanes = append(lanes, r.render(loc, window))
	}
	got := combine(window, lanes, true)
	baseDiff := difference("Converted base", window, base, got)
	unionWithOverrides := combine(window, []timeline{overrides, got}, false)
	finalDiff := difference("Converted final", window, final, unionWithOverrides)
	var problems []string
	for _, diff := range []string{baseDiff, finalDiff} {
		if diff != "" {
			problems = append(problems, diff)
		}
	}
	return strings.Join(problems, " ")
}
