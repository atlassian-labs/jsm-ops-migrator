package escalations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// payload is the escalation an item creates, as the plan fixed it. The name
// is chosen when the plan is made, so that a lookup can find the escalation
// by it, and the rules hold PagerDuty users, not accounts (see rulePayload).
type payload struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Team is the team that gets the escalation, or empty for a global one.
	Team   string         `json:"team,omitempty"`
	Rules  []rulePayload  `json:"rules"`
	Repeat *repeatPayload `json:"repeat,omitempty"`
	// JSMPlan is the site's JSM plan the item was planned for, which decided
	// where the escalation goes and whether it may repeat.
	JSMPlan string `json:"jsm_plan"`
}

// The create as JSM Operations takes it.
type (
	createRequest struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		Rules       []ruleRequest  `json:"rules"`
		Enabled     bool           `json:"enabled"`
		Repeat      *repeatRequest `json:"repeat,omitempty"`
	}
	ruleRequest struct {
		Condition  string    `json:"condition"`
		NotifyType string    `json:"notifyType"`
		Delay      int       `json:"delay"`
		Recipient  recipient `json:"recipient"`
	}
	recipient struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	repeatRequest struct {
		WaitInterval         int  `json:"waitInterval"`
		Count                int  `json:"count"`
		ResetRecipientStates bool `json:"resetRecipientStates"`
		CloseAlertAfterAll   bool `json:"closeAlertAfterAll"`
	}
)

const (
	// ruleCondition makes a rule notify while the alert is not acknowledged,
	// which is when PagerDuty stops escalating an incident.
	ruleCondition = "if-not-acked"
	// ruleNotify notifies the rule's recipient itself.
	ruleNotify = "default"
)

var errInvalid = errors.New("invalid escalation in plan")

// payloadOf reads the escalation the item creates.
func payloadOf(it review.Item) (payload, error) {
	var p payload
	if err := json.Unmarshal(it.Payload, &p); err != nil || it.Action != review.Create ||
		p.Name == "" || len(p.Rules) == 0 || (p.Team != "" && !segment(p.Team)) {
		return payload{}, messages.ValidationFailed(errInvalid)
	}
	return p, nil
}

// request is the create of p with the account of every user, as the users
// items the item depends on gave it, and the PagerDuty users who have none
// in this run: left out by the admin, or with an item that failed or made
// no call.
func (p payload) request(deps run.Results) (createRequest, []string) {
	req := createRequest{Name: p.Name, Description: p.Description, Enabled: true}
	var missing []string
	for _, r := range p.Rules {
		// A user the admin left out ends done without an account.
		res := deps[userKey(r.User)]
		if res.State != review.Done || res.JSM == nil || res.JSM.Type != userKind || res.JSM.ID == "" {
			missing = append(missing, r.User)
			continue
		}
		rule := ruleRequest{Condition: ruleCondition, NotifyType: ruleNotify, Delay: r.Delay, Recipient: recipient{Type: userKind, ID: res.JSM.ID}}
		// Two PagerDuty users can have one account, which a rule names once.
		if !slices.Contains(req.Rules, rule) {
			req.Rules = append(req.Rules, rule)
		}
	}
	slices.Sort(missing)
	if p.Repeat != nil {
		req.Repeat = &repeatRequest{WaitInterval: p.Repeat.WaitInterval, Count: p.Repeat.Count}
	}
	return req, slices.Compact(missing)
}

// Apply makes the item's one call, which creates its escalation.
func (s Step) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	p, err := payloadOf(it)
	if err != nil {
		return run.Outcome{}, err
	}
	body, missing := p.request(deps)
	if len(missing) > 0 {
		// Whole or not at all: an escalation that leaves a target out looks
		// migrated until an incident needs that target.
		return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Warning, Code: "target_unavailable",
			Text: "These PagerDuty users have no verified Atlassian account in this run, so the escalation that notifies them was not created: " +
				listIDs(missing) + ". Plan again once they have one."}}}, nil
	}
	var answer struct {
		ID string `json:"id"`
	}
	res, err := s.Ops.Write(ctx, ops.Write{Method: ops.MethodPost, Path: escalationsPath(p.Team), Body: body}, &answer)
	out := run.Outcome{Status: res.Status, RequestID: res.RequestID}
	if err != nil {
		out.Messages = explain(err, p)
		return out, err
	}
	// Without an ID the engine looks the escalation up before it records
	// the link to it.
	if segment(answer.ID) {
		out.JSM = &review.Ref{Type: escalationRef, ID: answer.ID}
	}
	return out, nil
}

// explain says in the step's own words why JSM refused to create p, for the
// refusals it can tell apart. JSM's answer is read for what it is about and
// never quoted: it can repeat what was sent. A call whose outcome is unknown
// was not refused, so nothing is said of it.
func explain(err error, p payload) []messages.Message {
	var e *httperr.Error
	if !errors.As(err, &e) || errors.Is(err, httperr.ErrUnknownOutcome) {
		return nil
	}
	said := strings.ToLower(e.Body)
	global := p.Team == ""
	var code, text string
	switch {
	case e.Status == 400 && p.Repeat != nil && strings.Contains(said, "repeat") && strings.Contains(said, "plan"):
		code = "repeat_refused"
		text = "JSM refused the escalation because of its repeat, which this site's JSM plan does not include, so the escalation was not created. " +
			"State the site's plan with --jsm-plan and plan again."
	case e.Status == 402 && global:
		code = "global_refused"
		text = "This site's JSM plan does not include global escalations, so the escalation was not created. " +
			"Name the team that gets such escalations with --escalation-owner-team, and plan again."
	case e.Status == 409, e.Status == 422 && strings.Contains(said, "already exists"):
		code = "name_taken"
		text = fmt.Sprintf("JSM says an escalation named %s exists already, so this one was not created. "+
			"Plan again, which chooses a name that is free among the escalations it reads, or create the escalation by hand under another name.", nameIn(p.Name))
	case e.Status == 404 && !global:
		code = "team_without_operations"
		text = fmt.Sprintf("JSM did not find the Atlassian team %s among the teams that have Operations, so the escalation was not created. "+
			"Turn Operations on for the team, and plan again.", review.Quote(p.Team))
	case e.Status == 404:
		code = "global_unavailable"
		text = "This site does not take global escalations, so the escalation was not created. " +
			"Name the team that gets such escalations with --escalation-owner-team, and plan again."
	default:
		return nil
	}
	return []messages.Message{{Class: messages.Warning, Code: code, Text: text}}
}

// Lookup finds the escalation of a create that JSM did not answer, or
// answered without naming it. It is found by its name, which the plan chose
// to be free on the site. An escalation with exactly that name counts only
// when the read of JSM the plan was made from did not hold it, and only when
// it is the only such one: two of them cannot be told apart.
func (s Step) Lookup(ctx context.Context, it review.Item, _ run.Results, jsmAtPlan *discover.Snapshot) (run.Lookup, error) {
	p, err := payloadOf(it)
	if err != nil {
		return run.Lookup{}, err
	}
	if jsmAtPlan == nil {
		return run.Lookup{}, nil
	}
	listed, err := s.listEscalations(ctx, p.Team)
	if err != nil {
		return run.Lookup{}, err
	}
	var made []string
	for _, e := range listed {
		if e.Name != p.Name || !segment(e.ID) {
			continue
		}
		var before escalation
		existed, err := jsmAtPlan.Get(ctx, stepName, escalationKind, e.ID, &before)
		if err != nil {
			return run.Lookup{}, err
		}
		if !existed {
			made = append(made, e.ID)
		}
	}
	switch len(made) {
	case 0:
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	case 1:
		return run.Lookup{Outcome: run.LookupFound, JSM: &review.Ref{Type: escalationRef, ID: made[0]}}, nil
	}
	return run.Lookup{}, nil
}

// CheckItemConfig refuses a reviewed plan when the JSM plan stated now
// differs from the one it was made for in what it has: JSM Free has neither
// global escalations nor repeat, so the item would go elsewhere, or not be
// planned at all. A command that states no JSM plan checks the items too,
// and is not refused for it.
func (s Step) CheckItemConfig(it review.Item) error {
	p, err := payloadOf(it)
	if err != nil {
		return err
	}
	if s.JSMPlan != "" && (p.JSMPlan == freePlan) != (s.JSMPlan == freePlan) {
		return fmt.Errorf("the reviewed escalations were planned for the JSM plan %q, and the current JSM plan is %q; use --jsm-plan %s or plan again", p.JSMPlan, s.JSMPlan, p.JSMPlan)
	}
	return nil
}
