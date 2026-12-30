package teams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	teamsapi "github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/teams"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// call is which of the step's calls an item makes.
type call int

const (
	callUnknown call = iota
	callCreate
	callMembers
	callOperations
)

// callOf reads an item's key: teams/<id> creates the team,
// teams/<id>/members/<n> adds a batch of members and teams/<id>/operations
// turns Operations on. A PagerDuty team ID is one path segment, so the parts
// never run together. It also returns the key of the team's own item, whose
// result names the Atlassian team.
func callOf(it review.Item) (call, string) {
	parts := strings.Split(it.Key, "/")
	if len(parts) < 2 || parts[0] != stepName || it.Action != review.Create {
		return callUnknown, ""
	}
	main := teamKey(parts[1])
	switch {
	case len(parts) == 2:
		return callCreate, main
	case len(parts) == 4 && parts[2] == "members":
		return callMembers, main
	case len(parts) == 3 && parts[2] == "operations":
		return callOperations, main
	}
	return callUnknown, ""
}

var errNotPlanned = errors.New("the teams step did not plan this item as one of its calls")

// Apply makes the item's one call.
func (s Step) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	switch kind, main := callOf(it); kind {
	case callCreate:
		return s.create(ctx, it)
	case callMembers:
		return s.addMembers(ctx, it, deps, main)
	case callOperations:
		return s.enable(ctx, it, deps, main)
	}
	return run.Outcome{}, errNotPlanned
}

func (s Step) create(ctx context.Context, it review.Item) (run.Outcome, error) {
	var p teamPayload
	if err := json.Unmarshal(it.Payload, &p); err != nil || p.Name == "" {
		return run.Outcome{}, messages.ValidationFailed(errors.New("invalid team in plan"))
	}
	// Invite-only: anyone in the organization can join, rename or delete an
	// open team, and deleting a team deletes its schedules.
	body := map[string]any{"displayName": p.Name, "description": p.Description, "teamType": typeMemberInvite}
	var answer struct {
		ID string `json:"teamId"`
	}
	res, err := s.Teams.CreateTeam(ctx, body, &answer)
	out := run.Outcome{Status: res.Status, RequestID: res.RequestID}
	if err != nil {
		return out, err
	}
	// Without an ID the engine looks the team up before it lets anything
	// depend on it.
	if id := teamID(answer.ID); segment(id) {
		out.JSM = teamRef(id)
	}
	return out, nil
}

// teamOf is the Atlassian team of the item's PagerDuty team: the one its
// own item created or links to.
func teamOf(deps run.Results, main string) (string, bool) {
	r := deps[main]
	if r.State != review.Done || r.JSM == nil || r.JSM.Type != teamKind || !segment(r.JSM.ID) {
		return "", false
	}
	return r.JSM.ID, true
}

func noTeam() run.Outcome {
	return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Warning, Code: "team_unavailable",
		Text: "The team's own item gave no Atlassian team, so this call was not made. See that item's entry."}}}
}

func verifiedAccount(r run.Result) string {
	if r.State == review.Done && r.JSM != nil && r.JSM.Type == userKind {
		return r.JSM.ID
	}
	return ""
}

// accounts are the verified Atlassian accounts of PagerDuty users, as the
// users items this item depends on gave them, and the users who have none
// in this run: left out by the admin, not ready yet, or failed.
func accounts(users []string, deps run.Results) (ids, dropped []string) {
	for _, u := range users {
		if id := verifiedAccount(deps[userKey(u)]); id != "" {
			ids = append(ids, id)
		} else {
			dropped = append(dropped, u)
		}
	}
	return ids, dropped
}

// members reads a team's current members.
func (s Step) members(ctx context.Context, team string) (map[string]bool, error) {
	listed, err := teamsapi.Members[struct {
		AccountID string `json:"accountId"`
	}](ctx, s.Teams, teamsapi.MembersRequest{Path: "/teams/" + team + "/members", Key: "results", First: batchSize})
	if err != nil {
		return nil, fmt.Errorf("reading the team's members: %w", err)
	}
	out := make(map[string]bool, len(listed))
	for _, m := range listed {
		out[m.AccountID] = true
	}
	return out, nil
}

// A cancelled prerequisite read leaves no write for resume to look up.
func notSent(out run.Outcome, code, reason string) run.Outcome {
	out.Declined = true
	out.Messages = append(out.Messages, messages.Message{Class: messages.Information, Code: code,
		Text: reason + " If the run is interrupted, run 'jsm-ops-migrator resume' to finish it. Then make a fresh plan to try again."})
	return out
}

func (s Step) addMembers(ctx context.Context, it review.Item, deps run.Results, main string) (run.Outcome, error) {
	var p membersPayload
	if err := json.Unmarshal(it.Payload, &p); err != nil || len(p.Users) == 0 || len(p.Users) > batchSize {
		return run.Outcome{}, messages.ValidationFailed(errors.New("invalid member batch in plan"))
	}
	team, ok := teamOf(deps, main)
	if !ok {
		return noTeam(), nil
	}
	ids, dropped := accounts(p.Users, deps)
	var out run.Outcome
	if len(dropped) > 0 {
		out.Messages = append(out.Messages, messages.Message{Class: messages.Information, Code: "members_dropped",
			Text: "These PagerDuty members have no verified Atlassian account in this run, so they were not added to the team: " + listIDs(dropped)})
	}
	if len(ids) == 0 {
		out.Declined = true
		return out, nil
	}
	current, err := s.members(ctx, team)
	if ctx.Err() != nil {
		return notSent(out, "members_not_sent", "The run stopped while checking team membership. No member add was sent."), nil
	}
	if err != nil {
		return out, err
	}
	var add []map[string]string
	for _, id := range ids {
		if !current[id] {
			add = append(add, map[string]string{"accountId": id})
		}
	}
	out.JSM = teamRef(team)
	if len(add) == 0 {
		out.Messages = append(out.Messages, messages.Message{Class: messages.Information, Code: "members_present",
			Text: "Every member of this batch was in the team already, so nothing was sent."})
		return out, nil
	}
	var answer struct {
		Members []json.RawMessage `json:"members"`
		Errors  []json.RawMessage `json:"errors"`
	}
	res, err := s.Teams.Write(ctx, teamsapi.Write{Method: teamsapi.MethodPost, Path: "/teams/" + team + "/members/add",
		Body: map[string]any{"members": add}}, &answer)
	out.Status, out.RequestID = res.Status, res.RequestID
	if err != nil {
		out.JSM = nil
		return out, err
	}
	if len(answer.Errors) > 0 {
		// A 200 that refused some members is not a receipt for the batch:
		// with the status kept, a resume would take the call as made.
		out.Status, out.JSM = 0, nil
		if len(answer.Members) == 0 && len(answer.Errors) >= len(add) {
			return out, fmt.Errorf("the Teams API refused every member in this batch (%d sent)", len(add))
		}
		return out, fmt.Errorf("the Teams API refused %d of the %d members sent: %w", len(answer.Errors), len(add), httperr.ErrPartial)
	}
	return out, nil
}

// A successful member add can take time to appear in the Teams list.
// Enabling Operations with a partial list would make the omissions permanent.
// Require all verified managers in the same read, never the union of reads.
func (s Step) waitForManagers(ctx context.Context, team, main string, managers []string, deps run.Results) (map[string]bool, []string, error) {
	const retries = 6 // 250 ms to 8 s, just under 16 s of waiting in all.
	for attempt := 0; ; attempt++ {
		current, err := s.members(ctx, team)
		if err != nil {
			return nil, nil, err
		}
		var missing []string
		canWait := true
		for i, user := range managers {
			if id := verifiedAccount(deps[userKey(user)]); id != "" && !current[id] {
				missing = append(missing, user)
				// The plan batches managers first, before apply drops unverified
				// users. One missing manager whose batch added nobody is enough
				// to prevent enablement, even if other adds are still appearing.
				batch := deps[membersKey(main, i/batchSize+1)]
				if batch.State != review.Done && !batch.Partial {
					canWait = false
				}
			}
		}
		if len(missing) == 0 || !canWait || attempt == retries {
			return current, missing, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After((250 * time.Millisecond) << attempt):
		}
	}
}

func (s Step) enable(ctx context.Context, it review.Item, deps run.Results, main string) (run.Outcome, error) {
	var p operationsPayload
	if err := json.Unmarshal(it.Payload, &p); err != nil {
		return run.Outcome{}, messages.ValidationFailed(errors.New("invalid Operations request in plan"))
	}
	team, ok := teamOf(deps, main)
	if !ok {
		return noTeam(), nil
	}
	// Teams that disallow additions have no batches. Only managers who
	// already belong to those teams can become admins.
	var expected []string
	if _, adding := deps[membersKey(main, 1)]; adding {
		expected = p.Admins
	}
	current, missing, err := s.waitForManagers(ctx, team, main, expected, deps)
	if ctx.Err() != nil {
		return notSent(run.Outcome{}, "operations_not_sent", "The run stopped while checking team membership. Operations was not requested."), nil
	}
	if err != nil {
		return run.Outcome{}, err
	}
	if len(missing) > 0 {
		return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.Warning, Code: "team_managers_missing",
			Text: "Operations was not turned on because these verified PagerDuty Team Managers are still missing from the Atlassian team: " +
				listIDs(missing) + ". Check the member batches and team membership, then plan again."}}}, nil
	}
	// JSM gives the team admin role only to an account that is a member
	// when it turns Operations on, and says nothing about one that is not.
	verified, _ := accounts(p.Admins, deps)
	var admins []string
	for _, id := range verified {
		if current[id] {
			admins = append(admins, id)
		}
	}
	var out run.Outcome
	note := func(class messages.Class, code, text string) {
		out.Messages = append(out.Messages, messages.Message{Class: class, Code: code, Text: text})
	}
	if missed := len(p.Admins) - len(admins); missed > 0 && len(admins) > 0 {
		note(messages.ManualTask, "team_admins_missed", fmt.Sprintf(
			"%d of this team's PagerDuty Team Managers could not be named team admin, because they are not members of the Atlassian team with a verified account. "+
				"Once they are members, make them team admins by hand in the team's Operations settings.", missed))
	}
	if len(admins) == 0 {
		operator, err := s.Operator(ctx)
		if ctx.Err() != nil {
			return notSent(out, "operations_not_sent", "The run stopped while looking up your account. Operations was not requested."), nil
		}
		if err != nil {
			return out, fmt.Errorf("finding the account that makes the calls: %w", err)
		}
		admins = []string{operator}
		if current[operator] {
			note(messages.ManualTask, "operator_is_team_admin",
				"No PagerDuty Team Manager of this team could be named team admin, so you are its team admin. Make someone else team admin before you leave the team.")
		} else {
			note(messages.ManualTask, "team_without_admin",
				"No PagerDuty Team Manager of this team is a member of the Atlassian team, and neither are you, so the team has no team admin. "+
					"An Operations admin must name one by hand in the team's Operations settings.")
		}
	}
	res, err := s.Ops.EnableOps(ctx, team, admins)
	out.RequestID = res.RequestID
	if err != nil {
		return out, err
	}
	if res.AlreadyEnabled {
		note(messages.ManualTask, "operations_already_on",
			"The team already had Operations, so its default schedule, escalation and routing rule stay as they are and no team admin was named. "+
				"Make its PagerDuty Team Managers team admins by hand in the team's Operations settings.")
	} else {
		// A read failure cannot undo the successful enablement. Keep the
		// result and explain why these defaults must be left alone.
		out.Receipt, err = s.captureDefaults(ctx, team, res.RequestID)
		if err != nil {
			note(messages.ManualTask, "team_defaults_unverified",
				"Operations is on. Keep the team's defaults. The migrator "+err.Error()+". Review them in JSM.")
		}
	}
	out.JSM = teamRef(team)
	return out, nil
}

// Lookup says whether a call whose outcome is unknown took effect.
func (s Step) Lookup(ctx context.Context, it review.Item, deps run.Results, jsmAtPlan *discover.Snapshot) (run.Lookup, error) {
	kind, main := callOf(it)
	if kind == callCreate {
		return s.lookupCreated(ctx, it, jsmAtPlan)
	}
	team, ok := teamOf(deps, main)
	if !ok {
		return run.Lookup{}, nil
	}
	switch kind {
	case callMembers:
		var p membersPayload
		if err := json.Unmarshal(it.Payload, &p); err != nil {
			return run.Lookup{}, messages.ValidationFailed(errors.New("invalid member batch in plan"))
		}
		ids, _ := accounts(p.Users, deps)
		if len(ids) == 0 {
			return run.Lookup{}, nil
		}
		current, err := s.members(ctx, team)
		if err != nil {
			return run.Lookup{}, err
		}
		for _, id := range ids {
			if !current[id] {
				return run.Lookup{Outcome: run.LookupNotFound}, nil
			}
		}
		return run.Lookup{Outcome: run.LookupFound, JSM: teamRef(team)}, nil
	case callOperations:
		enabled, err := s.enabled(ctx)
		if err != nil {
			return run.Lookup{}, err
		}
		if enabled[team] {
			return run.Lookup{Outcome: run.LookupFound, JSM: teamRef(team)}, nil
		}
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	}
	return run.Lookup{}, errNotPlanned
}

// lookupCreated finds the team a create made. The Teams API allows two
// teams with one name, so a team with the item's name counts only when it
// was not there when the plan was made, and only when it is the only such
// team: two of them cannot be told apart.
func (s Step) lookupCreated(ctx context.Context, it review.Item, jsmAtPlan *discover.Snapshot) (run.Lookup, error) {
	var p teamPayload
	if err := json.Unmarshal(it.Payload, &p); err != nil || p.Name == "" {
		return run.Lookup{}, messages.ValidationFailed(errors.New("invalid team in plan"))
	}
	listed, err := s.listTeams(ctx)
	if err != nil {
		return run.Lookup{}, err
	}
	var made []string
	for _, t := range listed {
		id := teamID(t.ID)
		if strings.TrimSpace(t.Name) != p.Name || !segment(id) {
			continue
		}
		var before targetTeam
		existed, err := jsmAtPlan.Get(ctx, stepName, teamKind, id, &before)
		if err != nil {
			return run.Lookup{}, err
		}
		if !existed {
			made = append(made, id)
		}
	}
	switch len(made) {
	case 0:
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	case 1:
		return run.Lookup{Outcome: run.LookupFound, JSM: teamRef(made[0])}, nil
	}
	return run.Lookup{}, nil
}
