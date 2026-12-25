package schedules

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// Defer only new assignments. An existing alias must still be verified, and
// if it has started, it is unsafe to enable the schedule under it.
func deferOngoing(group []review.Item, asOf time.Time) ([]review.Item, []review.Item, error) {
	stagedItems := group[:0]
	var pending []review.Item
	deferred := map[string]bool{}
	expired := map[string]bool{}
	var suppressUntil time.Time
	for _, child := range group {
		child.DependsOn = slices.DeleteFunc(child.DependsOn, func(k string) bool { return expired[k] })
		if child.Action == review.Create && child.PagerDuty.Type == overrideKind {
			p, err := decode(child)
			if err != nil {
				return nil, nil, err
			}
			o := p.Override
			if !asOf.Before(o.End) {
				expired[child.Key] = true
				continue
			}
			// JSM gives the most recent write precedence. Keep every overlapping
			// whole-schedule override behind the generated exclusion, even if
			// it starts later. Adjacent intervals can still be staged.
			delayed := o.RotationKey == "" && o.Start.Before(suppressUntil)
			if !o.Start.After(asOf) || delayed {
				if o.Start.IsZero() && o.End.After(suppressUntil) {
					suppressUntil = o.End
				}
				if o.Start.After(asOf) {
					child.Summary = "Defer until after the generated exclusion. " + child.Summary
				} else {
					child.Summary = "Ongoing override. " + o.describe("Estimated JSM start after enable", asOf)
				}
				child.Summary += " Keep routing on PagerDuty. Dependent policies require a verified handoff and a fresh plan."
				pending = append(pending, child)
				deferred[child.Key] = true
				continue
			}
		}
		// Staging must not depend on a write reserved for cutover.
		child.DependsOn = slices.DeleteFunc(child.DependsOn, func(k string) bool { return deferred[k] })
		stagedItems = append(stagedItems, child)
	}
	return stagedItems, pending, nil
}

func (o assignment) describe(label string, start time.Time) string {
	scope, user := o.RotationKey, o.User
	if scope == "" {
		scope = "whole schedule"
	}
	if user == "" || user == noOne {
		user = "no one"
	}
	source := "Generated exclusion"
	if !o.SourceStart.IsZero() {
		source = "PagerDuty start " + stamp(o.SourceStart)
	} else if !o.Start.IsZero() {
		source = "PagerDuty rendered start " + stamp(o.Start)
	}
	return fmt.Sprintf("%s for %s (%s). %s %s. End unchanged at %s. Earlier history omitted.", source, user, scope, label, stamp(start), stamp(o.End))
}

type remainder struct {
	Key   string
	Scope string // JSM rotation ID, or empty for a whole-schedule override.
	assignment
}

// Only project onto an unchanged part of the staged base. A different
// responder even inside the pending window is evidence of unrelated drift.
func (c *timelineCheck) project(id string, w period, base, final timeline) (timeline, error) {
	result := final
	var suppressed period
	for _, o := range c.Pending {
		if o.Scope != "" && o.Scope != id {
			continue
		}
		// During live verification, the only intentional omission is the
		// time before this particular write. Check earlier lanes throughout.
		if c.writtenAt != nil {
			at, written := c.writtenAt[o.Key]
			if !written {
				continue
			}
			if o.Scope == id {
				suppressed = period{at, o.End}
			}
			o.End = at
		}
		span, ok := intersect(period{o.Start, o.End}, w)
		if !ok {
			continue
		}
		expected := base.within(span)
		// In v2 we write the generated exclusion before the schedule-wide
		// override. During that gap the excluded rotation must be empty.
		if o.Scope == "" {
			if gap, ok := intersect(span, suppressed); ok {
				expected = append(base.within(period{span.Start, gap.Start}), base.within(period{gap.End, span.End})...)
			}
		}
		if diff := difference("Final timeline before override "+o.Key, span, expected, final.within(span)); diff != "" {
			return nil, &timelineDifference{diff}
		}
		next := result.within(period{w.Start, span.Start})
		if o.User != "" && o.User != noOne {
			next.add(span, o.User)
		}
		result = append(next, result.within(period{span.End, w.End})...)
	}
	return result, nil
}

func (c *timelineCheck) prepareHandoff(group, pending []review.Item, deps map[string]bool) (string, error) {
	rotations := map[string]string{}
	for _, child := range group {
		if child.JSM.Type == rotationKind {
			rotations[child.Key] = child.JSM.ID
		}
	}
	scoped := map[string]bool{}
	var wholeEnd time.Time
	for _, child := range pending {
		p, err := decode(child)
		if err != nil {
			return "", err
		}
		o := *p.Override
		id := rotations[o.RotationKey]
		if o.RotationKey == "" {
			if o.Start.Before(wholeEnd) {
				return "The reviewed whole-schedule overrides overlap. Refresh PagerDuty and plan again.", nil
			}
			wholeEnd = o.End
		} else if scoped[id] || id == "" {
			return "Cannot identify a unique rotation for ongoing override " + child.Key + ". Check the staged schedule.", nil
		}
		scoped[id] = true
		c.Pending = append(c.Pending, remainder{Key: child.Key, Scope: id, assignment: o})
		if o.End.After(c.Until) {
			c.Until = o.End
		}
		for _, dep := range child.DependsOn {
			deps[dep] = true
		}
	}
	for _, child := range pending {
		delete(deps, child.Key)
	}
	return "", nil
}

// An enable receipt is deliberately separate from an activation receipt.
// No policy may use this schedule just because the PATCH succeeded.
func (d destination) planHandoff(group, pending []review.Item, check timelineCheck, deps map[string]bool, parent review.Ref) ([]review.Item, string, error) {
	enable := scheduleKey(d.Source) + "/enable"
	deps[enable] = true
	d.Active = true
	for _, child := range pending {
		p, err := decode(child)
		if err != nil {
			return nil, "", err
		}
		p.Active = true
		child.Payload, err = json.Marshal(p)
		if err != nil {
			return nil, "", err
		}
		child.DependsOn = append(child.DependsOn, enable)
		child.Summary = "Create after enable. " + child.Summary
		group = append(group, child)
		deps[child.Key] = true
		check.Expires[child.Key] = p.Override.End
	}
	key := scheduleKey(d.Source) + "/verify-handoff"
	body, err := json.Marshal(proposal{destination: d, Timeline: &check})
	if err != nil {
		return nil, "", err
	}
	item := review.Item{
		Key: key, Action: review.Verify, DependsOn: slices.Sorted(maps.Keys(deps)),
		Summary:   "Compare live base and final coverage after writing the overrides for " + d.Name + ". Keep routing on PagerDuty until verification succeeds.",
		PagerDuty: sourceRef(key, timelineKind), JSM: &parent, Payload: body,
	}
	return append(group, item), "", nil
}

func (s Step) listAliases(ctx context.Context, path string, p proposal, deps run.Results) (map[string]overrideBody, error) {
	list, err := ops.List[overrideBody](ctx, s.Ops, ops.ListRequest{Path: path + "/overrides"})
	if err != nil {
		return nil, fmt.Errorf("cannot check JSM overrides: %w", err)
	}
	now := s.clock()
	expected := map[string]time.Time{}
	for key, end := range p.Timeline.Expires {
		if ref := deps[key].JSM; ref != nil && end.After(now) {
			expected[ref.ID] = end
		}
	}
	aliases := map[string]overrideBody{}
	for _, o := range list {
		if !validID(o.Alias) || o.Start.IsZero() || !o.Start.Before(o.End) {
			return nil, &timelineDifference{fmt.Sprintf("invalid JSM override %q. Check its dates and refresh JSM", o.Alias)}
		}
		if _, duplicate := aliases[o.Alias]; duplicate {
			return nil, &timelineDifference{fmt.Sprintf("duplicate JSM override %s. Refresh JSM and plan again", o.Alias)}
		}
		aliases[o.Alias] = o
		if !now.Before(o.End) {
			continue
		}
		stagedOverride, reviewed := p.Timeline.StagedOverrides[o.Alias]
		start := stagedOverride.Start
		if !p.Active && (!now.Before(o.Start) || reviewed && !now.Before(start)) {
			return nil, &timelineDifference{fmt.Sprintf("JSM override %s is already running. Leave it in place. Wait until %s, then refresh both sides and plan again", o.Alias, stamp(o.End))}
		}
		// A fresh source read clips an ongoing override to the new window.
		// Its recorded JSM start can be earlier. The two JSM reads still
		// have to agree exactly, even for an interval already in progress.
		ongoing := p.Active && len(p.Timeline.Pending) == 0 && !start.After(p.Window.Start) && !o.Start.After(p.Window.Start)
		if !expected[o.Alias].Equal(o.End) || reviewed && !ongoing && !start.Equal(o.Start) {
			return nil, &timelineDifference{fmt.Sprintf("unexpected or changed JSM override %s. Refresh JSM and plan again", o.Alias)}
		}
		delete(expected, o.Alias)
	}
	if len(expected) > 0 {
		return nil, &timelineDifference{fmt.Sprintf("Missing staged JSM overrides %v. Check the recorded aliases in JSM.", slices.Sorted(maps.Keys(expected)))}
	}
	return aliases, nil
}

func (s Step) checkAliases(ctx context.Context, path string, p proposal, deps run.Results) (map[string]overrideBody, error) {
	aliases, err := s.listAliases(ctx, path, p, deps)
	if err != nil {
		return nil, err
	}
	now := s.clock()
	for _, alias := range slices.Sorted(maps.Keys(p.Timeline.StagedOverrides)) {
		o := p.Timeline.StagedOverrides[alias]
		if !now.Before(o.End) {
			continue
		}
		var detail overrideBody
		if err := s.Ops.Get(ctx, path+"/overrides/"+alias, nil, &detail); err != nil {
			return nil, fmt.Errorf("cannot read staged override %s: %w", alias, err)
		}
		want := o.body(deps, o.Start)
		listed := aliases[alias]
		if detail.Alias != alias || !detail.Start.Equal(listed.Start) || !detail.End.Equal(o.End) {
			return nil, &timelineDifference{fmt.Sprintf("JSM override %s expected from %s to %s, got %s from %s to %s.", alias, stamp(listed.Start), stamp(o.End), detail.Alias, stamp(detail.Start), stamp(detail.End))}
		}
		if !detail.matches(want, now) || !listed.matches(want, now) {
			return nil, &timelineDifference{fmt.Sprintf("JSM override %s differs from the reviewed responder, scope or interval.", alias)}
		}
	}
	return aliases, nil
}

// Anchor the live comparison at the first written remainder. A slow read
// must not move the check past a truncated or missing override.
func (s Step) handoffStart(ctx context.Context, path string, p proposal, deps run.Results, now time.Time) (time.Time, error) {
	aliases, err := s.checkAliases(ctx, path, p, deps)
	if err != nil {
		return time.Time{}, err
	}
	start := now
	p.Timeline.writtenAt = map[string]time.Time{}
	for _, o := range p.Timeline.Pending {
		ref := deps[o.Key].JSM
		if ref == nil && !o.End.After(now) {
			continue
		}
		if ref == nil || ref.Type != overrideKind || !validID(ref.ID) {
			return time.Time{}, &timelineDifference{fmt.Sprintf("missing receipt for override %s", o.Key)}
		}
		var got overrideBody
		if err := s.Ops.Get(ctx, path+"/overrides/"+ref.ID, nil, &got); err != nil {
			return time.Time{}, fmt.Errorf("cannot read JSM override %s: %w", ref.ID, err)
		}
		// The inventory check already requires every unexpired alias. JSM may
		// omit an ended override, but its detail still anchors the history check.
		listed, present := aliases[ref.ID]
		if got.Alias != ref.ID || got.Start.Before(p.Window.Start) || got.Start.Before(o.Start) || (got.Start.After(now) && !got.Start.Equal(o.Start)) || !got.matches(o.body(deps, now), now) ||
			present && (!listed.Start.Equal(got.Start) || !listed.matches(got, now)) ||
			o.Scope != "" && (len(got.RotationIDs) != 1 || got.RotationIDs[0] != o.Scope) {
			return time.Time{}, &timelineDifference{fmt.Sprintf("JSM override %s differs from the reviewed remainder. Keep routing on PagerDuty", ref.ID)}
		}
		if got.Start.Before(start) {
			start = got.Start
		}
		p.Timeline.writtenAt[o.Key] = got.Start
	}
	return start, nil
}
