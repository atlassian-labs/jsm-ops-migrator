package escalations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
)

// payload is the escalation an item creates, as the plan fixed it. The name
// is chosen when the plan is made, so that a lookup can find the escalation
// by it. The rules identify their PagerDuty targets (see rulePayload).
type payload struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Team is the team that gets the escalation, where the plan knows its
	// ID. It is empty for a global escalation, and for one that goes to a
	// team the run creates (see TeamOf).
	Team string `json:"team,omitempty"`
	// TeamOf is the PagerDuty team whose Atlassian team gets the escalation:
	// the one that team's item creates or links in the same run. The team
	// is then taken from that item's result, because a team the run creates
	// has no ID when the plan is made.
	TeamOf    string                         `json:"team_of,omitempty"`
	Rules     []rulePayload                  `json:"rules"`
	Repeat    *repeatPayload                 `json:"repeat,omitempty"`
	Schedules map[string]schedules.Recipient `json:"schedules,omitempty"`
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
		p.Name == "" || len(p.Rules) == 0 || (p.Team != "" && !segment(p.Team)) || (p.TeamOf != "" && !segment(p.TeamOf)) {
		return payload{}, messages.ValidationFailed(errInvalid)
	}
	used := make(map[string]bool)
	for _, r := range p.Rules {
		if (r.User == "") == (r.Schedule == "") {
			return payload{}, messages.ValidationFailed(errInvalid)
		}
		if r.Schedule != "" {
			if !segment(r.Schedule) || !segment(p.Schedules[r.Schedule].ID) || !slices.Contains(it.DependsOn, schedules.RecipientKey(r.Schedule)) {
				return payload{}, messages.ValidationFailed(errInvalid)
			}
			used[r.Schedule] = true
		}
	}
	if len(used) != len(p.Schedules) {
		return payload{}, messages.ValidationFailed(errInvalid)
	}
	return p, nil
}

// request resolves each recipient from its dependency. Any missing target
// prevents both a create and adoption of a partial policy on recovery.
func (p payload) request(deps run.Results) (createRequest, []string) {
	req := createRequest{Name: p.Name, Description: p.Description, Enabled: true}
	var missing []string
	for _, r := range p.Rules {
		var to recipient
		if r.Schedule != "" {
			target := p.Schedules[r.Schedule]
			if !target.Verified(r.Schedule, deps) {
				missing = append(missing, "schedule "+r.Schedule)
				continue
			}
			to = recipient{Type: scheduleTarget, ID: target.ID}
		} else {
			// A user the admin left out ends done without an account.
			res := deps[userKey(r.User)]
			if res.State != review.Done || res.JSM == nil || res.JSM.Type != userKind || res.JSM.ID == "" {
				missing = append(missing, r.User)
				continue
			}
			to = recipient{Type: userKind, ID: res.JSM.ID}
		}
		rule := ruleRequest{Condition: ruleCondition, NotifyType: ruleNotify, Delay: r.Delay, Recipient: to}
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

// Apply confirms the active schedules before the single escalation write.
func (s Step) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	p, err := payloadOf(it)
	if err != nil {
		return run.Outcome{}, err
	}
	team, ok := p.destination(deps)
	if !ok {
		return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Warning, Code: "team_unavailable",
			Text: fmt.Sprintf("The policy's PagerDuty team %s got no Atlassian team with Operations in this run, so the escalation was not created in it. "+
				"See the team's items in this run. Plan again once the team is migrated.", review.Quote(p.TeamOf))}}}, nil
	}
	body, missing := p.request(deps)
	if len(missing) > 0 {
		// Whole or not at all: an escalation that leaves a target out looks
		// migrated until an incident needs that target.
		return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Warning, Code: "target_unavailable",
			Text: "These PagerDuty targets have no verified recipient in this run, so the escalation was not created: " +
				listIDs(missing) + ". Resolve the user or schedule checks and plan again."}}}, nil
	}
	if len(body.Rules) > maxRules {
		// The plan counted with the accounts earlier runs gave. This run can
		// give a user another one, and JSM refuses a create over the limit.
		return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Warning, Code: "too_many_rules",
			Text: fmt.Sprintf("With the Atlassian accounts this run verified, the escalation takes %s, and a JSM escalation holds at most %d, so it was not created. "+
				"Plan again: the next plan counts with these accounts.", count(len(body.Rules), "rule", "rules"), maxRules)}}}, nil
	}
	for _, id := range slices.Sorted(maps.Keys(p.Schedules)) {
		ok, err := p.Schedules[id].Check(ctx, s.Ops, id)
		if ctx.Err() != nil {
			// Returning the cancellation as a write error would make resume
			// look for a create that never reached JSM.
			return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Information, Code: "escalation_not_sent",
				Text: "The run stopped while checking schedule " + id + ". No escalation was sent. Make a fresh plan to try again."}}}, nil
		}
		if err != nil {
			return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Warning, Code: "schedule_read_failed",
				Text: "The JSM schedule for " + id + " could not be read. No escalation was created. Refresh JSM and plan again."}}}, nil
		}
		if !ok {
			return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Warning, Code: "target_unavailable",
				Text: "Could not confirm the enabled JSM schedule for " + id + ". No escalation was created. Check schedule access and ownership, refresh both sides and plan again."}}}, nil
		}
	}
	// A matching pair of empty timelines cannot page anyone. Check after
	// the last read, and only for new writes: lookup must still be able to
	// recognize a policy created before coverage expired.
	now := time.Now()
	if !slices.ContainsFunc(p.Rules, func(r rulePayload) bool {
		return r.User != "" || deps[schedules.RecipientKey(r.Schedule)].LastCoverageEnd.After(now)
	}) {
		return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.ManualTask, Code: "no_remaining_responders",
			Text: "No current or upcoming responder remains in the verified final timelines. No escalation was created. Review schedule coverage and plan again."}}}, nil
	}
	receipt, err := p.replacement(team, body, deps)
	if err != nil {
		return run.Outcome{}, err
	}
	var answer struct {
		ID string `json:"id"`
	}
	res, err := s.Ops.Write(ctx, ops.Write{Method: ops.MethodPost, Path: escalationsPath(team), Body: body, Create: ops.CreateEscalationPolicy}, &answer)
	out := run.Outcome{Status: res.Status, RequestID: res.RequestID}
	if err != nil {
		out.Messages = explain(err, p, team)
		return out, err
	}
	// Without an ID the engine looks the escalation up before it records
	// the link to it.
	if segment(answer.ID) {
		out.JSM = &review.Ref{Type: escalationRef, ID: answer.ID}
		if team != "" {
			receipt.ID = answer.ID
			out.Receipt, err = json.Marshal(receipt)
			if err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

// explain says in the step's own words why JSM refused to create p in team,
// or as a global escalation when team is empty, for the refusals it can tell
// apart. JSM's answer is read for what it is about and never quoted: it can
// repeat what was sent. A call whose outcome is unknown was not refused, so
// nothing is said of it.
func explain(err error, p payload, team string) []messages.Message {
	var e *httperr.Error
	if !errors.As(err, &e) || errors.Is(err, httperr.ErrUnknownOutcome) {
		return nil
	}
	said := strings.ToLower(e.Body)
	global := team == ""
	var code, text string
	switch {
	case e.Status == 400 && p.Repeat != nil && strings.Contains(said, "repeat") && strings.Contains(said, "plan"):
		code = "repeat_refused"
		text = "JSM refused the escalation because of its repeat, which this site's JSM plan does not include, so the escalation was not created. " +
			"State the site's plan with --jsm-plan and plan again."
	case e.Status == 402 && global:
		code = "global_refused"
		// The owner team alone is not enough: a site on JSM Free lists its
		// global escalations, so a plan that is not told the site is on it
		// sends the policy there again.
		text = "This site's JSM plan does not include global escalations, so the escalation was not created. " +
			"Only JSM Free has none: state it with --jsm-plan free, name the team that gets such escalations with --escalation-owner-team, and plan again."
	// JSM names no cause for a taken name: a site answered it with 422 and
	// only that the request conflicts with the current state of the entity.
	case e.Status == 409, e.Status == 422 && (strings.Contains(said, "already exists") || strings.Contains(said, "conflicts with the current state")):
		code = "name_taken"
		text = fmt.Sprintf("JSM refused the escalation named %s as a conflict with what the site holds, which is its answer to a name that is taken, so this one was not created. "+
			"Plan again, which chooses a name that is free among the escalations it reads, or create the escalation by hand under another name.", nameIn(p.Name))
	case e.Status == 404 && !global:
		code = "team_without_operations"
		text = fmt.Sprintf("JSM did not find the Atlassian team %s among the teams that have Operations, so the escalation was not created. "+
			"Turn Operations on for the team, and plan again.", review.Quote(team))
	case e.Status == 404:
		code = "global_unavailable"
		text = "This site does not take global escalations, so the escalation was not created. " +
			"Name the team that gets such escalations with --escalation-owner-team, and plan again."
	default:
		return nil
	}
	return []messages.Message{{Class: messages.Warning, Code: code, Text: text}}
}

// candidate is an escalation as JSM lists it, with the parts a create sets.
// They are kept as JSM gave them and read only of an escalation that has the
// create's name, so the others can be in a shape this build does not know.
type candidate struct {
	jsmEscalation
	Description json.RawMessage `json:"description"`
	Enabled     json.RawMessage `json:"enabled"`
	Rules       json.RawMessage `json:"rules"`
	Repeat      json.RawMessage `json:"repeat"`
}

// madeBy reports whether c is what the create req makes: enabled, with the
// same description, the same rules in any order, and the same repeat, every
// setting of it, or with none where req has none. The space around a
// description is not compared, because a site may not keep it. A site lists
// the repeat of an escalation that has none as null, and one without a count
// or a wait is off.
func (c candidate) madeBy(req createRequest) bool {
	var description string
	if len(c.Description) > 0 && json.Unmarshal(c.Description, &description) != nil ||
		strings.TrimSpace(description) != strings.TrimSpace(req.Description) {
		return false
	}
	var enabled bool
	var rules []ruleRequest
	if json.Unmarshal(c.Enabled, &enabled) != nil || !enabled || json.Unmarshal(c.Rules, &rules) != nil || len(rules) != len(req.Rules) {
		return false
	}
	for _, r := range req.Rules {
		if !slices.Contains(rules, r) {
			return false
		}
	}
	var repeat *repeatRequest
	if len(c.Repeat) > 0 && json.Unmarshal(c.Repeat, &repeat) != nil {
		return false
	}
	if repeat != nil && (repeat.Count == 0 || repeat.WaitInterval == 0) {
		repeat = nil
	}
	if repeat == nil || req.Repeat == nil {
		return repeat == nil && req.Repeat == nil
	}
	return *repeat == *req.Repeat
}

// Lookup finds the escalation of a create that JSM did not answer, or
// answered without naming it. It is found by its name, which the plan chose
// to be free on the site. An escalation with exactly that name counts only
// when the read of JSM the plan was made from did not hold it, and only when
// it is the only such one: two of them cannot be told apart. It also has to
// be what the create makes. One that is not was made by someone else since
// the plan, and the policy would be linked to it for good, so the lookup
// then says nothing, as it does of a create that was never sent: where the
// run could not verify the team or one of the recipients.
func (s Step) Lookup(ctx context.Context, it review.Item, deps run.Results, jsmAtPlan *discover.Snapshot) (run.Lookup, error) {
	p, err := payloadOf(it)
	if err != nil {
		return run.Lookup{}, err
	}
	team, ok := p.destination(deps)
	if jsmAtPlan == nil || !ok {
		return run.Lookup{}, nil
	}
	want, missing := p.request(deps)
	if len(missing) > 0 {
		return run.Lookup{}, nil
	}
	listed, err := ops.List[candidate](ctx, s.Ops, ops.ListRequest{Path: escalationsPath(team)})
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
		if existed {
			continue
		}
		if !e.madeBy(want) {
			return run.Lookup{}, nil
		}
		made = append(made, e.ID)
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
// global escalations nor repeat, and JSM Standard has no repeat, so the item
// would go elsewhere, or not be planned at all. A command that states no JSM
// plan checks the items too, and is not refused for it.
func (s Step) CheckItemConfig(it review.Item) error {
	p, err := payloadOf(it)
	if err != nil {
		return err
	}
	_, without := withoutRepeat[s.JSMPlan]
	if s.JSMPlan != "" && ((p.JSMPlan == freePlan) != (s.JSMPlan == freePlan) || without && p.Repeat != nil) {
		return fmt.Errorf("the reviewed escalations were planned for the JSM plan %q, and the current JSM plan is %q; use --jsm-plan %s or plan again", p.JSMPlan, s.JSMPlan, p.JSMPlan)
	}
	return nil
}
