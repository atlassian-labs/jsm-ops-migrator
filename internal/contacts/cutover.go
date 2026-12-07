package contacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// A snapshot may be used offline. Store only known rule labels, contact IDs and
// keyed fingerprints. Keep free-form rule conditions and destinations in memory.
type ruleView struct {
	AllStepsEnabled, Unrestricted bool
	Event, Slug, Content          string
	Default, Ready                bool
	Enabled                       *bool
	Steps                         []deliveryStep
	Times                         []string
}
type deliveryStep struct {
	Target  string
	Minutes int
	Method  string `json:",omitempty"`
}

func (v ruleView) deliverySummary(dst targetInventory) string {
	var steps []string
	for _, step := range v.Steps {
		steps = append(steps, fmt.Sprintf("%s after %d min", step.label(dst), step.Minutes))
	}
	summary := "Current steps: none."
	if len(steps) != 0 {
		summary = "Current steps: " + strings.Join(steps, ", ") + "."
	}
	if len(v.Times) != 0 {
		summary += " Current reminder times: " + strings.Join(v.Times, ", ") + "."
	}
	return summary
}

func summarizeRule(r opsRule, primary string, contacts []opsContact) ruleView {
	v := ruleView{Event: r.ActionType, Enabled: r.Enabled, Default: defaultContents(r, primary), Ready: len(r.Steps) > 0, Times: slices.Clone(r.NotificationTime)}
	if (r.ActionType == "schedule-start" || r.ActionType == "schedule-end") && r.Name == defaultNames[r.ActionType] {
		v.Slug = r.ActionType
	}
	v.AllStepsEnabled = len(r.Steps) > 0
	v.Unrestricted = r.Criteria.Type == "match-all" && len(r.Criteria.Conditions) == 0 && r.Criteria.Query == "" &&
		len(r.Schedules) == 0 && (r.Repeat == nil || !r.Repeat.Enabled) && (len(r.TimeRestriction) == 0 || string(r.TimeRestriction) == "null")
	for _, step := range r.Steps {
		v.AllStepsEnabled = v.AllStepsEnabled && step.Enabled != nil && *step.Enabled
		var matched string
		ready := false
		for _, c := range contacts {
			if c.Method != step.Contact.Method || c.To != step.Contact.To {
				continue
			}
			if matched != "" {
				matched = ""
				ready = false
				break
			}
			matched = c.ID
			ready = c.Status.Enabled != nil && *c.Status.Enabled || c.Method == "email" && c.Status.Enabled == nil
		}
		v.Ready = v.Ready && safeSegment(matched) && ready && step.Enabled != nil && *step.Enabled
		d := deliveryStep{}
		switch step.Contact.Method {
		case "email", "sms", "voice":
			d.Target, d.Method = matched, step.Contact.Method
		case "push":
			d.Method = "push" // Device IDs and destinations stay out of the snapshot.
		}
		if step.SendAfter != nil {
			d.Minutes = *step.SendAfter
		}
		v.Steps = append(v.Steps, d)
	}
	return v
}

func (dst targetInventory) defaultID(event string) string {
	var found string
	for id, r := range dst.Rules {
		if r.Event == event && (r.Default || r.Slug == event) {
			if found != "" {
				return ""
			}
			found = id
		}
	}
	return found
}

func (op ruleWrite) matchesDelivery(v ruleView) bool {
	if !v.AllStepsEnabled || op.Event != v.Event || len(op.Steps) != len(v.Steps) {
		return false
	}
	times := slices.Clone(v.Times)
	slices.Sort(times)
	want := slices.Clone(op.Times)
	slices.Sort(want)
	if !slices.Equal(times, want) {
		return false
	}
	for i, s := range op.Steps {
		if v.Steps[i].Target != s.Target || v.Steps[i].Minutes != s.Minutes {
			return false
		}
	}
	return true
}

type findMapping func(review.Ref, string) (review.Ref, bool)

func (s *Step) preserveRules(u identity, dst targetInventory) bool {
	state := s.initialRules[u]
	if state == "" {
		state = dst.RuleState
	}
	return state != "empty" && state != "defaults" && state != "protected"
}

// Older reviewed plans can contain writes for a user who should have been skipped.
func (s *Step) checkRuleEligibility(ctx context.Context, u identity, dst targetInventory) error {
	if err := s.loadInitialRules(ctx, u); err != nil {
		return err
	}
	if s.preserveRules(u, dst) {
		return errors.New("this user had customized JSM rules before migration; preserve them and review a fresh plan")
	}
	return nil
}

func (s *Step) planRules(u identity, src sourceInventory, dst targetInventory, mapped findMapping, owned map[string]string) ([]review.Item, error) {
	if dst.Rules == nil {
		return []review.Item{{Key: "contacts/" + u.source + "/rules", Action: review.Manual, Summary: "Refresh JSM with plan " + s.planFlag() + " --only jsm before continuing."}}, nil
	}
	if s.preserveRules(u, dst) {
		return []review.Item{{Key: "contacts/" + u.source + "/rules", Action: review.Skip, Summary: "Preserve the user's existing JSM rules. Review this user's notification settings manually."}}, nil
	}
	// Once an eligible migration begins, edits protect the affected event.
	// A receipt still identifies a staged rule after a rename or removal at the source.
	protected := map[string]bool{}
	defaults := map[string]bool{}
	for id, v := range dst.Rules {
		slug := owned[id]
		if slug != "" && slug != v.Event {
			continue
		}
		if defaults[v.Event] || v.Enabled == nil {
			protected[v.Event] = true
		}
		defaults[v.Event] = true
		if id == dst.protectedRuleID || slug == v.Event && slug != "" {
			continue
		}
		if !v.Default || v.Enabled == nil {
			protected[v.Event] = true
		} else if !*v.Enabled {
			retired, ok := mapped(review.Ref{Type: notificationRuleType, ID: u.source + "/retire-" + v.Event}, notificationRuleType)
			if !ok || retired.ID != id {
				protected[v.Event] = true
			}
		}
	}
	rows, err := planRuleGroups(u, src, dst, s.tier, mapped)
	if err != nil {
		return nil, err
	}
	var prior []string
	for i, row := range rows {
		if !row.Action.Calls() {
			continue
		}
		var op ruleWrite
		if err := json.Unmarshal(row.Payload, &op); err != nil {
			return nil, err
		}
		ref, recorded := mapped(*row.PagerDuty, notificationRuleType)
		v, exists := dst.Rules[ref.ID]
		if protected[op.Event] || len(defaults) > 0 && !defaults[op.Event] {
			rows[i] = review.Item{Key: row.Key, Action: review.Manual, Summary: "Preserve the customized or missing JSM default for " + op.Event + ". Review this event in JSM."}
			continue
		}
		if s.activate {
			continue
		}
		if op.Change == "free-handoff" {
			rows[i] = review.Item{Key: row.Key, Action: review.Manual, Summary: "Preview only. " + row.Summary, Details: row.Details}
			continue
		}
		if recorded && exists {
			if v.Event != op.Event || v.Enabled == nil {
				rows[i] = review.Item{Key: row.Key, Action: review.Manual, Summary: "Review the recorded JSM rule's event and enabled state."}
				continue
			}
			if op.matchesDelivery(v) {
				rows[i] = review.Item{Key: row.Key, Action: review.Skip, Summary: "This workspace already staged the reviewed delivery steps."}
				continue
			}
			if *v.Enabled {
				rows[i] = review.Item{Key: row.Key, Action: review.Manual, Summary: "The active JSM rule differs from PagerDuty. Review its delivery in JSM before restaging."}
				continue
			}
			op.Change, op.Target, op.Content = "restage", ref.ID, v.Content
			summary := "Replace delivery on the disabled rule. Keep its current JSM name, conditions and rule order."
			rows[i], err = editItem(row.Key, *row.PagerDuty, op, prior, summary)
			if err != nil {
				return nil, err
			}
			rows[i].Details = v.stepChanges(op.Steps, dst)
			rows[i].Details = append(rows[i].Details, v.deliverySummary(dst), "Proposed steps: "+row.Summary)
		} else {
			summary := fmt.Sprintf("Create disabled rule %s (%s).", op.Name, op.Event)
			if op.Order != nil {
				summary += fmt.Sprintf(" Order %d.", *op.Order)
			}
			rows[i].Summary = summary + " Steps: " + row.Summary
			rows[i].DependsOn = slices.Clone(prior)
			if recorded {
				rows[i].Summary = "Re-create the missing staged rule. " + rows[i].Summary
			}
		}
		prior = append(prior, row.Key)
	}
	planned := map[string]bool{}
	for _, row := range rows {
		planned[row.Key] = true
	}
	for _, id := range slices.Sorted(maps.Keys(owned)) {
		slug := owned[id]
		key := ruleKey(u.source, slug)
		if _, exists := dst.Rules[id]; exists && !planned[key] {
			rows = append(rows, review.Item{Key: key, Action: review.Manual, Summary: "The recorded JSM rule " + id + " no longer has a separate PagerDuty proposal. Review its delivery in JSM."})
		}
	}
	if s.activate {
		return planActivation(u, dst, rows, mapped, s.tier)
	}
	if dst.protectedRuleID != "" {
		rows = append(rows, review.Item{Key: ruleKey(u.source, "check-fallback"), Action: review.Manual, Summary: "The New Alert rule disabled by this workspace is still off. Use plan --activate-notification-rules to review restoring delivery."})
	}
	return rows, nil
}

func (op ruleWrite) contactsReady(dst *targetInventory) bool {
	for _, step := range op.Steps {
		matches := dst.Existing[step.Method]
		i := slices.IndexFunc(matches, func(c existingContact) bool { return c.ID == step.Target && c.Match == step.Match })
		if i < 0 {
			return false
		}
		enabled := matches[i].Enabled
		if enabled == nil && step.Method != "email" || enabled != nil && !*enabled {
			return false
		}
	}
	return len(op.Steps) > 0
}

func planActivation(u identity, dst targetInventory, rows []review.Item, mapped findMapping, tier string) ([]review.Item, error) {
	var result []review.Item
	prior := map[string][]string{}
	active := map[string]map[string]string{}
	incomplete := map[string]bool{}
	var fallbackOrder int
	for _, row := range rows {
		slug := strings.TrimPrefix(row.Key, ruleKey(u.source, ""))
		if !row.Action.Calls() {
			if row.Action == review.Manual {
				switch {
				case slug == "high" || slug == "low":
					incomplete["create-alert"] = true
				case strings.HasPrefix(slug, "schedule-start"):
					incomplete["schedule-start"] = true
				case strings.HasPrefix(slug, "schedule-end"):
					incomplete["schedule-end"] = true
				}
			}
			result = append(result, row)
			continue
		}
		var op ruleWrite
		if err := json.Unmarshal(row.Payload, &op); err != nil {
			return nil, err
		}
		ref, recorded := mapped(*row.PagerDuty, notificationRuleType)
		v := dst.Rules[ref.ID]
		summary := "Enable the reviewed JSM rule for " + op.Name + " with its current delivery steps and conditions."
		if op.Change == "free-handoff" {
			v = dst.Rules[op.Target]
			if v.Enabled == nil || !op.contactsReady(&dst) || !v.Default && (!recorded || ref.ID != op.Target) {
				result = append(result, review.Item{Key: row.Key, Action: review.Manual, Summary: "Review the " + op.Name + " default and verify its proposed contacts before activation.", Details: row.Details})
				continue
			}
			if *v.Enabled && op.matchesDelivery(v) {
				result = append(result, review.Item{Key: row.Key, Action: review.Skip, Summary: op.Name + " already has the reviewed delivery settings.", Details: row.Details})
				continue
			}
			summary = row.Summary
		} else {
			if !recorded || v.Event != op.Event || v.Enabled == nil || !v.Ready {
				result = append(result, review.Item{Key: row.Key, Action: review.Manual, Summary: "Stage " + op.Name + " and verify the contacts in its JSM delivery steps before activation."})
				incomplete[op.Event] = true
				continue
			}
			if active[v.Event] == nil {
				active[v.Event] = map[string]string{}
			}
			active[v.Event][ref.ID] = v.Content
			if op.Order != nil {
				fallbackOrder = max(fallbackOrder, *op.Order+1)
			}
			if *v.Enabled {
				result = append(result, review.Item{Key: row.Key, Action: review.Skip, Summary: op.Name + " is already enabled."})
				continue
			}
			if !op.matchesDelivery(v) {
				summary += " JSM delivery differs from PagerDuty. " + v.deliverySummary(dst) + " To use the source settings, stage again first."
			}
			op.Change, op.Target, op.Content, op.Order = "activate", ref.ID, v.Content, nil
		}
		op.EventOnly, op.Baseline = true, dst.eventDigests(op.Event)
		item, err := editItem(row.Key, *row.PagerDuty, op, prior[op.Event], summary)
		if err != nil {
			return nil, err
		}
		item.Details = row.Details
		result = append(result, item)
		prior[op.Event] = append(prior[op.Event], item.Key)
	}
	for _, event := range []string{"schedule-start", "schedule-end", "create-alert"} {
		id := dst.defaultID(event)
		guard := event == "create-alert" && dst.protectedRuleID != ""
		if guard {
			id = dst.protectedRuleID
		}
		v := dst.Rules[id]
		if id == "" || v.Enabled == nil || (!guard && (tier == "free" || len(active[event]) == 0 || !v.Default || incomplete[event])) {
			continue
		}
		op := ruleWrite{User: u.source, Account: u.target, Tier: tier, Name: defaultNames[event], Event: event, Target: id, Content: v.Content, Baseline: dst.RuleDigests, ActiveRules: active[event], SortedReminders: dst.SortedReminders}
		slug, summary := "retire-"+event, "Disable the default "+op.Name+" after confirming its replacements are active."
		op.Change = "retire"
		if event == "create-alert" {
			restored, already := mapped(review.Ref{Type: notificationRuleType, ID: u.source + "/restore-new-alert"}, notificationRuleType)
			if already && restored.ID == id {
				if !*v.Enabled {
					result = append(result, review.Item{Key: ruleKey(u.source, "check-fallback"), Action: review.Manual, Summary: "New Alert was disabled after cutover. Review this change in JSM."})
				}
				continue
			}
			if !*v.Enabled && !guard {
				continue
			}
			op.Change, slug, summary = "fallback", "restore-new-alert", "Enable New Alert below the migrated urgency rules as a fallback."
			op.Order = &fallbackOrder
			if guard {
				op.Change = "restore-guard"
				if len(active[event]) == 0 {
					op.Order = nil
					summary = "Restore the New Alert rule disabled by this workspace, with its current steps and conditions."
				}
			}
		} else if !*v.Enabled {
			continue
		}
		op.EventOnly, op.Baseline = true, dst.eventDigests(op.Event)
		item, err := editItem(ruleKey(u.source, slug), review.Ref{Type: notificationRuleType, ID: u.source + "/" + slug}, op, prior[op.Event], summary)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
		prior[op.Event] = append(prior[op.Event], item.Key)
	}
	return result, nil
}

// Activation decisions are independent across events. Bind each write to all
// rules for its event so an unrelated failure cannot withhold a ready cutover.
func (dst targetInventory) eventDigests(event string) map[string]string {
	digests := map[string]string{}
	for id, r := range dst.Rules {
		if r.Event == event {
			digests[id] = dst.RuleDigests[id]
		}
	}
	return digests
}

func editItem(key string, pd review.Ref, op ruleWrite, prior []string, summary string) (review.Item, error) {
	raw, err := json.Marshal(op)
	return review.Item{Key: key, Action: review.Update, Payload: raw, Summary: summary, DependsOn: slices.Clone(prior), PagerDuty: &pd, JSM: &review.Ref{Type: notificationRuleType, ID: op.Target}}, err
}

func isRuleEdit(it review.Item) bool {
	return it.Action == review.Update && it.PagerDuty != nil && it.PagerDuty.Type == notificationRuleType
}

func (s *Step) editState(ctx context.Context, it review.Item, deps run.Results) (ruleWrite, *targetInventory, ruleView, error) {
	var op ruleWrite
	var v ruleView
	err := json.Unmarshal(it.Payload, &op)
	u := identity{op.User, op.Account}
	if err != nil || !slices.Contains(s.users, u) || it.JSM == nil || it.JSM.Type != notificationRuleType || !safeSegment(op.Target) || it.JSM.ID != op.Target || op.Content == "" || op.Tier == "" {
		return op, nil, v, errors.New("invalid reviewed rule update")
	}
	if err = s.checkTier(op.Tier); err != nil {
		return op, nil, v, err
	}
	dst, err := s.waitForTarget(ctx, u, op.SortedReminders, func(dst *targetInventory) bool {
		for _, key := range it.DependsOn {
			d := deps[key]
			if d.State != review.Done || d.JSM == nil {
				continue
			}
			id := d.JSM.ID
			if _, active := op.ActiveRules[id]; active {
				r := dst.Rules[id]
				if r.Enabled == nil || !*r.Enabled {
					return true
				}
			}
		}
		return false
	})
	if err != nil {
		return op, nil, v, err
	}
	v, ok := dst.Rules[op.Target]
	if !ok || v.Event != op.Event || v.Enabled == nil {
		return op, nil, v, errors.New("reviewed target rule is missing or changed")
	}
	return op, dst, v, nil
}

func (s *Step) applyRuleEdit(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	op, dst, v, err := s.editState(ctx, it, deps)
	if err != nil {
		return run.Outcome{}, err
	}
	if err := s.checkRuleEligibility(ctx, identity{op.User, op.Account}, *dst); err != nil {
		return run.Outcome{}, err
	}
	current := maps.Clone(dst.RuleDigests)
	if op.EventOnly {
		current = dst.eventDigests(op.Event)
	}
	baseline := maps.Clone(op.Baseline)
	for _, key := range it.DependsOn {
		d := deps[key]
		if d.State != review.Done {
			return run.Outcome{Declined: true}, nil
		}
		if d.JSM == nil || d.JSM.Type != notificationRuleType {
			return run.Outcome{}, errors.New("missing confirmed rule update")
		}
		delete(current, d.JSM.ID)
		delete(baseline, d.JSM.ID)
	}
	// Repeating this exact order PATCH is idempotent. The public list can
	// truncate relative positions, so an uncertain fallback update needs a receipt.
	if (op.Change == "fallback" || op.Change == "restore-guard") && *v.Enabled && v.Content == op.Content {
		current[op.Target] = baseline[op.Target]
	}
	if !maps.Equal(current, baseline) || v.Content != op.Content {
		return run.Outcome{}, errors.New("notification settings changed since review; plan again")
	}
	for id, digest := range op.ActiveRules {
		r := dst.Rules[id]
		if r.Enabled == nil || !*r.Enabled || !r.Ready || r.Content != digest {
			return run.Outcome{}, errors.New("a replacement rule is not active and ready; keep default delivery")
		}
	}
	// The API requires a name on updates. Preserve the current name, including
	// an operator rename; the reviewed fingerprint above binds it to this plan.
	name := ""
	for _, r := range dst.liveRules {
		if r.ID == op.Target {
			name = r.Name
			break
		}
	}
	var body any
	switch op.Change {
	case "stage-handoff":
		// A pending plan from an older CLI would disable a live Free default.
		return run.Outcome{}, errors.New("review a fresh activation plan to update Free handoff delivery")
	case "free-handoff", "restage":
		if op.Change == "free-handoff" {
			if op.Tier != "free" || op.Event != "schedule-start" && op.Event != "schedule-end" || !op.contactsReady(dst) {
				return run.Outcome{}, errors.New("verify the reviewed Free handoff contacts before activation")
			}
		} else if *v.Enabled || op.Tier == "free" {
			return run.Outcome{}, errors.New("only a disabled staged rule can be restaged")
		}
		b, err := op.body(dst)
		if err != nil {
			return run.Outcome{}, err
		}
		b.Name, b.Criteria, b.Order = name, nil, nil
		b.Enabled = op.Change == "free-handoff"
		body = b
	case "activate", "retire", "fallback", "restore-guard":
		if op.Change == "activate" && !v.Ready {
			return run.Outcome{}, errors.New("verify all staged contacts and steps before activation")
		}
		if (op.Change == "retire" || op.Change == "fallback") && (!v.Default || len(op.ActiveRules) == 0) {
			return run.Outcome{}, errors.New("default replacement has not been verified")
		}
		patch := map[string]any{"enabled": op.Change != "retire", "name": name, "actionType": op.Event}
		if op.Order != nil {
			patch["order"] = *op.Order
		}
		body = patch
	default:
		return run.Outcome{}, errors.New("unknown notification rule update")
	}
	res, err := s.ops.Write(ctx, ops.Write{Method: ops.MethodPatch, Path: "/v1/notification-rules/" + op.Target, Query: url.Values{"targetAccountId": {op.Account}}, Body: body}, nil)
	return run.Outcome{JSM: it.JSM, Status: res.Status, RequestID: res.RequestID}, writeError(err)
}

func (s *Step) lookupRuleEdit(ctx context.Context, it review.Item) (run.Lookup, error) {
	op, dst, v, err := s.editState(ctx, it, nil)
	if err != nil {
		return run.Lookup{}, err
	}
	found := false
	switch op.Change {
	case "stage-handoff":
		found = !*v.Enabled && v.Unrestricted && op.matchesDelivery(v) && v.Slug == op.Event
	case "free-handoff", "restage":
		found = *v.Enabled == (op.Change == "free-handoff") && op.matchesDelivery(v)
	case "fallback", "restore-guard":
		if op.Order == nil && *v.Enabled && v.Content == op.Content {
			return run.Lookup{Outcome: run.LookupFound, JSM: it.JSM}, nil
		}
		if v.Content == op.Content {
			return run.Lookup{Outcome: run.LookupNotFound}, nil
		}
	case "activate", "retire":
		found = v.Content == op.Content && *v.Enabled == (op.Change != "retire")
	default:
		return run.Lookup{}, errors.New("unknown reviewed rule update")
	}
	if found {
		return run.Lookup{Outcome: run.LookupFound, JSM: it.JSM}, nil
	}
	if dst.RuleDigests[op.Target] == op.Baseline[op.Target] {
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	}
	return run.Lookup{}, nil
}
