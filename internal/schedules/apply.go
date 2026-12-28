package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

const schedulesPath = "/v1/schedules"

func (s Step) clock() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func declined(reason string) run.Outcome {
	return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.ManualTask, Code: "schedule_unavailable", Text: reason}}}
}

func expiredOverride() run.Outcome {
	return run.Outcome{Expired: true, Messages: []messages.Message{{Class: messages.Information, Code: "override_expired",
		Text: "The override interval has ended. No changes were made for this interval."}}}
}

func decode(it review.Item) (proposal, error) {
	var p proposal
	if it.PagerDuty != nil && it.PagerDuty.Type == timelineKind {
		if json.Unmarshal(it.Payload, &p) != nil || !p.validCheck(it) {
			return proposal{}, messages.ValidationFailed(errors.New("invalid schedule timeline check in plan"))
		}
		return p, nil
	}
	if (it.Action != review.Create && it.Action != review.Verify) || it.PagerDuty == nil ||
		json.Unmarshal(it.Payload, &p) != nil || !validID(p.Source) || p.Name == "" || p.Zone == "" ||
		p.Reconcile != 0 && (p.Reconcile < 0 || !p.Active || it.Action != review.Verify) ||
		p.Active && it.Action != review.Verify && (p.Override == nil || it.PagerDuty.Type != overrideKind ||
			!slices.Contains(it.DependsOn, scheduleKey(p.Source)+"/enable")) ||
		p.Timeline != nil || (p.Rotation != nil && p.Override != nil) ||
		(p.Finished != nil && (it.Action != review.Verify || p.Rotation != nil || p.Override != nil)) {
		return proposal{}, messages.ValidationFailed(errors.New("invalid schedule item in plan"))
	}
	return p, nil
}

func (s Step) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	p, err := decode(it)
	if err != nil {
		return run.Outcome{}, err
	}
	if p.Timeline != nil {
		return s.checkStagedTimeline(ctx, it, p, deps)
	}
	now := s.clock()
	if p.Override != nil && !p.Override.End.After(now) {
		return expiredOverride(), nil
	}
	if p.Override != nil && !p.Active && it.Action == review.Create && !p.Override.Start.After(now) {
		return declined(startedDuringStage), nil
	}
	if reason := p.ready(it, deps, now); reason != "" {
		return declined(reason), nil
	}
	if it.PagerDuty.Type == "schedule" {
		if reason, err := s.checkSourceModel(ctx, p); err != nil {
			return run.Outcome{}, err
		} else if reason != "" {
			return declined(reason), nil
		}
	}
	if it.Action == review.Verify {
		ok, err := s.verify(ctx, it.JSM, p, deps)
		if errors.Is(err, httperr.ErrNotFound) {
			return declined("The recorded object is no longer visible. Check JSM permissions and refresh the plan."), nil
		}
		if err != nil {
			return run.Outcome{}, err
		}
		if !ok {
			if p.Reconcile > 0 && p.Override != nil {
				return declined(fmt.Sprintf("Check JSM override %s against the reviewed responder, scope and end %s. Keep routing on PagerDuty. Correct the recorded alias in place, then refresh both sides.", it.JSM.ID, stamp(p.Override.End))), nil
			}
			return declined("The previously staged object is missing or changed. Review the schedule before proceeding."), nil
		}
		return run.Outcome{JSM: it.JSM}, nil
	}

	// A team may have gained a default schedule since discovery. Never adopt
	// one on a name match. Recheck the parent before each child write too.
	if p.Rotation == nil && p.Override == nil {
		body := p.body(deps)
		match, err := s.findSchedule(ctx, body, p.Window)
		if err != nil {
			return run.Outcome{}, err
		}
		if match.Outcome != run.LookupNotFound {
			return declined("The schedule name is now in use. Refresh JSM and resolve the collision."), nil
		}
		var made scheduleBody
		res, err := s.Ops.Write(ctx, ops.Write{Method: ops.MethodPost, Path: schedulesPath, Body: body, Create: ops.CreateSchedule}, &made)
		return receipt(res, staged, made.ID, made.matches(body, p.Window)), err
	}
	path, err := s.parent(ctx, p, deps)
	if err != nil {
		return run.Outcome{}, err
	}
	if path == "" {
		return declined(parentChanged), nil
	}
	if p.Rotation != nil {
		body := p.Rotation.body(deps)
		var made rotationBody
		res, err := s.Ops.Write(ctx, ops.Write{Method: ops.MethodPost, Path: path + "/rotations", Body: body, Create: ops.CreateScheduleRotation}, &made)
		return receipt(res, rotationKind, made.ID, made.matches(body)), err
	}
	return s.createOverride(ctx, path, *p.Override, deps, p.Active)
}

const startedDuringStage = "The override started before staging finished. Refresh both sides and plan again to create the remainder after enable."

func (s Step) createOverride(ctx context.Context, path string, o assignment, deps run.Results, enabled bool) (run.Outcome, error) {
	// Check the final ID set against the journal. Replacing rotations can
	// orphan scoped exclusions and leave a global override covering new users.
	current, err := ops.List[reference](ctx, s.Ops, ops.ListRequest{Path: path + "/rotations"})
	if err != nil {
		return run.Outcome{}, err
	}
	if !sameRotations(current, deps) {
		return declined("The final rotation IDs no longer match the journal. Check the schedule."), nil
	}
	list, err := ops.List[overrideBody](ctx, s.Ops, ops.ListRequest{Path: path + "/overrides"})
	if err != nil {
		return run.Outcome{}, err
	}
	now := s.clock()
	body := o.body(deps, now)
	if !body.End.After(now) {
		return expiredOverride(), nil
	}
	if !enabled && !o.Start.After(now) {
		return declined(startedDuringStage), nil
	}
	if enabled && o.Start.After(now) && !o.followsSuppression(deps) {
		return declined("The reviewed ongoing override has not started. Check the clock before continuing."), nil
	}
	if !body.Start.Before(body.End) {
		return declined("The override has an invalid interval. Refresh the schedule plan."), nil
	}
	for _, other := range list {
		if !other.Start.Before(body.End) || !body.Start.Before(other.End) {
			continue
		}
		// A whole-schedule assignment takes precedence over our scoped
		// exclusions. Do not mask an unrelated operator's override.
		if len(body.RotationIDs) == 0 && other.Responder.Type == "noone" && len(other.RotationIDs) == 1 && recordedOverride(deps, other.Alias) {
			continue
		}
		if len(other.RotationIDs) == 0 || len(body.RotationIDs) == 0 || slices.Contains(other.RotationIDs, body.RotationIDs[0]) {
			return declined("A JSM override already covers this interval. Review it before restaging."), nil
		}
	}
	var made overrideBody
	res, err := s.Ops.Write(ctx, ops.Write{Method: ops.MethodPost, Path: path + "/overrides", Body: body, Create: ops.CreateScheduleOverride}, &made)
	// JSM can stamp a running override at its own processing time. Only
	// accept a shift within the request, never move a future boundary.
	received := s.clock()
	startOK := made.Start.Equal(body.Start) || enabled && !o.Start.After(now) &&
		!made.Start.Before(now.Truncate(time.Millisecond)) && !made.Start.After(received)
	out := receipt(res, overrideKind, made.Alias, made.matches(body, received) && startOK)
	if enabled && err == nil && out.JSM != nil {
		out.Messages = append(out.Messages, messages.Message{Class: messages.Information, Code: "override_remainder", Text: "JSM override " + made.Alias + ". " + o.describe("Confirmed JSM start", made.Start)})
	}
	return out, err
}

func (o assignment) followsSuppression(deps run.Results) bool {
	if o.RotationKey == "" {
		for key, end := range o.MaskEnds {
			if ref := deps[key].JSM; ref != nil && ref.Type == overrideKind && o.Start.Before(end) {
				return true
			}
		}
	}
	return false
}

func recordedOverride(deps run.Results, alias string) bool {
	for _, d := range deps {
		if d.JSM != nil && d.JSM.Type == overrideKind && d.JSM.ID == alias {
			return true
		}
	}
	return false
}

func receipt(res ops.Result, kind, id string, ok bool) run.Outcome {
	out := run.Outcome{Status: res.Status, RequestID: res.RequestID}
	// An incomplete success goes through the journal's unnamed-create lookup.
	if ok {
		out.JSM = &review.Ref{Type: kind, ID: id}
	}
	return out
}

func sameRotations(current []reference, deps run.Results) bool {
	ids := map[string]bool{}
	for _, d := range deps {
		if d.JSM != nil && d.JSM.Type == rotationKind {
			if ids[d.JSM.ID] {
				return false
			}
			ids[d.JSM.ID] = true
		}
	}
	for _, r := range current {
		if !ids[r.ID] {
			return false
		}
		delete(ids, r.ID)
	}
	return len(ids) == 0
}

const parentChanged = "The schedule no longer matches the schedule this run staged. Check the name, description, owner, time zone and enabled state in JSM."

func (s Step) parent(ctx context.Context, p proposal, deps run.Results) (string, error) {
	parent := deps[scheduleKey(p.Source)].JSM
	if parent == nil || !validID(parent.ID) {
		return "", nil
	}
	path := schedulesPath + "/" + parent.ID
	var got scheduleBody
	if err := s.Ops.Get(ctx, path, nil, &got); err != nil {
		return "", err
	}
	if got.ID != parent.ID || !got.matchesState(p.body(deps), p.Window, p.Active) {
		return "", nil
	}
	return path, nil
}

// A re-plan already knows the IDs. Read each object directly instead of
// paging over every rotation or override for each journal entry.
func (s Step) verify(ctx context.Context, ref *review.Ref, p proposal, deps run.Results) (bool, error) {
	if ref == nil || !validID(ref.ID) {
		return false, nil
	}
	if p.Rotation == nil && p.Override == nil && p.Finished == nil {
		var got scheduleBody
		err := s.Ops.Get(ctx, schedulesPath+"/"+ref.ID, nil, &got)
		return ref.Type == staged && got.ID == ref.ID && got.matchesState(p.body(deps), p.Window, p.Active), err
	}
	path, err := s.parent(ctx, p, deps)
	if path == "" || err != nil {
		return false, err
	}
	if p.Rotation != nil || p.Finished != nil {
		var got rotationBody
		err := s.Ops.Get(ctx, path+"/rotations/"+ref.ID, nil, &got)
		if p.Finished != nil {
			return ref.Type == rotationKind && got.ID == ref.ID && got.End != nil && got.End.Equal(*p.Finished) && !got.End.After(s.clock()), err
		}
		return ref.Type == rotationKind && got.ID == ref.ID && got.matches(p.Rotation.body(deps)), err
	}
	var got overrideBody
	err = s.Ops.Get(ctx, path+"/overrides/"+ref.ID, nil, &got)
	now := s.clock()
	return ref.Type == overrideKind && got.Alias == ref.ID && got.matches(p.Override.body(deps, now), now), err
}

func (s Step) Lookup(ctx context.Context, it review.Item, deps run.Results, before *discover.Snapshot) (run.Lookup, error) {
	p, err := decode(it)
	if err != nil {
		return run.Lookup{}, err
	}
	if p.Timeline != nil {
		return s.lookupActivation(ctx, it, p, deps)
	}
	now := s.clock()
	if p.Override != nil && !p.Override.End.After(now) {
		return run.Lookup{Outcome: run.LookupExpired, Note: "The override interval ended and JSM no longer lists it. This lookup cannot establish whether the create took effect. No link was saved or write repeated."}, nil
	}
	if reason := p.ready(it, deps, now); reason != "" {
		return run.Lookup{Note: reason}, nil
	}
	if p.Rotation == nil && p.Override == nil {
		match, err := s.findSchedule(ctx, p.body(deps), p.Window)
		if err != nil || before == nil || match.Outcome != run.LookupFound {
			return match, err
		}
		var old inventory
		existed, err := before.Get(ctx, s.Name(), "schedule", match.JSM.ID, &old)
		if err != nil {
			return run.Lookup{}, err
		}
		if existed {
			return ambiguous(), nil
		}
		return match, nil
	}
	path, err := s.parent(ctx, p, deps)
	if err != nil {
		return run.Lookup{}, err
	}
	if path == "" {
		return run.Lookup{Note: parentChanged}, nil
	}
	if p.Rotation != nil {
		list, err := ops.List[rotationBody](ctx, s.Ops, ops.ListRequest{Path: path + "/rotations"})
		if err != nil {
			return run.Lookup{}, err
		}
		want := p.Rotation.body(deps)
		var found []string
		for _, r := range list {
			if strings.EqualFold(r.Name, want.Name) {
				if !r.matches(want) {
					return ambiguous(), nil
				}
				found = append(found, r.ID)
			}
		}
		return unique(rotationKind, found), nil
	}
	list, err := ops.List[overrideBody](ctx, s.Ops, ops.ListRequest{Path: path + "/overrides"})
	if err != nil {
		return run.Lookup{}, err
	}
	now = s.clock()
	want := p.Override.body(deps, now)
	var found []string
	for _, o := range list {
		if o.matches(want, now) {
			found = append(found, o.Alias)
		}
	}
	return unique(overrideKind, found), nil
}

func (s Step) findSchedule(ctx context.Context, want scheduleBody, window period) (run.Lookup, error) {
	list, err := ops.List[scheduleBody](ctx, s.Ops, ops.ListRequest{Path: schedulesPath, Query: url.Values{"query": {want.Name}}})
	if err != nil {
		return run.Lookup{}, err
	}
	var found []string
	for _, t := range list {
		if fold(t.Name) == fold(want.Name) {
			if !t.matches(want, window) {
				return ambiguous(), nil
			}
			found = append(found, t.ID)
		}
	}
	return unique(staged, found), nil
}

func ambiguous() run.Lookup {
	return run.Lookup{Outcome: run.LookupUnattributed, Note: "A matching object cannot be attributed to this run. Inspect the schedule in JSM."}
}

func unique(kind string, ids []string) run.Lookup {
	switch len(ids) {
	case 0:
		return run.Lookup{Outcome: run.LookupNotFound}
	case 1:
		return run.Lookup{Outcome: run.LookupFound, JSM: &review.Ref{Type: kind, ID: ids[0]}}
	default:
		return ambiguous()
	}
}
