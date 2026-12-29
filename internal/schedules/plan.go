package schedules

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// The plan carries only source identities. Apply resolves them from the
// approved user verifications and the team's Operations result.
type destination struct {
	Window    period
	Model     string
	Source    string
	Name      string
	Zone      string
	OwnerKey  string `json:",omitempty"`
	Active    bool   `json:",omitempty"`
	Reconcile int    `json:",omitempty"` // Plan version whose enable reached this destination.
}

type assignment struct {
	SourceStart time.Time `json:",omitzero"`
	Start       time.Time
	End         time.Time
	User        string               `json:",omitempty"`
	RotationKey string               `json:",omitempty"`
	MaskEnds    map[string]time.Time `json:",omitempty"`
}

type proposal struct {
	destination
	Rotation *rotation      `json:",omitempty"`
	Override *assignment    `json:",omitempty"`
	Finished *time.Time     `json:",omitempty"`
	Timeline *timelineCheck `json:",omitempty"`
}

const (
	staged       = "staged_schedule" // A disabled schedule is not a verified policy target.
	rotationKind = "schedule_rotation"
	overrideKind = "schedule_override"
)

func widenChoice(id string) string {
	return "To widen the listed same-hour windows, plan with --widen-schedule-windows " + id + ". Without that choice this schedule requires manual review."
}

func ParseWiden(raw string) (map[string]bool, error) {
	return parseIDs("widen-schedule-windows", raw)
}

// ParseEnable reads the schedules the operator chose to enable in this plan.
func ParseEnable(raw string) (map[string]bool, error) {
	return parseIDs("activate-schedules", raw)
}

func parseIDs(setting, raw string) (map[string]bool, error) {
	ids := map[string]bool{}
	if strings.TrimSpace(raw) == "" {
		return ids, nil
	}
	for _, v := range strings.Split(raw, ",") {
		id := strings.TrimSpace(v)
		if !validID(id) || ids[id] {
			return nil, fmt.Errorf("%s requires distinct PagerDuty schedule IDs", setting)
		}
		ids[id] = true
	}
	return ids, nil
}

func ParseOwners(raw string) (map[string]string, error) {
	owners := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return owners, nil
	}
	for _, pair := range strings.Split(raw, ",") {
		id, team, _ := strings.Cut(pair, "=")
		id, team = strings.TrimSpace(id), strings.TrimSpace(team)
		if !validID(id) || !validID(team) || owners[id] != "" {
			return nil, fmt.Errorf("schedule-owners requires one SCHEDULE=TEAM pair per schedule, using PagerDuty IDs")
		}
		owners[id] = team
	}
	return owners, nil
}

// A teamless source permits an explicit choice. With multiple source teams
// the operator must select one, even if a previous read had just one team.
func sourceOwner(id string, teams []reference, choice string) (string, string) {
	switch {
	case teams == nil:
		return "", "Refresh the PagerDuty read to establish ownership."
	case len(teams) == 0:
		return choice, ""
	case len(teams) == 1 && choice == "":
		if validID(teams[0].ID) {
			return teams[0].ID, ""
		}
		return "", "Refresh the PagerDuty read to establish ownership."
	case choice == "" || !slices.Contains(teams, reference{choice}):
		return "", "Choose one of the listed PagerDuty teams with --schedule-owners " + id + "=TEAM."
	}
	return choice, ""
}

func (s Step) owner(id string, i inventory, earlier map[string]review.Item) (string, string) {
	owner, reason := sourceOwner(id, i.Owners, s.Owners[id])
	if reason != "" {
		return "", reason
	}
	if owner == "" {
		switch s.JSMPlan {
		case "standard", "premium", "enterprise":
			return "", ""
		default:
			return "", "A teamless schedule needs an owner on Free or an unknown plan. Choose --schedule-owners " + id + "=TEAM."
		}
	}
	key := "teams/" + owner
	if earlier[key+"/operations"].Action == review.Create {
		return key + "/operations", ""
	}
	if earlier[key].Action != review.Map {
		return "", "The owner needs an Operations-enabled team. Review " + key + " and plan again."
	}
	return key, ""
}

func scheduleKey(id string) string { return "schedules/" + id }
func userKey(id string) string     { return "users/" + id }

func (s Step) stage(plan *run.Planned, in run.PlanInput, sources, targets map[string]inventory) error {
	names := map[string]int{}
	byName := map[string][]string{}
	for _, id := range slices.Sorted(maps.Keys(targets)) {
		name := fold(targets[id].Name)
		byName[name] = append(byName[name], id)
	}
	for _, i := range sources {
		names[fold(i.Name)]++
	}
	var unmatched []string
	for _, id := range slices.Sorted(maps.Keys(s.Owners)) {
		if _, ok := sources[id]; !ok {
			unmatched = append(unmatched, id)
		}
	}
	if len(unmatched) > 0 {
		plan.Messages = append(plan.Messages, messages.Message{Class: messages.Warning, Code: "invalid_schedule_owner",
			Text: "These --schedule-owners IDs do not match any PagerDuty schedule and were ignored: " + strings.Join(unmatched, ", ") + ". Check the PagerDuty schedule IDs."})
	}
	items := plan.Items
	plan.Items = nil
	for _, it := range items {
		if it.PagerDuty == nil {
			plan.Items = append(plan.Items, it)
			continue
		}
		id := it.PagerDuty.ID
		i := sources[id]
		parent, linked := in.Mappings.Find(*it.PagerDuty, staged)
		enabled := targets[parent.ID].Enabled
		var activation activationState
		if linked && enabled != nil {
			activation = activationFor(in.Mappings, id, parent)
			// A snapshot from before the enable still shows a disabled
			// schedule. Only a newer read can establish a rollback.
			if !*enabled && in.JSM.ID() > activation.attempt.LastReadAtStart {
				activation = activationState{}
			}
		}
		active := s.usesActive() && activation.verified
		if active && !s.policyTargets[id] {
			it.Action = review.Skip
			it.Summary = "JSM schedule " + parent.ID + " is already active. No new policy needs a live check."
			plan.Items = append(plan.Items, it)
			continue
		}
		name := fold(i.Name)
		group, reason, err := s.group(it, i, in, targets, activation, names[name] > 1, byName[name])
		if err != nil {
			return err
		}
		if reason != "" {
			it.Summary = "Cannot stage " + i.Name + " disabled in JSM."
			if !activation.verified && activation.attempt.PlanVersion > 0 && s.checks() {
				it.Summary = "Cannot reconcile enabled JSM schedule " + parent.ID + " (" + i.Name + ")."
				reason += " Keep routing on PagerDuty. Review the activation report and refresh both sides after resolving the issue."
			} else if active {
				it.Summary = "Cannot verify active schedule " + i.Name + " for escalation policies."
			} else if s.Cutover != "" {
				it.Summary = "Cannot " + s.Cutover + " " + i.Name + " in JSM."
			} else if s.advances() && linked {
				it.Summary = "Cannot verify the staged schedule " + i.Name + " in JSM."
			}
			it.Action = review.Manual
			if len(i.Policies) > 0 {
				reason += " Dependent policies cannot use this schedule."
			}
			group = []review.Item{it}
		}
		for _, child := range group {
			if child.Action == review.Skip && child.PagerDuty != nil && child.PagerDuty.Type == overrideKind {
				plan.Messages = append(plan.Messages, messages.Message{Class: messages.Information, Item: child.Key, Code: "override_deferred", Text: child.Summary})
			}
			if child.Action == review.Manual {
				text := child.Summary
				if child.Key == it.Key {
					text = reason
				}
				plan.Messages = append(plan.Messages, messages.Message{Class: messages.ManualTask, Item: child.Key, Code: "schedule_not_staged", Text: text})
			}
		}
		// The choice holds for this plan alone, so one that cannot take
		// effect is said here and is not kept for a later plan.
		if s.advances() && s.Enable[id] && !activation.verified && !slices.ContainsFunc(group, func(child review.Item) bool { return child.Action == review.Update }) {
			plan.Messages = append(plan.Messages, messages.Message{Class: messages.Warning, Item: it.Key, Code: "schedule_not_enabled",
				Text: "Schedule " + id + " was chosen with --activate-schedules but is not ready, so this plan does not enable it. See " + it.Key + " for its next step and choose it again in a later plan."})
		}
		plan.Items = append(plan.Items, group...)
	}
	return nil
}

const emptyShiftPlan = "No active or upcoming shifts to stage in the preview window. Add coverage in PagerDuty or choose another schedule for any escalation policy that uses this one."

func fold(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

func (s Step) group(it review.Item, i inventory, in run.PlanInput, targets map[string]inventory, activation activationState, duplicate bool, sameName []string) ([]review.Item, string, error) {
	id := it.PagerDuty.ID
	p := i.Preview
	if i.NameWithheld {
		return nil, "The PagerDuty schedule name was redacted or reformatted for review. Rename the schedule in PagerDuty and refresh discovery before staging.", nil
	}
	if p != nil && p.Problem != "" {
		return nil, "Coverage is unverified. " + p.Problem, nil
	}
	if i.Partial || p == nil || p.Window.End.IsZero() {
		return nil, "Coverage is unverified. Review the schedule preview and refresh discovery.", nil
	}
	if p.Timing.needsWidening() && !s.Widen[id] {
		return nil, widenChoice(id), nil
	}
	it.Details = append(it.Details, p.Notes...)
	if fold(i.Name) == "" || duplicate {
		return nil, "Choose a distinct nonempty schedule name in PagerDuty and plan again.", nil
	}
	parent, linked := in.Mappings.Find(*it.PagerDuty, staged)
	if p.ShiftBased && len(p.Rotations) == 0 && !linked {
		return nil, emptyShiftPlan, nil
	}
	if s.Cutover != "" && !linked {
		return nil, "Stage this schedule disabled and refresh JSM before verifying it for activation.", nil
	}
	t, present := targets[parent.ID]
	if linked && !present {
		return nil, "The recorded schedule " + parent.ID + " is missing from this JSM read. Check access and refresh JSM. If it was deleted, use a separate workspace to stage it again.", nil
	}
	for _, key := range sameName {
		if key != parent.ID {
			return nil, "The name is already in use by JSM schedule " + key + ". Resolve the collision and refresh the plan.", nil
		}
	}
	if linked && (t.Partial || t.StagedFrom != id || t.Name != i.Name || t.Enabled == nil || !sameZone(t.Zone, i.Zone, p.Window)) {
		return nil, parentChanged, nil
	}
	owner, problem := s.owner(id, i, in.Earlier)
	if problem != "" {
		return nil, problem, nil
	}
	d := destination{Window: p.Window, Model: i.Model, Source: id, Name: i.Name, Zone: i.Zone, OwnerKey: owner}
	if linked && *t.Enabled && !sameOwner(t.Owners, owner, in.Earlier) {
		return nil, parentChanged, nil
	}
	// A manually enabled schedule has no recorded timeline check. Only a
	// later activation plan can offer an already activated one to policies.
	d.Active = s.usesActive() && activation.verified
	if a := activation.attempt; a.PlanVersion > 0 {
		if in.JSM.ID() <= a.LastReadAtStart || s.checks() && in.PagerDuty.ID() <= a.LastReadAtStart {
			return nil, "Checking this schedule needs fresh PagerDuty and JSM reads after the enable attempt. Run plan without --only.", nil
		}
		if s.checks() && !activation.verified {
			d.Active, d.Reconcile = true, a.PlanVersion
		}
	}
	if linked && *t.Enabled && !d.Active {
		group, reason, err := d.children(in, it, p, t)
		if err != nil || reason != "" {
			return nil, reason, err
		}
		for _, child := range group[1:] {
			if child.Action != review.Verify {
				return nil, "The recorded schedule is enabled but staging is incomplete. Check the rotations and overrides in JSM.", nil
			}
		}
		it.Action = review.Skip
		it.Summary = "JSM schedule " + parent.ID + " is already enabled. Leave it in place after cutover."
		if !activation.verified {
			guidance := activationRecovery
			if activation.attempt.PlanVersion > 0 {
				guidance = recheckActivation
			}
			it.Summary = "JSM schedule " + parent.ID + " is enabled without a verified activation. " + guidance
		}
		it.Details = append(it.Details, "The CLI checks coverage before activation. A policy requires a recorded activation in this workspace and a fresh plan in the default schedule mode or with --schedules activate.")
		return []review.Item{it}, "", nil
	}
	if owner != "" {
		it.DependsOn = append(it.DependsOn, owner)
		it.Details = append(it.Details, "Owner from "+owner+". Leave team defaults in place.")
	} else if !linked {
		it.Details = append(it.Details, "Create a global schedule.")
	}
	users := slices.Clone(p.LayerUsers)
	for _, r := range p.Rotations {
		users = append(users, r.Participants...)
	}
	slices.Sort(users)
	for _, u := range slices.Compact(users) {
		if u == noOne {
			continue
		}
		if !verified(in.Earlier, u) {
			return nil, "Schedule participant " + u + " needs a reviewable Operations account. Check user provisioning and plan again.", nil
		}
		it.DependsOn = append(it.DependsOn, userKey(u))
	}
	it.Action = review.Create
	it.Summary = "Create disabled JSM schedule " + i.Name
	if linked {
		it.Action, it.JSM = review.Verify, &parent
		it.Summary = "Check the previously staged disabled schedule " + i.Name
	}
	if d.Reconcile > 0 {
		it.Summary = fmt.Sprintf("Recheck enabled JSM schedule %s after the incomplete activation in plan v%d", parent.ID, d.Reconcile)
		it.Details = append(it.Details, "Keep routing on PagerDuty. This check makes no schedule changes. Correct discrepancies in place and review earlier coverage separately.")
	} else if d.Active {
		it.Summary = "Check the enabled schedule " + i.Name + " before using it in escalation policies"
	} else {
		it.Details = append(it.Details, "Stage only with approved, Operations-ready participants. Keep disabled until timeline verification and cutover.")
	}
	payload, err := json.Marshal(proposal{destination: d})
	if err != nil {
		return nil, "", err
	}
	it.Payload = payload
	group, reason, err := d.children(in, it, p, t)
	if err != nil || reason != "" {
		return group, reason, err
	}
	var pending []review.Item
	if d.Reconcile > 0 {
		for _, child := range group[1:] {
			if child.Action != review.Create || child.PagerDuty.Type != overrideKind {
				continue
			}
			title := strings.TrimPrefix(child.Summary, "Create ")
			if in.Mappings.LatestAttempt(child.Key).PlanVersion == d.Reconcile {
				return nil, "No saved alias for " + title + ". Do not repeat the create or attach another alias. Check the original run and refresh after the interval ends.", nil
			}
			return nil, "Cannot verify a new or changed " + title + " in a read-only recheck. Wait for the interval to end, or confirm that no policy relies on this schedule before disabling it and staging again.", nil
		}
	}
	if !d.Active {
		asOf := d.Window.Start
		if in.JSM != nil && in.JSM.At().After(asOf) {
			asOf = in.JSM.At()
		}
		group, pending, err = deferOngoing(group, asOf)
		if err != nil {
			return nil, "", err
		}
	}
	mode := s.Cutover
	switch {
	case d.Reconcile > 0:
		mode = recoveryMode(d.Reconcile)
	case d.Active:
		mode = activeCheck
	case s.advances() && stagedWithReceipts(group):
		// The comparison reads the staged children by their saved IDs, so
		// it waits for a plan made after every one of them has a receipt.
		// An ongoing override is no missing object: it is written after
		// the enable, and the comparison projects it.
		mode = "verify"
		next := "Next: apply compares the staged timelines with PagerDuty and leaves the schedule disabled. To enable it, choose it in the review's plan form or plan with --activate-schedules " + id + "."
		if s.Enable[id] {
			mode = "activate"
			next = "Chosen to enable in this plan. Apply enables the schedule only if its live timelines match PagerDuty. Keep routing on PagerDuty until that check passes."
		}
		group[0].Details = append(group[0].Details, next)
	}
	if mode == "" {
		if s.advances() {
			// A child left to the operator is no object apply can stage, and
			// the comparison waits for it as it does for a missing one.
			var manual []string
			creates := false
			for _, child := range group[1:] {
				if child.Action == review.Manual {
					manual = append(manual, child.Key)
				}
				creates = creates || child.Action == review.Create
			}
			next := "Next: apply stages the listed objects disabled. A fresh plan then compares the staged timelines with PagerDuty."
			if linked {
				next = "Next: apply stages the objects that are still missing. A fresh plan then compares the staged timelines with PagerDuty."
			}
			if waits := "the timeline comparison waits until " + strings.Join(manual, ", ") + " is resolved or has ended. Each of these items says what it needs."; len(manual) > 0 && !creates && linked {
				next = "Next: nothing is left for apply to stage, and " + waits
			} else if len(manual) > 0 {
				next = strings.TrimSuffix(next, " A fresh plan then compares the staged timelines with PagerDuty.") + " After that, " + waits
			}
			group[0].Details = append(group[0].Details, next)
		}
		for _, child := range pending {
			child.Action = review.Skip
			group = append(group, child)
		}
		return group, "", nil
	}
	group, reason, err = d.planTimeline(group, mode, parent, s.Owners[id], *p, pending...)
	if err != nil || reason != "" || !s.advances() || d.Active {
		return group, reason, err
	}
	// The operator decides per schedule from this item, so it carries what
	// the enable would touch. Ongoing overrides follow as planTimeline lists them.
	facts := []string{"Destination: JSM schedule " + parent.ID + ".", "Owner: global schedule."}
	if owner != "" {
		facts[1] = "Owner from " + owner + "."
	}
	if len(i.Policies) > 0 {
		facts = append(facts, "PagerDuty escalation policies that wait for this schedule: "+ids(i.Policies)+". They need a verified activation and a fresh plan.")
	} else {
		facts = append(facts, "No PagerDuty escalation policy lists this schedule.")
	}
	for j := range group {
		if group[j].PagerDuty.Type == timelineKind && (group[j].Key == scheduleKey(id)+"/verify" || group[j].Action == review.Update) {
			group[j].Details = append(facts, group[j].Details...)
		}
	}
	return group, "", nil
}

func stagedWithReceipts(group []review.Item) bool {
	return !slices.ContainsFunc(group, func(it review.Item) bool { return it.Action != review.Verify || it.JSM == nil })
}

func sameOwner(owners []reference, key string, earlier map[string]review.Item) bool {
	if key == "" {
		return len(owners) == 0
	}
	team := earlier[key].JSM
	return team != nil && team.Type == "team" && len(owners) == 1 && owners[0].ID == team.ID
}

// Each generated rotation and resolved interval gets a separate receipt.
// Write scoped exclusions first because newer overrides take precedence.
func (d destination) children(in run.PlanInput, it review.Item, p *preview, target inventory) ([]review.Item, string, error) {
	group := []review.Item{it}
	deps := []string{it.Key}
	var suppressions []assignment
	remaining := map[string]bool{}
	for _, r := range target.Rotations {
		remaining[r.ID] = true
	}
	var checked []string
	participants := 0
	for _, r := range p.Rotations {
		participants += len(r.Participants)
		child := proposal{destination: d, Rotation: &r}
		key := it.Key + "/" + r.SourceKey
		dep := []string{it.Key}
		for _, u := range r.Participants {
			if u != noOne {
				dep = append(dep, userKey(u))
			}
		}
		slices.Sort(dep)
		rot, err := child.item(in, key, rotationKind, r.Name, slices.Compact(dep))
		if err != nil {
			return nil, "", err
		}
		if rot.JSM != nil {
			if !remaining[rot.JSM.ID] {
				return nil, "Recorded rotation IDs changed. Check the schedule and refresh JSM.", nil
			}
			delete(remaining, rot.JSM.ID)
			checked = append(checked, key)
		}
		group = append(group, rot)
		deps = append(deps, key)
		if r.SuppressUntil != nil {
			suppressions = append(suppressions, assignment{End: *r.SuppressUntil, RotationKey: key})
		}
	}
	// Older segments can still be visible in JSM. Require our original
	// receipt, then verify the end date before any new write.
	if len(remaining) > 0 {
		finished := finishedRotations(in.Mappings, it.Key, p.Window.Start, remaining, target.RotationEnds)
		if len(remaining) != 0 {
			return nil, "The destination contains unrecognized rotations. Review the recorded schedule in JSM.", nil
		}
		for _, key := range slices.Sorted(maps.Keys(finished)) {
			end := finished[key]
			child := proposal{destination: d, Finished: &end}
			rot, err := child.item(in, key, rotationKind, "rotation that ended "+stamp(end), []string{it.Key})
			if err != nil {
				return nil, "", err
			}
			size, known := target.RotationSizes[rot.JSM.ID]
			if !known {
				return nil, "The participant count for retained rotation " + rot.JSM.ID + " is unavailable. Check the rotation in JSM and refresh discovery.", nil
			}
			participants += size
			group = append(group, rot)
			deps = append(deps, key)
			checked = append(checked, key)
		}
	}
	if len(group)-1 > maxScheduleRotations || participants > maxScheduleParticipants {
		return nil, fmt.Sprintf("The schedule would contain %d rotations and %d participants including retained rotations. JSM allows at most %d rotations and %d participants per schedule. Review the retained rotations before staging.", len(group)-1, participants, maxScheduleRotations, maxScheduleParticipants), nil
	}
	// A partial run may have created only some rotations. Compare all
	// earlier successes with this proposal before adding anything else.
	for j := 1; j < len(group); j++ {
		if group[j].Action == review.Create {
			group[j].DependsOn = append(group[j].DependsOn, checked...)
		}
	}
	var masks []string
	maskEnds := make(map[string]time.Time)
	for _, o := range suppressions {
		key := o.RotationKey + "/suppress"
		mask, err := (proposal{destination: d, Override: &o}).item(in, key, overrideKind, "no one on "+o.RotationKey+" until "+stamp(o.End), slices.Clone(deps))
		if err != nil {
			return nil, "", err
		}
		masks = append(masks, key)
		maskEnds[key] = o.End
		group = append(group, mask)
	}
	deps = append(deps, masks...)
	for _, scoped := range p.Scoped {
		key := it.Key + "/override/" + scoped.ID
		if scoped.Piece {
			key += "/until/" + stamp(scoped.End)
		}
		dep := slices.Clone(deps)
		if scoped.User != noOne {
			if !verified(in.Earlier, scoped.User) {
				group = append(group, review.Item{Key: key, Action: review.Manual, PagerDuty: sourceRef(key, overrideKind), Summary: "Override " + scoped.ID + " needs an Operations-ready account for " + scoped.User + ". Review before cutover."})
				continue
			}
			dep = append(dep, userKey(scoped.User))
		}
		o := assignment{User: scoped.User, SourceStart: scoped.SourceStart, Start: scoped.Start, End: scoped.End, RotationKey: it.Key + "/" + scoped.Rotation, MaskEnds: maskEnds}
		title := "override on " + scoped.Rotation + " for " + scoped.User + " from " + stamp(o.Start) + " to " + stamp(o.End)
		item, err := (proposal{destination: d, Override: &o}).item(in, key, overrideKind, title, dep)
		if err != nil {
			return nil, "", err
		}
		group = append(group, item)
	}
	for _, e := range p.Overrides {
		u := e.User.ID
		key := it.Key + "/override/" + stamp(e.End)
		if !verified(in.Earlier, u) {
			group = append(group, review.Item{Key: key, Action: review.Manual, PagerDuty: sourceRef(key, overrideKind), Summary: "Override for " + u + " from " + stamp(e.Start) + " to " + stamp(e.End) + " needs an Operations-ready user. Review the user mapping or add the override in JSM before cutover."})
			continue
		}
		o := assignment{User: u, Start: e.Start, End: e.End, MaskEnds: maskEnds}
		if e.Start.Equal(p.Window.Start) {
			o.SourceStart = p.V2SourceStart
		}
		title := "whole-schedule override for " + u + " from " + stamp(e.Start) + " to " + stamp(e.End)
		item, err := (proposal{destination: d, Override: &o}).item(in, key, overrideKind, title, append(slices.Clone(deps), userKey(u)))
		if err != nil {
			return nil, "", err
		}
		group = append(group, item)
	}
	if target.StagedFrom != "" {
		asOf := p.Window.Start
		if in.JSM.At().After(asOf) {
			asOf = in.JSM.At()
		}
		if reason, err := checkOverrideReceipts(in.Mappings, it.Key, group[1:], target, asOf); reason != "" || err != nil {
			return nil, reason, err
		}
	}
	if p.ShiftBased && len(p.Rotations) == 0 {
		return nil, emptyShiftPlan, nil
	}
	return group, "", nil
}

// Reconcile journaled aliases in both directions. Expired JSM overrides can
// disappear from the API, while a canceled future assignment can still page.
func checkOverrideReceipts(links run.Mappings, parent string, children []review.Item, target inventory, asOf time.Time) (string, error) {
	expected := make(map[string]bool)
	for _, child := range children {
		if child.PagerDuty.Type != overrideKind {
			continue
		}
		expected[child.Key] = true
		if target.Enabled == nil || !*target.Enabled || child.JSM == nil {
			continue
		}
		p, err := decode(child)
		if err != nil {
			return "", err
		}
		if p.Override.End.After(asOf) && !target.OverrideEnds[child.JSM.ID].Equal(p.Override.End) {
			return "Recorded JSM override " + child.JSM.ID + " is missing or has a different end date. Expected end " + stamp(p.Override.End) + ". Review the enabled schedule before cutover.", nil
		}
	}
	var stale []string
	for link := range links.All() {
		if link.Called && link.JSM.Type == overrideKind && strings.HasPrefix(link.Item, parent+"/") &&
			link.PagerDuty == *sourceRef(link.Item, overrideKind) && !expected[link.Item] && target.OverrideEnds[link.JSM.ID].After(asOf) {
			stale = append(stale, link.JSM.ID)
		}
	}
	if len(stale) != 0 {
		slices.Sort(stale)
		return "These unexpired JSM overrides are no longer in the PagerDuty plan: " + strings.Join(stale, ", ") + ". Review them in JSM and refresh discovery before staging.", nil
	}
	return "", nil
}

func verified(items map[string]review.Item, user string) bool {
	it := items[userKey(user)]
	return it.Action == review.Verify && it.ApprovalFor == user && user != ""
}

func finishedRotations(links run.Mappings, parent string, start time.Time, remaining map[string]bool, ends map[string]time.Time) map[string]time.Time {
	out := make(map[string]time.Time)
	for link := range links.All() {
		if !link.Called || link.JSM.Type != rotationKind || !remaining[link.JSM.ID] || link.PagerDuty != *sourceRef(link.Item, rotationKind) {
			continue
		}
		suffix, ok := strings.CutPrefix(link.Item, parent+"/")
		if !ok {
			continue
		}
		parts := strings.Split(suffix, "/")
		var end time.Time
		switch {
		case len(parts) == 4 && parts[0] == "rotation" && parts[2] != "event":
			end, _ = time.Parse(time.RFC3339, parts[3])
		case len(parts) >= 4 && parts[0] == "rotation" && parts[2] == "event" && validID(parts[1]) && validID(parts[3]) && validEventSuffix(parts[4:]):
			end = ends[link.JSM.ID]
		case len(parts) == 2 && parts[0] == "custom" && validID(parts[1]):
			end = ends[link.JSM.ID]
		}
		if !end.IsZero() && !end.After(start) {
			out[link.Item] = end
			delete(remaining, link.JSM.ID)
		}
	}
	return out
}

// A suppression shares its rotation's key prefix. Counting it as a finished
// rotation would hide an unrecognized destination rotation on refresh.
func validEventSuffix(parts []string) bool {
	if len(parts) >= 2 && (parts[0] == "from" || parts[0] == "extra") {
		if _, err := time.Parse(time.RFC3339Nano, parts[1]); err != nil {
			return false
		}
		parts = parts[2:]
	}
	return len(parts) == 0 || len(parts) == 1 && parts[0] == "empty" || len(parts) == 2 && parts[0] == "member" && validID(parts[1])
}

func sourceRef(key, kind string) *review.Ref {
	return &review.Ref{Type: kind, ID: strings.TrimPrefix(key, "schedules/")}
}

func (p proposal) item(in run.PlanInput, key, kind, title string, deps []string) (review.Item, error) {
	if p.OwnerKey != "" {
		deps = append(deps, p.OwnerKey)
	}
	it := review.Item{Key: key, Action: review.Create, Summary: "Create " + title, DependsOn: deps, PagerDuty: sourceRef(key, kind)}
	if prior, ok := in.Mappings.Find(*it.PagerDuty, kind); ok {
		it.Action, it.JSM, it.Summary = review.Verify, &prior, "Check previously staged "+title
	}
	var err error
	it.Payload, err = json.Marshal(p)
	return it, err
}
