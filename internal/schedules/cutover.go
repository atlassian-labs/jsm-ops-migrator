package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

const timelineKind = "schedule_timeline"

// Older plans do not bind the child definitions needed after enable.
const timelineCheckVersion = 6

// The approved plan identifies which staged rotations belong to each source.
// Live responder intervals are read again on every verification or activation.
type timelineCheck struct {
	Version int
	// Older policy checks did not carry the full rotation and alias definitions.
	RecheckChildren bool          `json:",omitempty"`
	Coverage        []period      `json:",omitempty"`
	Timing          timingChanges `json:",omitempty"`
	OwnerChoice     string        `json:",omitempty"`
	Rotations       map[string]checkedRotation
	Expires         map[string]time.Time
	StagedOverrides map[string]assignment `json:",omitempty"`
	// Preserve write order, including multiple v2 winners after a mask.
	Pending []remainder `json:",omitempty"`
	Until   time.Time
	// Populated only by live alias readback, never by the approved plan.
	writtenAt  map[string]time.Time
	transition bool
}

type checkedRotation struct {
	Reviewed     *rotation  `json:",omitempty"`
	Retained     *time.Time `json:",omitempty"`
	MemberSource string     `json:",omitempty"` // Receipt of a single all-members rotation copy.
	Source       string
	Begins       time.Time
	End          *time.Time `json:",omitempty"`
	CycleSeconds int64
	// A suppression must have a receipt or a reviewed pending write.
	Masked *rotation `json:",omitempty"`
}

func checkRotation(r *rotation, loc *time.Location) checkedRotation {
	c := checkedRotation{Source: r.Layer, Begins: r.StartDate, End: r.EndDate}
	if r.ConcurrentEvent != "" {
		c.MemberSource = r.SourceKey
	}
	if r.SuppressUntil != nil {
		c.Masked = r
		if r.SuppressUntil.After(c.Begins) {
			c.Begins = *r.SuppressUntil
		}
	}
	turns := len(r.Participants)
	if cycle := r.turnCycle(loc); cycle != nil {
		turns = (len(cycle) - 1) * (turns / gcd(turns, cycle[len(cycle)-1]))
	}
	// Three years exceeds the API horizon. Saturate before multiplying
	// so an unrepresentably long cycle can only lead to manual review.
	const limit int64 = 3 * 366 * 86400
	c.CycleSeconds = limit
	if seconds := int64(r.turnSeconds()); turns > 0 && seconds > 0 && seconds <= limit/int64(turns) {
		duration := seconds * int64(turns)
		if len(r.Restrictions.Windows) != 0 {
			// Both the responder order and the wall-clock restriction must repeat.
			period := r.Restrictions.periodSeconds()
			factor := int64(period / gcd(period, int(duration)))
			if duration > limit/factor {
				return c
			}
			duration *= factor
		}
		c.CycleSeconds = duration
	}
	return c
}

func (c checkedRotation) cycleEnd(start time.Time, loc *time.Location) time.Time {
	if c.Begins.After(start) {
		start = c.Begins
	}
	// Cover the full elapsed cycle even if the target wall time falls in a
	// spring-forward gap. If clocks turn back, allow enough additional time
	// for the local handoffs and restrictions to complete their cycle too.
	end := start.Add(time.Duration(c.CycleSeconds) * time.Second)
	_, startOffset := start.In(loc).Zone()
	_, endOffset := end.In(loc).Zone()
	if endOffset < startOffset {
		end = end.Add(time.Duration(startOffset-endOffset) * time.Second)
	}
	if c.End != nil && c.End.Before(end) {
		return *c.End
	}
	return end
}

func (d destination) planTimeline(group []review.Item, mode string, parent review.Ref, ownerChoice string, p preview, pending ...review.Item) ([]review.Item, string, error) {
	check := timelineCheck{Version: timelineCheckVersion, Timing: p.Timing, OwnerChoice: ownerChoice, Rotations: map[string]checkedRotation{}, Expires: map[string]time.Time{}, Until: d.Window.End}
	if d.Active || mode == "activate" {
		check.Coverage = p.Coverage
	}
	check.RecheckChildren = d.Active
	deps := map[string]bool{}
	loc, err := time.LoadLocation(d.Zone)
	if err != nil {
		return nil, "The schedule time zone is unavailable.", nil
	}
	for _, child := range group {
		if child.Action != review.Verify || child.JSM == nil {
			if d.Reconcile > 0 {
				return nil, "Resolve the recorded rotations and overrides before rechecking this enabled schedule.", nil
			}
			if d.Active {
				return nil, "Resolve the schedule, rotations and overrides before using this active schedule in a policy.", nil
			}
			return nil, "Staging is incomplete. Resolve the schedule, rotations and overrides before cutover.", nil
		}
		deps[child.Key] = true
		for _, dep := range child.DependsOn {
			deps[dep] = true
		}
		part, err := decode(child)
		if err != nil {
			return nil, "", err
		}
		switch {
		case part.Rotation != nil:
			r := checkRotation(part.Rotation, loc)
			if mode == "activate" || d.Active {
				r.Reviewed = part.Rotation
			}
			check.Rotations[child.JSM.ID] = r
		case part.Finished != nil:
			check.Rotations[child.JSM.ID] = checkedRotation{Retained: part.Finished}
		case part.Override != nil:
			if mode == "activate" || d.Active {
				if check.StagedOverrides == nil {
					check.StagedOverrides = map[string]assignment{}
				}
				check.StagedOverrides[child.JSM.ID] = *part.Override
			}
			check.Expires[child.Key] = part.Override.End
			if part.Override.End.After(check.Until) {
				check.Until = part.Override.End
			}
		}
	}
	if mode == "activate" && len(check.Rotations) == 0 {
		return nil, "A schedule needs at least one staged rotation before activation.", nil
	}
	if len(pending) > 0 {
		if reason, err := check.prepareHandoff(group, pending, deps); err != nil || reason != "" {
			return nil, reason, err
		}
	}
	action := review.Verify
	summary := "Compare the staged base and final timelines with PagerDuty for " + d.Name
	switch mode {
	case recoveryMode(d.Reconcile):
		summary = "Reconcile remaining base and final coverage for " + d.Name + " without repeating any writes. Keep routing on PagerDuty until verified. Plan again for dependent policies."
	case activeCheck:
		summary = "Verify the live base and final timelines of enabled schedule " + d.Name + " before policy creation"
	case "activate":
		action = review.Update
		summary = "Check both timelines, enable " + d.Name + " and verify the live result against PagerDuty"
	}
	if len(pending) > 0 {
		summary = "Compare " + d.Name + " with the reviewed ongoing overrides projected onto the staged timeline"
		if action == review.Update {
			mode = "enable"
			summary += " and enable before writing the remaining intervals. Keep PagerDuty responsible."
		}
	}
	key := scheduleKey(d.Source) + "/" + mode
	body, err := json.Marshal(proposal{destination: d, Timeline: &check})
	if err != nil {
		return nil, "", err
	}
	group = append(group, review.Item{Key: key, Action: action, Summary: summary, DependsOn: slices.Sorted(maps.Keys(deps)), PagerDuty: sourceRef(key, timelineKind), JSM: &parent, Payload: body})
	if len(pending) > 0 {
		if action == review.Update {
			return d.planHandoff(group, pending, check, deps, parent)
		}
		for _, child := range pending {
			group[len(group)-1].Details = append(group[len(group)-1].Details, child.Summary)
		}
	}
	return group, "", nil
}

func (p proposal) validCheck(it review.Item) bool {
	mode := "verify"
	if p.Reconcile != 0 {
		if p.Reconcile < 0 || !p.Active || it.Action != review.Verify || p.Timeline == nil || len(p.Timeline.Pending) != 0 {
			return false
		}
		mode = recoveryMode(p.Reconcile)
	} else if p.Active && it.Action == review.Verify {
		mode = activeCheck
		if p.Timeline != nil && len(p.Timeline.Pending) > 0 {
			mode = "verify-handoff"
		}
	} else if !p.Active && it.Action == review.Update {
		mode = "activate"
		if p.Timeline != nil && len(p.Timeline.Pending) > 0 {
			mode = "enable"
		}
	} else if it.Action != review.Verify {
		return false
	}
	key := scheduleKey(p.Source) + "/" + mode
	return validID(p.Source) && (p.Model == "v2" || p.Model == "v3") && p.Timeline != nil && p.Timeline.Rotations != nil &&
		p.Rotation == nil && p.Override == nil && p.Finished == nil && p.Name != "" && p.Zone != "" && !p.Timeline.Until.Before(p.Window.End) && p.Window.Start.Before(p.Window.End) &&
		it.Key == key && *it.PagerDuty == *sourceRef(key, timelineKind) && it.JSM != nil && it.JSM.Type == staged && validID(it.JSM.ID)
}

// Approvals and child receipts must still be usable on resume. An expired
// override may legitimately finish without returning an alias.
func (p proposal) checkInputs(it review.Item, deps run.Results, now time.Time) (map[string]string, string) {
	accounts := map[string]string{}
	for _, key := range it.DependsOn {
		d := deps[key]
		if d.State != review.Done || d.JSM == nil {
			if end, ok := p.Timeline.Expires[key]; ok && !end.After(now) && d.State == review.Done {
				continue
			}
			return nil, fmt.Sprintf("Required result %s is unavailable. Verify its staging or mapping and plan again.", key)
		}
		if user, ok := strings.CutPrefix(key, "users/"); ok {
			if d.JSM.Type != "user" || d.JSM.ID == "" || !validID(user) {
				return nil, fmt.Sprintf("The verified mapping for %s is missing or invalid. Review the user mapping and plan again.", key)
			}
			if previous := accounts[d.JSM.ID]; previous != "" && previous != user {
				return nil, fmt.Sprintf("%s and %s map to the same JSM account. Review both user mappings and plan again.", userKey(previous), key)
			}
			accounts[d.JSM.ID] = user
		}
	}
	parentKey := scheduleKey(p.Source)
	if parent := deps[parentKey].JSM; parent == nil || *parent != *it.JSM {
		return nil, fmt.Sprintf("The staged schedule receipt for %s changed. Refresh JSM and plan again.", parentKey)
	}
	if p.Active && len(p.Timeline.Pending) > 0 {
		if enabled := deps[parentKey+"/enable"]; enabled.State != review.Done || enabled.JSM == nil || *enabled.JSM != *it.JSM {
			return nil, "Cannot confirm that this run enabled the reviewed schedule. Keep routing on PagerDuty."
		}
	}
	if p.OwnerKey != "" {
		if owner := deps[p.OwnerKey].JSM; owner == nil || owner.Type != "team" || !validID(owner.ID) {
			return nil, fmt.Sprintf("The owner receipt for %s is invalid. Verify the team mapping and plan again.", p.OwnerKey)
		}
	}
	return accounts, ""
}

func (s Step) checkStagedTimeline(ctx context.Context, it review.Item, p proposal, deps run.Results) (run.Outcome, error) {
	if p.Timeline.Version != timelineCheckVersion {
		return declined("The saved plan uses an older timeline check. Refresh both sides and plan again."), nil
	}
	if it.Action == review.Update && len(p.Timeline.Rotations) == 0 {
		return declined("Cannot enable a schedule without staged rotations. Refresh both sides and plan again."), nil
	}
	blocked := "Cutover blocked: "
	if p.Active {
		blocked = "Active schedule check blocked: "
	}
	now := s.clock()
	accounts, reason := p.checkInputs(it, deps, now)
	if reason != "" {
		return declined(blocked + reason), nil
	}
	path, err := s.parent(ctx, p, deps)
	if err != nil {
		return cutoverReadError(it, fmt.Errorf("cannot read staged schedule: %w", err))
	}
	if path == "" {
		return declined(parentChanged), nil
	}
	loc, err := time.LoadLocation(p.Zone)
	if err != nil {
		return declined(blocked + "unknown schedule time zone."), nil
	}
	if p.Active && len(p.Timeline.Pending) > 0 {
		now, err = s.handoffStart(ctx, path, p, deps, now)
		if err == nil {
			err = s.checkRotations(ctx, path, p, deps)
		}
	} else if it.Action == review.Update || p.Active && (p.Reconcile > 0 || p.Timeline.RecheckChildren) {
		// Children may have changed since their individual checks, including
		// while a run was paused. Check the full inventory before routing.
		err = s.checkRotations(ctx, path, p, deps)
		if err == nil {
			_, err = s.checkAliases(ctx, path, p, deps)
		}
		p.Timeline.transition = p.Reconcile > 0
	}
	var verified verifiedTimelines
	if err == nil {
		verified, err = s.verifyTimelines(ctx, path, p, accounts, now, loc)
	}
	if err != nil {
		var diff *timelineDifference
		if errors.As(err, &diff) {
			return declined(blocked + diff.Error()), nil
		}
		return cutoverReadError(it, err)
	}
	match := "Base and final on-call coverage match PagerDuty"
	code := "schedule_timelines_match"
	if !p.Active && len(p.Timeline.Pending) > 0 {
		code = "schedule_timelines_projected"
		match = "Base and projected final coverage match PagerDuty assuming the reviewed ongoing overrides"
	}
	if len(p.Timeline.Timing) > 0 {
		match += " with the reviewed time changes"
	}
	if p.Reconcile > 0 {
		code = "schedule_activation_recovered"
		match = fmt.Sprintf("Reconciled activation from plan v%d. Review earlier history separately. Plan again for dependent policies. ", p.Reconcile) + match
	}
	out := run.Outcome{JSM: it.JSM, Messages: []messages.Message{{Class: messages.Information, Code: code, Text: match + " from " + stamp(verified.Start) + " to " + stamp(verified.End) + " (end exclusive)."}}}
	for _, o := range p.Timeline.Pending {
		at, ok := p.Timeline.writtenAt[o.Key]
		if !ok {
			continue
		}
		out.Messages = append(out.Messages, messages.Message{Class: messages.Information, Code: "override_verified",
			Text: "Verified JSM override " + deps[o.Key].JSM.ID + ". " + o.describe("Confirmed JSM start", at)})
	}
	for _, r := range p.Timeline.Rotations {
		if code != "schedule_timelines_projected" && r.Masked != nil && r.Masked.SuppressUntil.After(verified.Start) {
			out.Messages = append(out.Messages, messages.Message{Class: messages.Information, Code: "schedule_base_suppression", Text: "The base comparison accounted for journaled no-one overrides before their rotations become effective. Final coverage was checked as returned by JSM."})
			break
		}
	}
	if it.Action == review.Update || p.Active {
		path, err = s.parent(ctx, p, deps)
		if err != nil {
			return cutoverReadError(it, fmt.Errorf("cannot recheck staged schedule: %w", err))
		}
		if path == "" {
			return declined(parentChanged), nil
		}
		if !p.Active {
			// A staged alias may have started during the comparison.
			// Keep this last inventory read next to the enable request.
			if _, err := s.listAliases(ctx, path, p, deps); err != nil {
				return cutoverReadError(it, err)
			}
		}
		if !verified.lastShiftEnd.IsZero() && !s.clock().Before(verified.lastShiftEnd) {
			return declined(blocked + "No active or upcoming shifts remain in the verified window. Refresh PagerDuty and plan again."), nil
		}
		if p.Active {
			out.LastCoverageEnd = verified.lastCoverageEnd
			return out, nil
		}
		return s.enable(ctx, it, p, deps, path, out)
	}
	return out, nil
}

// Verify reads can be resumed. In activate mode the journal must know that the
// failure happened before the write, so it never looks up an unsent update.
func cutoverReadError(it review.Item, err error) (run.Outcome, error) {
	if it.Action == review.Update {
		return declined(fmt.Sprintf("Cutover blocked for %s: %v. No enable request was sent. Refresh both sides and plan again.", it.Key, err)), nil
	}
	return run.Outcome{}, err
}
