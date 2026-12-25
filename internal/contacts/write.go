package contacts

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

// The reviewed plan binds the source destination to the target account without
// storing a usable email address or phone number. Only Apply resolves it.
type contactWrite struct {
	User          string    `json:"user"`
	Account       string    `json:"account"`
	Method        string    `json:"method,omitempty"`
	Match         string    `json:"match,omitempty"`
	Tier          string    `json:"tier,omitempty"`
	RuleID        string    `json:"rule_id,omitempty"`
	ReplaceAlerts bool      `json:"replace_alerts,omitempty"`
	Candidates    []contact `json:"candidates,omitempty"`
}

const defaultRuleType = "default_new_alert_rule"

func (s *Step) operation(it review.Item) (contactWrite, identity, error) {
	var op contactWrite
	if err := json.Unmarshal(it.Payload, &op); err != nil {
		return op, identity{}, errors.New("invalid contact plan payload")
	}
	u := identity{op.User, op.Account}
	if !safeSegment(u.source) || u.target == "" || !slices.Contains(s.users, u) {
		return op, u, fmt.Errorf("verified user mapping changed; review a fresh contact plan: %w", httperr.ErrInvalid)
	}
	switch it.Action {
	case review.Update:
		if it.PagerDuty != nil && *it.PagerDuty == (review.Ref{Type: "user", ID: u.source}) && it.JSM != nil && it.JSM.Type == defaultRuleType && safeSegment(op.RuleID) && op.RuleID == it.JSM.ID && len(op.Candidates) > 0 {
			return op, u, nil
		}
	case review.Create, review.Verify:
		if it.PagerDuty != nil && it.PagerDuty.Type == "contact" && safeSegment(it.PagerDuty.ID) && op.Match != "" && (op.Method == "email" || op.Method == "sms" || op.Method == "voice") {
			return op, u, nil
		}
	}
	return op, u, errors.New("invalid contact operation in reviewed plan")
}

func (s *Step) liveSourceContacts(ctx context.Context, u identity) ([]pdContact, error) {
	return readList[pdContact](ctx, s.pd, "/users/"+u.source+"/contact_methods", nil, "contact_methods")
}

func (s *Step) destination(u identity, contacts []pdContact, id, method, match string) (string, error) {
	var address string
	for _, raw := range contacts {
		if raw.ID != id {
			continue
		}
		c, value := s.decodeContact(u.source, raw)
		if address != "" || c.Skip != "" || c.Method != method || c.Match != match {
			return "", fmt.Errorf("PagerDuty contact changed; review a fresh contact plan: %w", httperr.ErrInvalid)
		}
		address = value
		if method == "email" {
			address = raw.Address
		}
	}
	if address == "" {
		return "", fmt.Errorf("reviewed PagerDuty contact is no longer available: %w", httperr.ErrInvalid)
	}
	return address, nil
}

func (t *targetInventory) matching(method, match string) (*review.Ref, error) {
	var ref *review.Ref
	for _, c := range t.Existing[method] {
		if c.Match != match {
			continue
		}
		if ref != nil {
			return nil, fmt.Errorf("multiple target contacts match the reviewed destination: %w", httperr.ErrInvalid)
		}
		ref = &review.Ref{Type: "contact", ID: c.ID}
	}
	return ref, nil
}

func (t *targetInventory) canAdd(method, tier string) error {
	switch {
	case method == "voice" && tier == "free":
		return errors.New("voice requires a paid JSM plan")
	case method == "email" && !t.HasPrimaryEmail:
		return errors.New("the target primary email is not visible; refresh the plan")
	case len(t.Existing[method]) >= 2:
		return errors.New("the target contact slots are full; refresh the plan")
	}
	return nil
}

func (s *Step) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	if isRuleEdit(it) {
		return s.applyRuleEdit(ctx, it, deps)
	}
	if isRuleCreate(it) {
		return s.applyRule(ctx, it, deps)
	}
	op, u, err := s.operation(it)
	if err != nil {
		return run.Outcome{}, err
	}
	for _, key := range it.DependsOn {
		if deps[key].State != review.Done {
			return run.Outcome{Declined: true}, nil
		}
	}
	if err := s.checkTier(op.Tier); err != nil {
		return run.Outcome{}, err
	}
	query := url.Values{"targetAccountId": {u.target}}
	if it.Action == review.Update {
		target, err := s.readTarget(ctx, u)
		if err != nil {
			return run.Outcome{}, err
		}
		return s.disableDefault(ctx, u, it, op, target, query)
	}
	source, err := s.liveSourceContacts(ctx, u)
	if err != nil {
		return run.Outcome{}, err
	}
	address, err := s.destination(u, source, it.PagerDuty.ID, op.Method, op.Match)
	if err != nil {
		return run.Outcome{}, err
	}
	if it.Action == review.Verify {
		if len(it.DependsOn) != 1 {
			return run.Outcome{}, fmt.Errorf("contact alias needs one reviewed create: %w", httperr.ErrInvalid)
		}
		ref := deps[it.DependsOn[0]].JSM
		if ref == nil || ref.Type != "contact" || !safeSegment(ref.ID) {
			return run.Outcome{}, fmt.Errorf("the completed create has no usable contact ID: %w", httperr.ErrInvalid)
		}
		return reusedContact(ref), nil
	}
	target, err := s.targetForCreate(ctx, u, op, deps)
	if err != nil {
		return run.Outcome{}, err
	}
	ref, err := target.matching(op.Method, op.Match)
	if err != nil {
		return run.Outcome{}, err
	}
	if ref != nil {
		return reusedContact(ref), nil
	}
	if err := target.canAdd(op.Method, s.tier); err != nil {
		return run.Outcome{}, err
	}
	if op.ReplaceAlerts {
		enabled, found := target.AlertRuleEnabled[op.RuleID]
		safeRule := found && !enabled
		if op.RuleID == "" {
			safeRule = target.RuleState == "empty" && s.tier != "free"
		}
		if !safeRule || (op.Tier == "" && s.tier == "free") {
			return run.Outcome{}, errors.New("the reviewed New Alert rule state changed; refresh the plan before creating this contact")
		}
		// Avoid asynchronous default steps while the migrated rules are being prepared.
		query.Set("addToDefaultRule", "false")
	}
	var answer struct {
		Data    struct{ ID string }
		Message string
	}
	result, err := s.ops.Write(ctx, ops.Write{Method: ops.MethodPost, Path: "/v1/users/contacts", Query: query, Body: map[string]string{"method": op.Method, "to": address}, Create: ops.CreateContact}, &answer)
	out := run.Outcome{Status: result.Status, RequestID: result.RequestID}
	if err != nil {
		return out, writeError(err)
	}
	if safeSegment(answer.Data.ID) {
		out.JSM = &review.Ref{Type: "contact", ID: answer.Data.ID}
	}
	if strings.Contains(strings.ToLower(answer.Message), "requires verification") {
		out.Messages = []messages.Message{{Class: messages.ManualTask, Code: "contact_verification_required", Text: "JSM requires the user to verify this contact before notification rules are activated."}}
	} else if op.Method == "sms" || op.Method == "voice" {
		out.Messages = []messages.Message{{Class: messages.ManualTask, Code: "check_phone_verification", Text: "Check verification in JSM before activating notification rules. The user completes any required phone verification."}}
	}
	if !op.ReplaceAlerts && (op.Method == "email" || op.Method == "voice") {
		out.Messages = append(out.Messages, messages.Message{Class: messages.Information, Code: "default_contact_step", Text: "JSM may add an immediate step to the default New Alert rule."})
	}
	return out, nil
}

func reusedContact(ref *review.Ref) run.Outcome {
	return run.Outcome{JSM: ref, Messages: []messages.Message{{Class: messages.Information, Code: "contact_reused", Text: "Reused the matching JSM contact."}}}
}

// CheckItemConfig catches a mismatched flag before a run consumes the plan.
func (s *Step) CheckItemConfig(it review.Item) error {
	var op contactWrite
	if err := json.Unmarshal(it.Payload, &op); err != nil {
		return errors.New("invalid contact plan payload")
	}
	return s.checkTier(op.Tier)
}

func (s *Step) checkTier(reviewed string) error {
	// Older accepted runs have no saved tier. They still use the live write checks.
	if reviewed != "" && reviewed != s.tier {
		return fmt.Errorf("reviewed JSM plan tier %q differs from the current tier %q; use --jsm-plan %s or review a fresh contact plan", reviewed, s.tier, reviewed)
	}
	return nil
}

// Allow time for this run's acknowledged PATCH to appear in JSM's rules list.
// A previously disabled rule, a different ID or a failed read gives no such assurance.
func (s *Step) targetForCreate(ctx context.Context, u identity, op contactWrite, deps run.Results) (*targetInventory, error) {
	guard := deps["contacts/"+u.source+"/disable-new-alert"]
	ownPatch := op.RuleID != "" && guard.State == review.Done && guard.JSM != nil && *guard.JSM == (review.Ref{Type: defaultRuleType, ID: op.RuleID})
	return s.waitForTarget(ctx, u, true, func(target *targetInventory) bool { return ownPatch && target.AlertRuleEnabled[op.RuleID] })
}

// Read again only while an acknowledged write is missing from the list.
func (s *Step) waitForTarget(ctx context.Context, u identity, sortedReminders bool, waiting func(*targetInventory) bool) (*targetInventory, error) {
	for attempt := 0; ; attempt++ {
		target, err := s.readRuleTarget(ctx, u, sortedReminders)
		if err != nil || attempt == 3 || !waiting(target) {
			return target, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After((250 * time.Millisecond) << attempt):
		}
	}
}

// Only disable delivery if both inventories still justify the reviewed
// change, including the alert rule to replace and the remaining slots.
func (s *Step) disableDefault(ctx context.Context, u identity, it review.Item, op contactWrite, target *targetInventory, query url.Values) (run.Outcome, error) {
	source, err := s.readSource(ctx, u)
	if err != nil {
		return run.Outcome{}, err
	}
	current, err := s.planUser(u, *source, *target)
	if err != nil {
		return run.Outcome{}, err
	}
	if !slices.ContainsFunc(current.Items, func(item review.Item) bool {
		if item.Key != it.Key || item.Action != review.Update || item.JSM == nil || *item.JSM != *it.JSM {
			return false
		}
		var fresh contactWrite
		return json.Unmarshal(item.Payload, &fresh) == nil && slices.Equal(fresh.Candidates, op.Candidates)
	}) {
		return run.Outcome{}, errors.New("the contacts or rules changed; review a fresh plan before disabling New Alert")
	}
	result, err := s.ops.Write(ctx, ops.Write{Method: ops.MethodPatch, Path: "/v1/notification-rules/" + it.JSM.ID, Query: query,
		Body: map[string]any{"actionType": "create-alert", "name": defaultNames["create-alert"], "enabled": false}}, nil)
	return run.Outcome{JSM: it.JSM, Status: result.Status, RequestID: result.RequestID}, writeError(err)
}

// Keep the error classification and write receipt that the journal needs,
// but never pass a response body or a free-form cause to the run report.
func writeError(err error) error {
	if err == nil {
		return nil
	}
	var e *httperr.Error
	if errors.As(err, &e) {
		clean := &httperr.Error{Family: e.Family, Method: e.Method, Path: e.Path, Status: e.Status, RequestID: e.RequestID, Kind: e.Kind}
		if errors.Is(e, httperr.ErrInvalid) && strings.Contains(strings.ToLower(e.Body), "disposable email") {
			clean.Cause = errors.New("JSM rejected a disposable email destination")
		}
		return clean
	}
	if errors.Is(err, httperr.ErrUnknownOutcome) {
		return httperr.ErrUnknownOutcome
	}
	return fmt.Errorf("contact write failed: %w", httperr.ErrRefused)
}

func (s *Step) Lookup(ctx context.Context, it review.Item, deps run.Results, before *discover.Snapshot) (run.Lookup, error) {
	if isRuleEdit(it) {
		return s.lookupRuleEdit(ctx, it)
	}
	if isRuleCreate(it) {
		return s.lookupRule(ctx, it, deps)
	}
	op, u, err := s.operation(it)
	if err != nil {
		return run.Lookup{}, err
	}
	if it.Action == review.Update {
		_, states, err := s.readAlertRules(ctx, u)
		if err != nil {
			return run.Lookup{}, err
		}
		enabled, found := states[op.RuleID]
		if !found {
			return run.Lookup{}, nil
		}
		if !enabled {
			return run.Lookup{Outcome: run.LookupFound, JSM: it.JSM}, nil
		}
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	}
	if before == nil {
		return run.Lookup{}, nil
	}
	var original inventory
	ok, err := before.Get(ctx, s.Name(), "inventory", u.source, &original)
	if err != nil || !ok || original.Account != u.target || original.Target == nil {
		return run.Lookup{}, err
	}
	prior, err := original.Target.matching(op.Method, op.Match)
	if err != nil || prior != nil {
		return run.Lookup{}, err
	}
	live, err := s.readTarget(ctx, u)
	if err != nil {
		return run.Lookup{}, err
	}
	ref, err := live.matching(op.Method, op.Match)
	if err != nil {
		return run.Lookup{}, err
	}
	if ref == nil {
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	}
	return run.Lookup{Outcome: run.LookupFound, JSM: ref}, nil
}
