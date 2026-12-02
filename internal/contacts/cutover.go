package contacts

import (
	"context"
	"encoding/json"
	"errors"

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
}

func summarizeRule(r opsRule, primary string, contacts []opsContact) ruleView {
	v := ruleView{Event: r.ActionType, Enabled: r.Enabled, Default: defaultContents(r, primary), Ready: len(r.Steps) > 0, Times: slices.Clone(r.NotificationTime)}
	switch {
	case r.ActionType == "create-alert" && r.Name == "High urgency":
		v.Slug = "high"
	case r.ActionType == "create-alert" && r.Name == "Low urgency":
		v.Slug = "low"
	case r.ActionType == "schedule-start" || r.ActionType == "schedule-end":
		if r.Name == defaultNames[r.ActionType] {
			v.Slug = r.ActionType
		} else if id, ok := strings.CutPrefix(r.Name, "PagerDuty "+r.ActionType+" "); ok && safeSegment(id) {
			v.Slug = r.ActionType + "-" + id
		}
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
		v.Ready = v.Ready && ready && step.Enabled != nil && *step.Enabled
		d := deliveryStep{Target: matched}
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
		if v.Steps[i] != (deliveryStep{s.Target, s.Minutes}) {
			return false
		}
	}
	return true
}

type findMapping func(review.Ref, string) (review.Ref, bool)

func (s *Step) planRules(u identity, src sourceInventory, dst targetInventory, mapped findMapping) ([]review.Item, error) {
	if dst.Rules == nil {
		return []review.Item{{Key: "contacts/" + u.source + "/rules", Action: review.Manual, Summary: "Refresh the JSM rules with a two-sided notification plan."}}, nil
	}
	// Distinguish rules recorded by an earlier apply from a user's own rules,
	// including after an interrupted staging or cutover.
	owned := map[string]bool{}
	defaults := map[string]bool{}
	custom := false
	knownSlugs := map[string]string{}
	for _, r := range src.Rules {
		for _, event := range []string{"schedule-start", "schedule-end"} {
			slug := event + "-" + r.ID
			knownSlugs[s.match(u.source, "rule-slug", slug)] = slug
		}
	}
	for id, v := range dst.Rules {
		if slug, ok := knownSlugs[v.Slug]; ok {
			v.Slug = slug
			dst.Rules[id] = v
		}
		ref, ok := mapped(review.Ref{Type: notificationRuleType, ID: u.source + "/" + v.Slug}, notificationRuleType)
		if v.Slug != "" && ok && ref.ID == id && (v.Slug != v.Event || s.tier == "free") {
			owned[id] = true
			if v.Slug != v.Event {
				continue
			}
		} else if !v.Default || v.Enabled == nil {
			custom = true
			break
		} else if !*v.Enabled && id != dst.protectedRuleID {
			retired, ok := mapped(review.Ref{Type: notificationRuleType, ID: u.source + "/retire-" + v.Event}, notificationRuleType)
			if !ok || retired.ID != id {
				custom = true
				break
			}
		}
		if defaults[v.Event] {
			custom = true
			break
		}
		defaults[v.Event] = true
	}
	if custom || len(defaults) > 0 && len(defaults) != len(defaultNames) {
		return []review.Item{{Key: "contacts/" + u.source + "/rules", Action: review.Skip, Summary: "Preserve existing JSM notification rules."}}, nil
	}
	dst.RuleState = "defaults"
	rows, err := planRuleGroups(u, src, dst, s.tier, mapped)
	if err != nil {
		return nil, err
	}
	if s.activate {
		return planActivation(u, dst, rows, mapped, s.tier)
	}
	var prior []string
	for i := range rows {
		it := &rows[i]
		if !it.Action.Calls() {
			continue
		}
		if ref, ok := mapped(*it.PagerDuty, notificationRuleType); ok {
			action, summary := review.Manual, "A recorded rule changed or disappeared. Review it in JSM before staging again."
			if owned[ref.ID] {
				action, summary = review.Skip, "This workspace already staged the rule."
			}
			*it = review.Item{Key: it.Key, Action: action, Summary: summary}
			continue
		}
		it.DependsOn = slices.Clone(prior)
		prior = append(prior, it.Key)
	}
	return rows, nil
}

func planActivation(u identity, dst targetInventory, rows []review.Item, mapped findMapping, tier string) ([]review.Item, error) {
	var result []review.Item
	prior := []string{}
	active := map[string]string{}
	events := map[string]bool{}
	var fallbackOrder int
	incomplete := false
	for _, row := range rows {
		if !row.Action.Calls() {
			if row.Action == review.Manual {
				incomplete = true
			}
			result = append(result, row)
			continue
		}
		var op ruleWrite
		if err := json.Unmarshal(row.Payload, &op); err != nil {
			return nil, err
		}
		ref, ok := mapped(*row.PagerDuty, notificationRuleType)
		v := dst.Rules[ref.ID]
		slug := strings.TrimPrefix(row.PagerDuty.ID, u.source+"/")
		if !ok || v.Slug != slug || v.Enabled == nil || !v.Ready || !op.matchesDelivery(v) {
			result = append(result, review.Item{Key: row.Key, Action: review.Manual, Summary: "Stage this rule and verify its current delivery steps and contacts before activation."})
			incomplete = true
			continue
		}
		active[ref.ID] = v.Content
		events[v.Event] = true
		if v.Event == "create-alert" {
			if op.Order != nil {
				fallbackOrder = max(fallbackOrder, *op.Order+1)
			}
		}
		if *v.Enabled {
			result = append(result, review.Item{Key: row.Key, Action: review.Skip, Summary: op.Name + " is already enabled."})
			continue
		}
		op.Change = "activate"
		op.Target = ref.ID
		op.Content = v.Content
		op.Order = nil
		item, err := editItem(row.Key, *row.PagerDuty, op, prior, "Enable the staged "+op.Name+" rule with its reviewed delivery steps and current conditions.")
		if err != nil {
			return nil, err
		}
		result = append(result, item)
		prior = append(prior, item.Key)
	}
	if incomplete {
		for i, it := range result {
			if it.Action.Calls() {
				result[i] = review.Item{Key: it.Key, Action: review.Manual, Summary: "Finish staging and verifying this user's other notification rules before cutover."}
			}
		}
		return result, nil
	}
	if tier == "free" || len(active) == 0 {
		return result, nil
	}
	for _, event := range []string{"schedule-start", "schedule-end", "create-alert"} {
		if !events[event] {
			continue
		}
		id := dst.defaultID(event)
		v := dst.Rules[id]
		if id == "" || !v.Default || v.Enabled == nil {
			continue
		}
		op := ruleWrite{User: u.source, Account: u.target, Tier: tier, Name: defaultNames[event], Event: event, Target: id, Content: v.Content, Baseline: dst.RuleDigests, ActiveRules: active}
		slug := "retire-" + event
		op.Change = "retire"
		summary := "Disable the default " + op.Name + " after confirming its replacements are active."
		if event == "create-alert" {
			if !*v.Enabled && id != dst.protectedRuleID {
				continue
			}
			// JSM accepts positions starting at zero. Put the fallback after both urgency rules.
			restored, already := mapped(review.Ref{Type: notificationRuleType, ID: u.source + "/restore-new-alert"}, notificationRuleType)
			if already && restored.ID == id {
				if !*v.Enabled {
					result = append(result, review.Item{Key: ruleKey(u.source, "check-fallback"), Action: review.Manual, Summary: "New Alert was disabled after cutover. Review this change in JSM."})
				}
				continue
			}
			op.Change = "fallback"
			op.Order = &fallbackOrder
			slug = "restore-new-alert"
			summary = "Enable New Alert below the migrated urgency rules as a fallback."
		} else if !*v.Enabled {
			continue
		}
		row, err := editItem(ruleKey(u.source, slug), review.Ref{Type: notificationRuleType, ID: u.source + "/" + slug}, op, prior, summary)
		if err != nil {
			return nil, err
		}
		result = append(result, row)
		prior = append(prior, row.Key)
	}
	return result, nil
}

func editItem(key string, pd review.Ref, op ruleWrite, prior []string, summary string) (review.Item, error) {
	raw, err := json.Marshal(op)
	return review.Item{Key: key, Action: review.Update, Payload: raw, Summary: summary, DependsOn: slices.Clone(prior), PagerDuty: &pd, JSM: &review.Ref{Type: notificationRuleType, ID: op.Target}}, err
}

func isRuleEdit(it review.Item) bool {
	return it.Action == review.Update && it.PagerDuty != nil && it.PagerDuty.Type == notificationRuleType
}

func (s *Step) editState(ctx context.Context, it review.Item) (ruleWrite, *targetInventory, ruleView, error) {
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
	dst, err := s.readTarget(ctx, u)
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
	op, dst, v, err := s.editState(ctx, it)
	if err != nil {
		return run.Outcome{}, err
	}
	current := maps.Clone(dst.RuleDigests)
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
	if op.Change == "fallback" && *v.Enabled && v.Content == op.Content {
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
	enabled := op.Change == "activate" || op.Change == "fallback"
	var body any
	switch op.Change {
	case "stage-handoff":
		if op.Tier != "free" || !v.Default || !*v.Enabled || op.Event != "schedule-start" && op.Event != "schedule-end" {
			return run.Outcome{}, errors.New("the Free-tier handoff default differs from the reviewed rule")
		}
		b, err := op.body(dst)
		if err != nil {
			return run.Outcome{}, err
		}
		body = b
	case "activate", "retire", "fallback":
		if op.Change == "activate" && (!v.Ready || !op.matchesDelivery(v)) {
			return run.Outcome{}, errors.New("verify all staged contacts and steps before activation")
		}
		if op.Change != "activate" && (!v.Default || len(op.ActiveRules) == 0) {
			return run.Outcome{}, errors.New("default replacement has not been verified")
		}
		patch := map[string]any{"enabled": enabled, "name": op.Name, "actionType": op.Event}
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
	op, dst, v, err := s.editState(ctx, it)
	if err != nil {
		return run.Lookup{}, err
	}
	found := false
	switch op.Change {
	case "stage-handoff":
		found = !*v.Enabled && v.Unrestricted && op.matchesDelivery(v) && v.Slug == op.Event
	case "fallback":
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
