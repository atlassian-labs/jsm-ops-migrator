package contacts

import (
	"cmp"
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

const notificationRuleType = "notification_rule"

type ruleStep struct {
	SourceRule string `json:"source_rule"`
	Contact    string `json:"contact"`
	Target     string `json:"target"`
	Method     string `json:"method"`
	Match      string `json:"match"`
	Minutes    int    `json:"minutes"`
}

type ruleWrite struct {
	User            string            `json:"user"`
	Account         string            `json:"account"`
	Tier            string            `json:"tier"`
	Name            string            `json:"name"`
	Event           string            `json:"event"`
	Order           *int              `json:"order,omitempty"`
	Times           []string          `json:"times,omitempty"`
	Steps           []ruleStep        `json:"steps"`
	Baseline        map[string]string `json:"baseline"`
	SortedReminders bool              `json:"sorted_reminders,omitempty"`
	EventOnly       bool              `json:"event_only,omitempty"`
	Change          string            `json:"change,omitempty"`
	Target          string            `json:"target,omitempty"`
	Content         string            `json:"content,omitempty"`
	ActiveRules     map[string]string `json:"active_rules,omitempty"`
}

func ruleKey(user, slug string) string { return "contacts/" + user + "/notification-rule/" + slug }

func isRuleCreate(it review.Item) bool {
	return it.Action == review.Create && it.PagerDuty != nil && it.PagerDuty.Type == notificationRuleType
}

func planRuleGroups(u identity, src sourceInventory, dst targetInventory, tier string, mapped func(review.Ref, string) (review.Ref, bool)) ([]review.Item, error) {
	prefix := "contacts/" + u.source + "/"
	if dst.RuleDigests == nil {
		return []review.Item{{Key: prefix + "rules", Action: review.Manual, Summary: "Refresh both sides in the current rule plan before continuing."}}, nil
	}
	contacts := map[string]contact{}
	for _, c := range src.Contacts {
		contacts[c.ID] = c
	}
	groups := map[string]*ruleWrite{}
	var items []review.Item
	var order []string
	missing := map[string][]string{}
	skipped := map[string]string{}
	contactRows, _, _ := planContacts(u, src, dst, tier, false, nil)
	for _, row := range contactRows {
		if row.Action == review.Skip {
			skipped[strings.TrimPrefix(row.Key, prefix+"contact/")] = row.Summary
		}
	}
	notes := map[string][]string{}
	for _, r := range src.Rules {
		var events []string
		switch r.Kind {
		case "high", "low":
			events = []string{"create-alert"}
		case "both":
			events = []string{"schedule-start", "schedule-end"}
		case "oncall":
			events = []string{"schedule-start"}
		case "offcall":
			events = []string{"schedule-end"}
		default:
			items = append(items, review.Item{Key: prefix + "rule/" + r.Kind + "/" + r.ID, Action: review.Skip, Summary: "This PagerDuty rule has no supported JSM equivalent."})
			continue
		}
		if tier == "free" && events[0] == "create-alert" {
			items = append(items, review.Item{Key: prefix + "rule/" + r.Kind + "/" + r.ID, Action: review.Skip, Summary: "Free does not support additional create-alert rules."})
			continue
		}
		c := contacts[r.ContactID]
		if c.Method == "" || skipped[r.ContactID] != "" {
			reason := skipped[r.ContactID]
			if reason == "" {
				reason = "The source contact is missing or unsupported."
			}
			if r.Kind == "high" || r.Kind == "low" {
				notes[r.Kind] = append(notes[r.Kind], "Omitted contact "+r.ContactID+". "+reason)
			}
			items = append(items, review.Item{Key: prefix + "rule/" + r.Kind + "/" + r.ID, Action: review.Skip, Summary: "Omit the step for contact " + r.ContactID + ". " + reason})
			continue
		}
		ref, known := mapped(review.Ref{Type: "contact", ID: c.ID}, "contact")
		live, err := dst.matching(c.Method, c.Match)
		ready := known && err == nil && live != nil && ref == *live && safeSegment(ref.ID)
		for _, event := range events {
			slug, name := r.Kind, "High urgency"
			minutes := r.Minutes
			var times []string
			var position *int
			if event == "create-alert" {
				n := 0
				if r.Kind == "low" {
					n = 1
					name = "Low urgency"
				}
				position = &n
			} else {
				slug = event + "-" + r.ID
				name = "PagerDuty " + event + " " + r.ID
				times = []string{advanceLabel(r.Minutes)}
				minutes = 0
				if tier == "free" {
					slug = event
					name = defaultNames[event]
				}
			}
			if event != "create-alert" && nearestAdvance(r.Minutes) != r.Minutes {
				notes[slug] = append(notes[slug], fmt.Sprintf("%s rounded from %d minutes to %d.", r.ID, r.Minutes, nearestAdvance(r.Minutes)))
			}
			op := groups[slug]
			if op == nil {
				op = &ruleWrite{User: u.source, Account: u.target, Tier: tier, Name: name, Event: event, Order: position, Times: times, Baseline: dst.RuleDigests, SortedReminders: dst.SortedReminders}
				groups[slug] = op
				order = append(order, slug)
			}
			if tier == "free" {
				op.Change = "free-handoff"
				if !slices.Contains(op.Times, times[0]) {
					op.Times = append(op.Times, times[0])
				}
				if ready && slices.ContainsFunc(op.Steps, func(step ruleStep) bool { return step.Target == ref.ID }) {
					continue
				}
			}
			if !ready && !slices.Contains(missing[slug], c.ID) {
				missing[slug] = append(missing[slug], c.ID)
			}
			op.Steps = append(op.Steps, ruleStep{r.ID, c.ID, ref.ID, c.Method, c.Match, minutes})
		}
	}
	// High and Low take explicit positions in this order; handoff rules have independent event types.
	slices.Sort(order)
	if tier != "free" {
		// Prefer an existing staged rule if another source reminder later rounds
		// to the same slot. A new source ID must not replace its recorded target.
		type slot struct{ event, target, time string }
		survivors := map[slot]string{}
		for _, slug := range order {
			op := groups[slug]
			if len(op.Times) == 0 || len(missing[slug]) != 0 {
				continue
			}
			k := slot{op.Event, op.Steps[0].Target, op.Times[0]}
			first := survivors[k]
			if first == "" {
				survivors[k] = slug
				continue
			}
			recorded := func(key string) bool {
				ref, ok := mapped(review.Ref{Type: notificationRuleType, ID: u.source + "/" + key}, notificationRuleType)
				_, exists := dst.Rules[ref.ID]
				return ok && exists
			}
			if recorded(slug) && !recorded(first) {
				first, slug = slug, first
				survivors[k] = first
			}
			notes[first] = append(notes[first], "Includes "+groups[slug].Steps[0].SourceRule+" at the same reminder.")
			notes[first] = append(notes[first], notes[slug]...)
			delete(groups, slug)
		}
	}
	var prior []string
	for _, slug := range order {
		op := groups[slug]
		if op == nil {
			continue
		}
		slices.SortFunc(op.Steps, func(a, b ruleStep) int {
			return cmp.Or(cmp.Compare(a.Minutes, b.Minutes), strings.Compare(a.SourceRule, b.SourceRule))
		})
		key := ruleKey(u.source, slug)
		if len(missing[slug]) > 0 {
			items = append(items, review.Item{Key: key, Action: review.Manual, Summary: "Review the contact mappings for " + strings.Join(missing[slug], ", ") + " before staging " + op.Name + "."})
			continue
		}
		action := review.Create
		var target *review.Ref
		if op.Change == "free-handoff" {
			id := dst.defaultID(op.Event)
			if ref, ok := mapped(review.Ref{Type: notificationRuleType, ID: u.source + "/" + slug}, notificationRuleType); ok && dst.Rules[ref.ID].Event == op.Event {
				id = ref.ID
			}
			if id == "" {
				items = append(items, review.Item{Key: key, Action: review.Manual, Summary: "No unique default " + op.Name + " rule is available for Free-tier handoff staging."})
				continue
			}
			op.Target = id
			op.Content = dst.Rules[id].Content
			action = review.Update
			target = &review.Ref{Type: notificationRuleType, ID: id}
			slices.Sort(op.Times)
		}
		raw, err := json.Marshal(op)
		if err != nil {
			return nil, err
		}
		details := make([]string, 0, len(op.Steps))
		for _, step := range op.Steps {
			details = append(details, fmt.Sprintf("%s %s after %d min", step.Method, step.Contact, step.Minutes))
		}
		summary := fmt.Sprintf("Create disabled rule %s (%s). Steps: %s.", op.Name, op.Event, strings.Join(details, ", "))
		if action == review.Update {
			summary = fmt.Sprintf("Replace the steps in %s with %s at activation, keeping handoff delivery enabled.", op.Name, strings.Join(details, ", "))
		}
		if op.Order != nil {
			summary += fmt.Sprintf(" Order %d.", *op.Order)
		}
		if len(op.Times) > 0 {
			summary += " Reminder times: " + strings.Join(op.Times, ", ") + "."
		}
		if len(notes[slug]) > 0 {
			summary += " " + strings.Join(notes[slug], " ")
		}
		if slug == "low" {
			summary += " Review the priority condition on High urgency before cutover."
		}
		items = append(items, review.Item{Key: key, Action: action, JSM: target, Summary: summary, Payload: raw,
			PagerDuty: &review.Ref{Type: notificationRuleType, ID: u.source + "/" + slug}, DependsOn: slices.Clone(prior)})
		prior = append(prior, key)
	}
	return items, nil
}

func advanceLabel(n int) string {
	switch nearestAdvance(n) {
	case 15:
		return "15-minutes-ago"
	case 60:
		return "1-hour-ago"
	case 1440:
		return "1-day-ago"
	default:
		return "just-before"
	}
}

func (s *Step) reviewedRule(it review.Item) (ruleWrite, identity, error) {
	var op ruleWrite
	if err := json.Unmarshal(it.Payload, &op); err != nil {
		return op, identity{}, errors.New("invalid reviewed notification rule")
	}
	u := identity{op.User, op.Account}
	if !slices.Contains(s.users, u) || !safeSegment(u.source) || u.target == "" || op.Baseline == nil || len(op.Steps) == 0 || op.Tier == "free" || op.Tier == "" {
		return op, u, errors.New("notification rule is missing its verified mapping or reviewed settings")
	}
	return op, u, s.checkTier(op.Tier)
}

type apiRuleContact struct {
	Method string `json:"method"`
	To     string `json:"to"`
}
type apiRuleStep struct {
	Contact   apiRuleContact `json:"contact"`
	SendAfter *int           `json:"sendAfter,omitempty"`
	Enabled   bool           `json:"enabled"`
}
type apiRule struct {
	Name       string            `json:"name"`
	ActionType string            `json:"actionType"`
	Enabled    bool              `json:"enabled"`
	Criteria   map[string]string `json:"criteria,omitempty"`
	Steps      []apiRuleStep     `json:"steps"`
	Order      *int              `json:"order,omitempty"`
	Times      []string          `json:"notificationTime,omitempty"`
}

// Only construct wire destinations from the target account's current contacts.
// The reviewed fingerprint and the recorded target ID must both still match.
func (op ruleWrite) body(dst *targetInventory) (apiRule, error) {
	body := apiRule{Name: op.Name, ActionType: op.Event, Criteria: map[string]string{"type": "match-all"}, Times: op.Times, Order: op.Order}
	for _, step := range op.Steps {
		ref, err := dst.matching(step.Method, step.Match)
		if err != nil || ref == nil || ref.ID != step.Target {
			return body, errors.New("reviewed contact changed; plan notification rules again")
		}
		i := slices.IndexFunc(dst.liveContacts, func(c opsContact) bool { return c.ID == step.Target && c.Method == step.Method })
		if i < 0 {
			return body, errors.New("reviewed contact is absent from the target account")
		}
		wire := apiRuleStep{Contact: apiRuleContact{step.Method, dst.liveContacts[i].To}, Enabled: true}
		if op.Event == "create-alert" {
			wire.SendAfter = &step.Minutes
		}
		body.Steps = append(body.Steps, wire)
	}
	return body, nil
}

func (s *Step) applyRule(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	op, u, err := s.reviewedRule(it)
	if err != nil {
		return run.Outcome{}, err
	}
	for _, key := range it.DependsOn {
		result := deps[key]
		if result.State != review.Done {
			return run.Outcome{Declined: true}, nil
		}
		if result.JSM == nil || result.JSM.Type != notificationRuleType {
			return run.Outcome{}, errors.New("preceding rule has no confirmed target ID")
		}
	}
	dst, err := s.waitForTarget(ctx, u, op.SortedReminders, func(dst *targetInventory) bool {
		for _, key := range it.DependsOn {
			if _, ok := dst.Rules[deps[key].JSM.ID]; !ok {
				return true
			}
		}
		return false
	})
	if err != nil {
		return run.Outcome{}, err
	}
	if err := s.checkRuleEligibility(ctx, u, *dst); err != nil {
		return run.Outcome{}, err
	}
	current, baseline := maps.Clone(dst.RuleDigests), maps.Clone(op.Baseline)
	for _, key := range it.DependsOn {
		id := deps[key].JSM.ID
		if prev := dst.Rules[id]; prev.Enabled == nil || *prev.Enabled {
			return run.Outcome{}, errors.New("a staged rule changed or is not visible; review the target rules")
		}
		delete(current, id)
		delete(baseline, id)
	}
	if current == nil || !maps.Equal(current, baseline) {
		return run.Outcome{}, errors.New("target notification rules changed; review a fresh plan")
	}
	body, err := op.body(dst)
	if err != nil {
		return run.Outcome{}, err
	}
	var answer struct{ ID string }
	res, err := s.ops.Write(ctx, ops.Write{Method: ops.MethodPost, Path: "/v1/notification-rules", Query: url.Values{"targetAccountId": {u.target}}, Body: body}, &answer)
	out := run.Outcome{Status: res.Status, RequestID: res.RequestID}
	if err == nil && safeSegment(answer.ID) {
		out.JSM = &review.Ref{Type: notificationRuleType, ID: answer.ID}
	}
	return out, writeError(err)
}

func (s *Step) lookupRule(ctx context.Context, it review.Item, deps run.Results) (run.Lookup, error) {
	op, u, err := s.reviewedRule(it)
	if err != nil {
		return run.Lookup{}, err
	}
	dst, err := s.readRuleTarget(ctx, u, op.SortedReminders)
	if err != nil {
		return run.Lookup{}, err
	}
	body, err := op.body(dst)
	if err != nil {
		return run.Lookup{}, err
	}
	known := maps.Clone(op.Baseline)
	for _, key := range it.DependsOn {
		result := deps[key]
		if result.State == review.Done && result.JSM != nil && result.JSM.Type == notificationRuleType {
			known[result.JSM.ID] = ""
		}
	}
	var found *review.Ref
	for _, r := range dst.liveRules {
		if _, existed := known[r.ID]; existed {
			continue
		}
		// An unexplained new rule could be our create after a concurrent edit.
		if found != nil || !safeSegment(r.ID) || r.Name != op.Name || r.ActionType != op.Event || !body.matches(r) {
			return run.Lookup{}, nil
		}
		found = &review.Ref{Type: notificationRuleType, ID: r.ID}
	}
	if found == nil {
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	}
	return run.Lookup{Outcome: run.LookupFound, JSM: found}, nil
}

func (body apiRule) matches(r opsRule) bool {
	if r.Enabled == nil || *r.Enabled || r.Criteria.Type != "match-all" || len(r.Criteria.Conditions) > 0 || r.Criteria.Query != "" ||
		len(r.Schedules) > 0 || (r.Repeat != nil && r.Repeat.Enabled) || (len(r.TimeRestriction) > 0 && string(r.TimeRestriction) != "null") ||
		!slices.Equal(r.NotificationTime, body.Times) || len(r.Steps) != len(body.Steps) {
		return false
	}
	for i, step := range r.Steps {
		want := body.Steps[i]
		if step.Enabled == nil || !*step.Enabled || step.Contact.Method != want.Contact.Method || step.Contact.To != want.Contact.To {
			return false
		}
		if want.SendAfter != nil && (step.SendAfter == nil || *step.SendAfter != *want.SendAfter) {
			return false
		}
		if want.SendAfter == nil && step.SendAfter != nil && *step.SendAfter != 0 {
			return false
		}
	}
	return true
}
