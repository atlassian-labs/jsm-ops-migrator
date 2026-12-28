package schedules

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// Even a rejected PATCH can enable the schedule and truncate an override.
// Preserve the HTTP evidence separately from what the readback establishes.
func (s Step) enable(ctx context.Context, it review.Item, p proposal, deps run.Results, path string, out run.Outcome) (run.Outcome, error) {
	out.JSM = nil
	out.Messages[0].Text = "Before enable: " + out.Messages[0].Text
	var reply scheduleBody
	res, writeErr := s.Ops.Write(ctx, ops.Write{Method: ops.MethodPatch, Path: path, Body: map[string]bool{"enabled": true}}, &reply)
	at := s.clock()
	out.Status, out.RequestID = res.Status, res.RequestID
	if writeErr != nil {
		var response *httperr.Error
		if errors.As(writeErr, &response) {
			out.Status, out.RequestID = response.Status, response.RequestID
		}
		out.Messages = append(out.Messages, messages.Message{Class: messages.Warning, Code: "enable_response", Text: fmt.Sprintf("Enable request: %v", writeErr)})
	}
	found, err := s.activationResult(ctx, it, p, deps, at)
	if writeErr == nil && reply.ID != "" && reply.ID != it.JSM.ID {
		found = run.Lookup{Outcome: run.LookupMismatch, Note: "The enable response names a different schedule. Keep routing on PagerDuty and check both schedules."}
	} else if err != nil {
		found.Note = "Keep routing on PagerDuty. Cannot verify the enable request: " + strings.TrimSuffix(err.Error(), ".") + "."
	}
	switch found.Outcome {
	case run.LookupFound:
		out.JSM = found.JSM
		code := "schedule_activation_verified"
		if len(p.Timeline.Pending) > 0 {
			code = "schedule_enable_confirmed"
		}
		out.Messages = append(out.Messages, messages.Message{Class: messages.Information, Code: code, Text: found.Note})
		return out, nil
	case run.LookupMismatch:
		out.UpdateMismatch, out.UpdateObserved = true, found.UpdateObserved
		out.Messages = append(out.Messages, messages.Message{Class: messages.ManualTask, Code: "update_mismatch", Text: found.Note})
		return out, nil
	}
	out.Pending, out.UpdateObserved = true, found.UpdateObserved
	out.Messages = append(out.Messages, messages.Message{Class: messages.ManualTask, Code: "enable_unconfirmed", Text: found.Note + " Resume to check again without repeating the enable request."})
	return out, nil
}

func (s Step) lookupActivation(ctx context.Context, it review.Item, p proposal, deps run.Results) (run.Lookup, error) {
	result, err := s.activationResult(ctx, it, p, deps, s.clock())
	if err != nil && ctx.Err() == nil {
		result.Outcome = run.LookupUnconfirmed
		reason := "Cannot verify the enable request: " + strings.TrimSuffix(err.Error(), ".") + "."
		result.Note = "Keep routing on PagerDuty and inspect the schedule in JSM. " + reason
		result.ObservedNote = reason + " " + recheckActivation
		return result, nil
	}
	if result.Outcome == run.LookupFound && len(p.Timeline.Pending) == 0 {
		result.Note += " Recovery verified remaining coverage only. Review earlier history separately."
	}
	return result, err
}

const activationRecovery = "Keep routing on PagerDuty. If enabled, confirm no policy relies on the schedule before you disable it in JSM. Resolve the difference, refresh both sides and plan again, choosing the schedule to enable or with --schedules activate."
const recheckActivation = "Keep routing on PagerDuty. Resolve the difference in place and refresh both sides with a fresh plan, in the default schedule mode or with --schedules verify, to check remaining coverage without changing this schedule."

func activationMismatch(reason string) run.Lookup {
	return run.Lookup{Outcome: run.LookupMismatch, Note: "Activation unverified. " + strings.TrimSuffix(reason, ".") + ". " + activationRecovery}
}

// Both immediate and resumed reads are bound to the reviewed destination.
// An enable with deferred writes is an intermediate receipt only. The
// separate handoff check must prove actual coverage after those writes.
func (s Step) activationResult(ctx context.Context, it review.Item, p proposal, deps run.Results, at time.Time) (run.Lookup, error) {
	if p.Timeline.Version != timelineCheckVersion || len(p.Timeline.Rotations) == 0 {
		return activationMismatch("The saved plan lacks activation evidence."), nil
	}
	accounts, reason := p.checkInputs(it, deps, at)
	if reason != "" {
		return activationMismatch(reason), nil
	}
	path := schedulesPath + "/" + it.JSM.ID
	var got scheduleBody
	if err := s.Ops.Get(ctx, path, nil, &got); err != nil {
		return run.Lookup{}, err
	}
	if got.ID != it.JSM.ID || got.Enabled == nil || !got.matchesState(p.body(deps), p.Window, *got.Enabled) {
		return activationMismatch(parentChanged), nil
	}
	if !*got.Enabled {
		return run.Lookup{Outcome: run.LookupNotApplied, Note: "JSM still shows the reviewed schedule disabled. Keep PagerDuty responsible."}, nil
	}
	p.Active = true
	if len(p.Timeline.Pending) > 0 {
		return run.Lookup{Outcome: run.LookupFound, JSM: it.JSM, Note: "JSM confirmed the enabled schedule. Keep routing on PagerDuty until the remaining overrides and live timelines are verified."}, nil
	}
	verified, err := s.verifyActivation(ctx, path, p, deps, accounts, at)
	if err != nil {
		// Only the read of the exact enabled parent above proves the
		// effect. Neither the HTTP status nor a later manual enable does.
		var retry *inconclusiveTimeline
		var diff *timelineDifference
		if !errors.As(err, &retry) && errors.As(err, &diff) {
			return run.Lookup{Outcome: run.LookupMismatch, UpdateObserved: true, Note: "Activation unverified. " + strings.TrimSuffix(diff.Error(), ".") + ". " + recheckActivation}, nil
		}
		return run.Lookup{UpdateObserved: true}, err
	}
	return run.Lookup{Outcome: run.LookupFound, JSM: it.JSM, Note: activationReport(verified, p.Timeline)}, nil
}

func activationReport(verified verifiedTimelines, check *timelineCheck) string {
	match := "After enable: base and final coverage match PagerDuty"
	if len(check.Timing) > 0 {
		match += " with the reviewed time changes"
	}
	return match + " from " + stamp(verified.Start) + " to " + stamp(verified.End) + " (end exclusive)."
}

func (s Step) verifyActivation(ctx context.Context, path string, p proposal, deps run.Results, accounts map[string]string, at time.Time) (verifiedTimelines, error) {
	loc, err := time.LoadLocation(p.Zone)
	if err != nil {
		return verifiedTimelines{}, err
	}
	if err := s.checkRotations(ctx, path, p, deps); err != nil {
		return verifiedTimelines{}, err
	}
	if _, err := s.checkAliases(ctx, path, p, deps); err != nil {
		return verifiedTimelines{}, err
	}
	p.Timeline.transition = true
	verified, err := s.verifyTimelines(ctx, path, p, accounts, at, loc)
	if err != nil {
		return verifiedTimelines{}, err
	}
	current, err := s.parent(ctx, p, deps)
	if err != nil {
		return verifiedTimelines{}, err
	}
	if current != path {
		return verifiedTimelines{}, &timelineDifference{parentChanged}
	}
	if !verified.lastShiftEnd.IsZero() && !s.clock().Before(verified.lastShiftEnd) {
		return verifiedTimelines{}, &timelineDifference{"No active or upcoming shifts remain in the verified window."}
	}
	return verified, nil
}

// An unchanged responder union can hide a replaced rotation or a reopened
// historical segment. Check the inventory as well as each reviewed definition.
func (s Step) checkRotations(ctx context.Context, path string, p proposal, deps run.Results) error {
	ids, err := ops.List[reference](ctx, s.Ops, ops.ListRequest{Path: path + "/rotations"})
	if err != nil {
		return fmt.Errorf("cannot list JSM rotations: %w", err)
	}
	if !sameRotations(ids, deps) || len(ids) != len(p.Timeline.Rotations) {
		return &timelineDifference{"JSM rotation IDs differ from the approved schedule."}
	}
	for _, id := range slices.Sorted(maps.Keys(p.Timeline.Rotations)) {
		expected := p.Timeline.Rotations[id]
		var got rotationBody
		if err := s.Ops.Get(ctx, path+"/rotations/"+id, nil, &got); err != nil {
			return fmt.Errorf("cannot read rotation %s: %w", id, err)
		}
		if got.ID == id {
			if expected.Retained != nil && got.End != nil && got.End.Equal(*expected.Retained) && !got.End.After(s.clock()) {
				continue
			}
			if expected.Reviewed != nil && got.matches(expected.Reviewed.body(deps)) {
				continue
			}
		}
		return &timelineDifference{fmt.Sprintf("JSM rotation %s differs from the reviewed definition.", id)}
	}
	return nil
}
