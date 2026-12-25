package schedules

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// v2 has one precedence-resolved lane. v3 retains each source rotation or
// custom shift so two simultaneous shifts of the same person cannot mask drift.
type coverageLayers struct {
	base, final  map[string]timeline
	original     rendered
	lastShiftEnd time.Time // Only set for a v3 schedule with exclusively finite shifts.
}

func (s Step) sourceTimelines(ctx context.Context, p proposal, w period, loc *time.Location) (coverageLayers, error) {
	var out coverageLayers
	api := layerAPI
	// Read enclosing whole seconds from PagerDuty, then clip to the exact
	// comparison interval, including subsecond assignments at either edge.
	sourceWindow := p.Timeline.Timing.sourceWindow(w)
	until := ceilSecond(w.End)
	query := url.Values{"since": {stamp(sourceWindow.Start.Truncate(time.Second))}, "until": {stamp(until)}, "overflow": {"true"}, "time_zone": {p.Zone}}
	if p.Model == "v3" {
		api = shiftAPI
		query.Set("include[]", "final_schedule")
	}
	path := api.path + "/" + p.Source
	render := renderQuery(query, w.End)
	src, err := s.scheduleDetail(ctx, path, render)
	if err != nil {
		return out, err
	}
	item, err := src.inventory(p.Source, api)
	if err != nil {
		return out, err
	}
	if item.Zone != p.Zone {
		return out, &timelineDifference{"The PagerDuty schedule time zone changed since planning. Refresh PagerDuty and plan again."}
	}
	owner, reason := sourceOwner(p.Source, src.Teams, p.Timeline.OwnerChoice)
	if reason != "" {
		return out, &timelineDifference{"Cannot verify the approved schedule owner. " + reason}
	}
	approvedOwner := strings.TrimSuffix(strings.TrimPrefix(p.OwnerKey, "teams/"), "/operations")
	if owner != approvedOwner {
		return out, &timelineDifference{"The live PagerDuty team assignment no longer matches the approved schedule owner. Review the team mapping and plan again."}
	}
	if p.Model == "v2" {
		rotations, changes, _, err := planLayerTimes(src.Layers, sourceWindow, loc)
		if err != nil {
			return out, err
		}
		if !changes.approvedBy(p.Timeline.Timing) {
			return out, &timelineDifference{"The live schedule requires an unreviewed time change. Refresh the plan."}
		}
		if err := checkLiveCycles(rotations, w, loc); err != nil {
			return out, err
		}
		var lanes []timeline
		for _, l := range src.Layers {
			if !l.End.IsZero() && !l.End.After(w.Start) {
				continue
			}
			lane, err := l.timeline(w)
			if err != nil {
				return out, err
			}
			lanes = append(lanes, lane)
		}
		final, err := src.Final.timeline(w)
		if err != nil {
			return out, err
		}
		records, err := s.readV2Overrides(ctx, path, query)
		if err != nil {
			return out, err
		}
		const retry = " Run the check again. If it repeats, refresh PagerDuty and plan again."
		// Discovery extends the plan through crossing overrides. A new tail
		// beyond the requested whole second has no verified JSM handoff.
		if crossing := lastCrossingOverride(w, records); crossing.End.After(until) {
			return out, inconclusive(fmt.Sprintf("The PagerDuty override for %s ends at %s, beyond the verification window.%s", crossing.User.ID, stamp(crossing.End), retry))
		}
		src.Overrides.trimOverrideLookahead(w.End)
		overrides, err := src.Overrides.reconcileOverrides(w, records)
		if err != nil {
			return out, inconclusive("PagerDuty override layer: " + err.Error() + "." + retry)
		}
		base := combine(w, lanes, false)
		if diff := difference("PagerDuty layer replay", w, final, combine(w, []timeline{overrides, base}, false)); diff != "" {
			return out, inconclusive(diff + retry)
		}
		if len(changes) != 0 {
			base, err = changes.layerBase(src.Layers, w, loc)
			if err != nil {
				return out, err
			}
			final = combine(w, []timeline{overrides, base}, false)
		}
		return coverageLayers{original: rendered{Entries: src.Final.Entries}, base: map[string]timeline{"": base}, final: map[string]timeline{"": final}}, nil
	}
	render.Del("include[]")
	if err := s.readCustomShifts(ctx, path, render, &src); err != nil {
		return out, err
	}
	// PagerDuty publishes computed assignments after overrides. Its events
	// and custom shifts give the base before those assignments were replaced.
	livePreview := preview{Window: sourceWindow}
	rotations, _, err := livePreview.shiftRotations(src, loc)
	if err != nil {
		return out, err
	}
	livePreview.Window = w
	if !livePreview.Timing.approvedBy(p.Timeline.Timing) {
		return out, &timelineDifference{"The live schedule requires an unreviewed time change. Refresh the plan."}
	}
	if len(rotations) == 0 {
		return out, &timelineDifference{emptyShiftPlan}
	}
	if err := checkLiveCycles(rotations, w, loc); err != nil {
		return out, err
	}
	livePreview.Rotations = rotations
	base := make([]timeline, len(rotations))
	allFinite := true
	for i, r := range rotations {
		allFinite = allFinite && r.EndDate != nil
		base[i] = r.assignments(loc, w)
	}
	out.base, err = livePreview.rotationCoverage(base)
	if err != nil {
		return out, err
	}
	// A member-scoped override can fill an empty shift. Keep its end for
	// expiry even when the combined base has no on-call responder.
	if allFinite {
		out.lastShiftEnd = w.Start
		for _, lane := range base {
			if len(lane) != 0 && lane[len(lane)-1].End.After(out.lastShiftEnd) {
				out.lastShiftEnd = lane[len(lane)-1].End
			}
		}
	}
	var overrides []shiftOverride
	concurrent := slices.ContainsFunc(rotations, func(r rotation) bool { return r.ConcurrentEvent != "" })
	if concurrent || len(livePreview.Timing) > 0 {
		overrides, err = s.shiftOverrides(ctx, path, render)
		if err != nil {
			return out, err
		}
	}
	out.original.Assignments = src.Final.Assignments
	out.final, err = livePreview.computedTimelines(src.Final.Assignments, overrides, loc)
	if err != nil || !concurrent {
		return out, err
	}
	// The combined responder set alone cannot detect two member-scoped
	// rotations swapping assignments. Also compare each checked copy.
	masks, err := livePreview.shiftMasks(overrides, base, loc)
	if err != nil {
		return out, err
	}
	for i, r := range rotations {
		if r.ConcurrentEvent == "" {
			continue
		}
		final := combine(w, []timeline{masks[i], base[i]}, false)
		if err := normalizeShifts(final, r.SourceKey); err != nil {
			return out, err
		}
		if err := normalizeShifts(base[i], r.SourceKey); err != nil {
			return out, err
		}
		out.base[r.SourceKey], out.final[r.SourceKey] = base[i], final
	}
	return out, nil
}

// The source query was bounded by the approved plan. If a live edit moved
// a handoff beyond that window, those returned intervals cannot prove a match.
func checkLiveCycles(rotations []rotation, w period, loc *time.Location) error {
	for i := range rotations {
		r := checkRotation(&rotations[i], loc)
		if r.cycleEnd(w.Start, loc).After(w.End) {
			return &timelineDifference{"The live PagerDuty rotation cycle for " + rotations[i].SourceKey + " extends beyond the verified window. Refresh both sides and plan again."}
		}
	}
	return nil
}

func (t timeline) within(w period) timeline {
	var result timeline
	for _, x := range t {
		if span, ok := intersect(x.period, w); ok {
			result.add(span, x.who)
		}
	}
	return result
}

func intersect(a, b period) (period, bool) {
	if a.Start.Before(b.Start) {
		a.Start = b.Start
	}
	if a.End.After(b.End) {
		a.End = b.End
	}
	return a, a.Start.Before(a.End)
}

type timelinePage struct {
	Start time.Time     `json:"startDate"`
	End   time.Time     `json:"endDate"`
	Base  timelineLayer `json:"baseTimeline"`
	Final timelineLayer `json:"finalTimeline"`
}
type timelineResponder struct {
	Type, ID string
	Deleted  bool
}

type timelineLayer struct {
	historyThrough time.Time // Only the first final page of a confirmed handoff.
	Rotations      []struct {
		ID      string
		Deleted bool
		Periods []struct {
			Start     time.Time `json:"startDate"`
			End       time.Time `json:"endDate"`
			Type      string
			Responder timelineResponder
			Flattened []timelineResponder `json:"flattenedResponders"`
		}
	}
}

type timelineDifference struct{ reason string }

func (d *timelineDifference) Error() string { return d.reason }

// An inconsistent source read or incomplete page still blocks a new write.
// After a write it calls for a fresh read, not a finding of responder drift.
type inconclusiveTimeline struct{ *timelineDifference }

func (d *inconclusiveTimeline) Unwrap() error { return d.timelineDifference }

func inconclusive(reason string) error {
	return &inconclusiveTimeline{&timelineDifference{reason}}
}

const maxVerificationDuration = 730 * 24 * time.Hour

func ceilSecond(t time.Time) time.Time {
	at := t.Truncate(time.Second)
	if at.Before(t) {
		return at.Add(time.Second)
	}
	return at
}

func monthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
}

// JSM serves complete calendar months, even for a partial last month.
func withinVerificationLimit(start, end time.Time, loc *time.Location) bool {
	pageEnd := monthStart(end.In(loc))
	if pageEnd.Before(end) {
		pageEnd = pageEnd.AddDate(0, 1, 0)
	}
	return !pageEnd.After(start.Add(maxVerificationDuration))
}

func (p proposal) verificationWindow(start time.Time, loc *time.Location) (period, error) {
	if start.Before(p.Window.Start) {
		return period{}, &timelineDifference{"The reviewed schedule window has not started. Verify the workspace clock and refresh the plan."}
	}
	if !start.Before(p.Window.End) {
		return period{}, &timelineDifference{"The reviewed schedule window has expired. Refresh both sides and plan again."}
	}
	end := start.In(loc).AddDate(1, 0, 0)
	if p.Timeline.Until.After(end) {
		end = p.Timeline.Until
	}
	for _, r := range p.Timeline.Rotations {
		if until := r.cycleEnd(start, loc); until.After(end) {
			end = until
		}
	}
	if !withinVerificationLimit(start, end, loc) {
		return period{}, &timelineDifference{"The last required JSM timeline page ends more than 730 days ahead. Review coverage manually before activation."}
	}
	return period{start.UTC(), end.UTC()}, nil
}

func (s Step) readTimelinePage(ctx context.Context, path string, start time.Time, months int) (timelinePage, error) {
	var page timelinePage
	query := url.Values{"expand": {"base"}, "date": {stamp(start)}, "interval": {strconv.Itoa(months)}, "intervalUnit": {"months"}}
	if err := s.Ops.Get(ctx, path+"/timeline", query, &page); err != nil {
		return page, fmt.Errorf("cannot verify staged timelines: %w", err)
	}
	if !page.Start.Equal(start) || !page.End.Equal(start.AddDate(0, months, 0)) {
		return page, inconclusive("JSM returned an incomplete or misaligned timeline window.")
	}
	return page, nil
}

type verifiedTimelines struct {
	period
	lastShiftEnd    time.Time
	lastCoverageEnd time.Time
}

func (s Step) verifyTimelines(ctx context.Context, path string, p proposal, accounts map[string]string, now time.Time, loc *time.Location) (verifiedTimelines, error) {
	if _, err := p.verificationWindow(now, loc); err != nil {
		return verifiedTimelines{}, err
	}
	// A disabled schedule's final layer begins at the service clock during the
	// first read. Start at receipt, independently of who the response says is
	// on call. A gap even immediately after receipt must still block cutover.
	page, err := s.readTimelinePage(ctx, path, monthStart(now.In(loc)), 6)
	if err != nil {
		return verifiedTimelines{}, err
	}
	start := s.clock()
	if start.Before(now) || !start.Before(page.End) {
		return verifiedTimelines{}, inconclusive("The verification clock moved outside the requested timeline. Check the clock and retry.")
	}
	if p.Active && (p.Timeline.transition || len(p.Timeline.writtenAt) > 0) {
		// JSM marks the time between the confirmed write and this read as
		// historical. It must still account for every responder, including
		// unaffected rotations. Allow subsecond skew in the service clock's
		// history label without shifting or dropping any coverage boundary.
		page.Final.historyThrough = start.Add(time.Second)
		start = now
	}
	w, err := p.verificationWindow(start, loc)
	if err != nil {
		return verifiedTimelines{}, err
	}
	want, err := s.sourceTimelines(ctx, p, w, loc)
	if err != nil {
		return verifiedTimelines{}, fmt.Errorf("cannot verify PagerDuty timelines: %w", err)
	}
	verified := verifiedTimelines{period: w, lastShiftEnd: want.lastShiftEnd}
	if p.Active {
		current := want.original.coveredPeriods(want.final)
		// An override can staff an empty turn or remove the last person.
		if len(current) > 0 {
			verified.lastCoverageEnd = current[len(current)-1].End
		}
		// Matching live timelines can still have lost coverage since planning.
		// A delayed fallback may depend on every reviewed interval.
		for _, span := range p.Timeline.Coverage {
			if remaining, ok := intersect(span, w); ok && !containsPeriod(current, remaining) {
				return verifiedTimelines{}, &timelineDifference{"The active schedule lost reviewed coverage. Refresh both sides and plan again."}
			}
		}
	}
	for {
		window, _ := intersect(w, period{page.Start, page.End})
		if err := page.compare(p, accounts, want, window, loc); err != nil {
			return verifiedTimelines{}, err
		}
		if !page.End.Before(w.End) {
			return verified, nil
		}
		next := page.End.In(loc)
		months := 1
		for months < 6 && next.AddDate(0, months, 0).Before(w.End) {
			months++
		}
		page, err = s.readTimelinePage(ctx, path, next, months)
		if err != nil {
			return verifiedTimelines{}, err
		}
	}
}

func (page timelinePage) compare(p proposal, accounts map[string]string, want coverageLayers, window period, loc *time.Location) error {
	rawBase := map[string]timeline{}
	for _, layer := range []struct {
		name     string
		data     timelineLayer
		expected map[string]timeline
	}{
		{"Base", page.Base, want.base}, {"Final", page.Final, want.final},
	} {
		actual, err := layer.data.lanes(p, accounts, window, loc, layer.name == "Base", rawBase)
		if err != nil {
			return err
		}
		keys := map[string]bool{}
		for key := range actual {
			keys[key] = true
		}
		for key := range layer.expected {
			keys[key] = true
		}
		for _, key := range slices.Sorted(maps.Keys(keys)) {
			expected := layer.expected[key].within(window)
			label := layer.name + " timeline"
			if key != "" {
				label += " for " + key
			}
			if diff := difference(label, window, expected, actual[key]); diff != "" {
				if p.Timeline.transition && !layer.data.historyThrough.IsZero() && expected.at(window.Start) != "" && actual[key].at(window.Start) == "" {
					diff += " Check the workstation clock and the first JSM period. Coverage must match from the start of the check."
				}
				return &timelineDifference{diff}
			}
		}
	}
	return nil
}

func (layer timelineLayer) lanes(p proposal, accounts map[string]string, w period, loc *time.Location, base bool, rawBase map[string]timeline) (map[string]timeline, error) {
	if layer.Rotations == nil {
		return nil, &timelineDifference{"JSM omitted the requested timeline rotations."}
	}
	seen := map[string]bool{}
	groups := map[string][]timeline{}
	for _, r := range layer.Rotations {
		if r.Deleted {
			continue
		}
		info, ok := p.Timeline.Rotations[r.ID]
		if !ok || seen[r.ID] {
			return nil, &timelineDifference{"JSM returned an unrecognized or duplicate rotation."}
		}
		seen[r.ID] = true
		key := ""
		if p.Model == "v3" {
			key = info.Source
		}
		var lane timeline
		for _, v := range r.Periods {
			if v.Type == "historical" && layer.historyThrough.IsZero() {
				continue
			}
			if v.Start.IsZero() || !v.Start.Before(v.End) {
				return nil, &timelineDifference{"JSM returned a period with invalid dates."}
			}
			span, ok := intersect(period{v.Start, v.End}, w)
			if !ok {
				continue
			}
			switch v.Type {
			case "base", "override", "forwarding":
			case "historical":
				if v.End.After(layer.historyThrough) {
					return nil, inconclusive("JSM returned historical coverage beyond the timeline read. Check the local clock.")
				}
			default:
				return nil, &timelineDifference{"JSM returned an unknown period type."}
			}
			who := accounts[v.Responder.ID]
			switch {
			case v.Responder.Type == "noone" && v.Responder.ID == "":
				who = ""
			case v.Responder.Type != "user" || v.Responder.Deleted || who == "":
				return nil, &timelineDifference{fmt.Sprintf("JSM returned an unmapped or unsupported responder from %s to %s.", stamp(span.Start), stamp(span.End))}
			}
			// Future periods for direct users normally omit flattenedResponders.
			// If supplied, reject an expansion that disagrees with that user.
			for _, resolved := range v.Flattened {
				if resolved != v.Responder {
					return nil, &timelineDifference{fmt.Sprintf("JSM returned different expanded responders from %s to %s.", stamp(span.Start), stamp(span.End))}
				}
			}
			lane = append(lane, interval{span, who})
		}
		slices.SortFunc(lane, func(a, b interval) int { return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End)) })
		for j := 1; j < len(lane); j++ {
			if lane[j].Start.Before(lane[j-1].End) {
				return nil, &timelineDifference{"JSM returned overlapping periods within one rotation."}
			}
		}
		if len(p.Timeline.Pending) > 0 && (!p.Active || p.Timeline.writtenAt != nil) {
			if base {
				rawBase[r.ID] = lane
			} else {
				var err error
				lane, err = p.Timeline.project(r.ID, w, rawBase[r.ID], lane)
				if err != nil {
					return nil, err
				}
			}
		}
		if base && info.Masked != nil && info.Masked.SuppressUntil.After(w.Start) {
			r := *info.Masked
			maskEnd := *r.SuppressUntil
			if maskEnd.After(w.End) {
				maskEnd = w.End
			}
			mask := period{w.Start, maskEnd}
			r.SuppressUntil = nil
			expected := r.render(loc, mask)
			for i := range expected {
				if expected[i].who == noOne {
					expected[i].who = ""
				}
			}
			if diff := difference("Base timeline before the effective start of "+info.Source, mask, expected, lane.within(mask)); diff != "" {
				return nil, &timelineDifference{diff}
			}
			lane = lane.within(period{maskEnd, w.End})
		}
		groups[key] = append(groups[key], lane)
		if info.MemberSource != "" {
			groups[info.MemberSource] = append(groups[info.MemberSource], lane)
		}
	}
	if len(seen) != len(p.Timeline.Rotations) {
		return nil, &timelineDifference{"JSM omitted a staged rotation from the requested timeline."}
	}
	result := map[string]timeline{}
	for key, lanes := range groups {
		result[key] = combine(w, lanes, true)
	}
	return result, nil
}
