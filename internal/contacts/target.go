package contacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
)

type targetInventory struct {
	RuleState        string
	SortedReminders  bool
	HasPrimaryEmail  bool
	NewAlertID       string
	AlertRuleEnabled map[string]bool
	protectedRuleID  string // Set from a prior run’s mapping when planning.
	Existing         map[string][]existingContact
	// Keyed fingerprints detect edits without retaining rules' conditions or destinations.
	RuleDigests  map[string]string
	Rules        map[string]ruleView
	liveRules    []opsRule
	liveContacts []opsContact
}
type existingContact struct {
	ID      string
	Match   string
	Enabled *bool
}
type opsContact struct {
	ID, Method, To string
	ApplyOrder     *int
	Status         struct{ Enabled *bool }
}
type opsRule struct {
	ID, Name, ActionType string
	Order                *int `json:",omitempty"`
	Enabled              *bool
	Criteria             struct {
		Type       string
		Conditions []json.RawMessage
		Query      string
	}
	Repeat           *struct{ Enabled bool }
	TimeRestriction  json.RawMessage
	Schedules        []json.RawMessage
	NotificationTime []string
	Steps            []struct {
		Contact   struct{ Method, To string }
		SendAfter *int
		Enabled   *bool
	}
}

var defaultNames = map[string]string{
	"create-alert":          "New Alert",
	"acknowledged-alert":    "Acknowledged Alert",
	"closed-alert":          "Closed Alert",
	"assigned-alert":        "Assigned Alert",
	"add-note":              "Add Note",
	"schedule-start":        "Schedule Start",
	"schedule-end":          "Schedule End",
	"incoming-call-routing": "Incoming Call Routing",
}

// The API does not mark defaults. Preserve partial or unfamiliar sets: they
// may represent a user who deliberately removed or changed a default.
func classifyRules(rules []opsRule, primary string) string {
	if len(rules) == 0 {
		return "empty"
	}
	if len(rules) != len(defaultNames) || primary == "" {
		return "custom"
	}
	seen := map[string]bool{}
	for _, r := range rules {
		name, known := defaultNames[r.ActionType]
		if !known || seen[r.ActionType] || name != r.Name || r.Enabled == nil || !*r.Enabled {
			return "custom"
		}
		if !defaultContents(r, primary) {
			return "custom"
		}
		seen[r.ActionType] = true
	}
	return "defaults"
}

func defaultContents(r opsRule, primary string) bool {
	if primary == "" || defaultNames[r.ActionType] == "" || r.Name != defaultNames[r.ActionType] {
		return false
	}
	restricted := len(r.TimeRestriction) > 0 && string(r.TimeRestriction) != "null"
	if r.Criteria.Type != "match-all" || len(r.Criteria.Conditions) > 0 || r.Criteria.Query != "" || restricted ||
		len(r.Schedules) > 0 || (r.Repeat != nil && r.Repeat.Enabled) || len(r.Steps) != 1 {
		return false
	}
	handoff := r.ActionType == "schedule-start" || r.ActionType == "schedule-end"
	if handoff && !slices.Equal(r.NotificationTime, []string{"just-before"}) || !handoff && len(r.NotificationTime) > 0 {
		return false
	}
	step := r.Steps[0]
	if step.Enabled == nil || !*step.Enabled || step.Contact.Method != "email" || !strings.EqualFold(step.Contact.To, primary) {
		return false
	}
	// JSM reports a delay only for New Alert and Assigned Alert.
	requiresDelay := r.ActionType == "create-alert" || r.ActionType == "assigned-alert"
	if (requiresDelay && step.SendAfter == nil) || (step.SendAfter != nil && *step.SendAfter != 0) {
		return false
	}
	return true
}

func (s *Step) readTarget(ctx context.Context, u identity) (*targetInventory, error) {
	return s.readRuleTarget(ctx, u, true)
}

// Older saved plans hashed reminders in wire order. Use the same format as
// the reviewed snapshot when applying or reconciling one of those plans.
func (s *Step) readRuleTarget(ctx context.Context, u identity, sortedReminders bool) (*targetInventory, error) {
	if strings.TrimSpace(u.target) == "" {
		return nil, errors.New("verified mapping has no target account ID")
	}
	q := url.Values{"targetAccountId": {u.target}}
	contacts, err := ops.List[opsContact](ctx, s.ops, ops.ListRequest{Path: "/v1/users/contacts", Query: q})
	if err != nil {
		return nil, safeReadError("target user's JSM contacts", err)
	}
	rules, states, err := s.readAlertRules(ctx, u)
	if err != nil {
		return nil, err
	}
	out := &targetInventory{Existing: map[string][]existingContact{}, AlertRuleEnabled: states, SortedReminders: sortedReminders}
	primary := ""
	for _, c := range contacts {
		var value string
		switch c.Method {
		case "email":
			value = strings.ToLower(c.To)
			if c.ApplyOrder != nil && *c.ApplyOrder == 0 {
				primary = c.To
			}
		case "sms", "voice":
			country, num, ok := strings.Cut(c.To, "-")
			if ok {
				value = phoneKey(country, num)
			}
		case "":
			return nil, errors.New("target contact has no method")
		default:
			continue
		}
		if value == "" {
			return nil, errors.New("target contact destination could not be compared")
		}
		if !safeSegment(c.ID) {
			return nil, errors.New("target contact has no usable ID")
		}
		out.Existing[c.Method] = append(out.Existing[c.Method], existingContact{ID: c.ID, Match: s.match(u.source, c.Method, value), Enabled: c.Status.Enabled})
	}
	out.liveRules, out.liveContacts = rules, contacts
	out.RuleDigests = make(map[string]string, len(rules))
	out.Rules = make(map[string]ruleView, len(rules))
	for _, r := range rules {
		if _, dup := out.RuleDigests[r.ID]; dup || !safeSegment(r.ID) {
			// Contact previews can still classify rules supplied without IDs.
			out.RuleDigests = nil
			out.Rules = nil
			break
		}
		// Inserting a rule can renumber its siblings. Exclude it from the content fingerprint.
		r.Order = nil
		if sortedReminders {
			// Reminder order can vary between GETs. Delivery step order matters.
			slices.Sort(r.NotificationTime)
		}
		hash, err := s.ruleDigest(u, r)
		if err != nil {
			return nil, err
		}
		out.RuleDigests[r.ID] = hash
		view := summarizeRule(r, primary, contacts)
		r.Enabled = nil
		view.Content, err = s.ruleDigest(u, r)
		if err != nil {
			return nil, err
		}
		out.Rules[r.ID] = view
	}
	out.RuleState = classifyRules(rules, primary)
	// Recognize the same default after our PATCH. A user-disabled rule
	// still counts as custom when planning a new migration.
	for i, r := range rules {
		if r.ActionType != "create-alert" || r.Name != defaultNames["create-alert"] || r.Enabled == nil {
			continue
		}
		if out.RuleState == "defaults" {
			if !safeSegment(r.ID) {
				return nil, errors.New("default New Alert rule has no usable ID")
			}
			out.NewAlertID = r.ID
		} else if !*r.Enabled && safeSegment(r.ID) {
			enabled := true
			rules[i].Enabled = &enabled
			if classifyRules(rules, primary) == "defaults" {
				out.NewAlertID = r.ID
			}
			rules[i].Enabled = r.Enabled
		}
	}
	out.HasPrimaryEmail = primary != ""
	return out, nil
}

// Keep the create-alert IDs and their enabled state independently of the
// default fingerprint. A guard lookup only needs the rule it changed.
func (s *Step) readAlertRules(ctx context.Context, u identity) ([]opsRule, map[string]bool, error) {
	q := url.Values{"targetAccountId": {u.target}}
	rules, err := ops.List[opsRule](ctx, s.ops, ops.ListRequest{Path: "/v1/notification-rules", Query: q})
	if err != nil {
		return nil, nil, safeReadError("target user's JSM rules; check admin-on-behalf access", err)
	}
	states := make(map[string]bool)
	for _, rule := range rules {
		if rule.ActionType != "create-alert" || !safeSegment(rule.ID) || rule.Enabled == nil {
			continue
		}
		if _, duplicate := states[rule.ID]; duplicate {
			return nil, nil, errors.New("duplicate target alert rule ID")
		}
		states[rule.ID] = *rule.Enabled
	}
	return rules, states, nil
}

// Only a recorded update identifies a disabled rule as ours. A user can edit
// the surrounding rules after that update; keep those rules classified as custom.
func (t *targetInventory) recognizeGuard(id string) {
	if enabled, found := t.AlertRuleEnabled[id]; found && !enabled {
		t.protectedRuleID = id
		if t.NewAlertID == id {
			t.RuleState = "protected"
		}
	}
}

func (s *Step) ruleDigest(u identity, r opsRule) (string, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return "", errors.New("could not compare notification rule")
	}
	digest := s.store.Cipher().Fingerprint("notification-rule/"+u.source, data)
	return fmt.Sprintf("%x", digest), nil
}
