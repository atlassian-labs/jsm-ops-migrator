package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// The documents of the step's changes, and of the read that looks at one
// service.
const (
	createMutation = `mutation CreateService($input: CreateDevOpsServiceInput!) {
	createDevOpsService(input: $input) {
		success
		errors { message extensions { statusCode errorType } }
		service { id }
	}
}`
	ownerMutation = `mutation SetServiceOwner($input: CreateDevOpsServiceAndOpsgenieTeamRelationshipInput!) {
	createDevOpsServiceAndOpsgenieTeamRelationship(input: $input) {
		success
		errors { message extensions { statusCode errorType } }
	}
}`
	deleteMutation = `mutation DeleteService($input: DeleteDevOpsServiceInput!) {
	deleteDevOpsService(input: $input) {
		success
		errors { message extensions { statusCode errorType } }
	}
}`
	serviceQuery = `query Service($id: ID!) {
	devOpsService(id: $id) { id opsgenieTeamRelationship { opsgenieTeam { id url } } }
}`
)

// identityTeam is the ARI that names a JSM team among a service's
// responders. The owner is named by another ARI, the Opsgenie team's.
func identityTeam(jsmTeam string) string { return "ari:cloud:identity::team/" + jsmTeam }

// CheckItemConfig refuses a plan's call for a site whose plan is stated as
// JSM Free now, and for a site that answered apply's pre-flight check that
// its plan has no services. Such a plan was made while the site had
// services, or was stated to: one made for JSM Free has no call.
//
// The engine asks before a run is started, about every call of the plan, so
// the plan is not used up on calls that cannot succeed, and nothing is
// written before the first of them fails. It asks before a run is resumed,
// about the calls that run has no result for: a run whose calls for
// services all have theirs has nothing left that the site's plan could
// refuse, and has to end before a new plan can be made.
// And it asks, about every call, before the user mappings of the plan are
// reviewed, so that nobody reviews a plan that apply then refuses. That
// review makes no check of the site's services, so only the stated plan
// stops it.
//
// Only the stated plan stops a resume. What is stated can be stated
// otherwise, so that refusal leaves a way to end the run. The site's answer
// cannot be changed from here, and no other command ends a run, so resume
// is not told the answer: it sends the call, and a refusal is recorded as
// failed with its item. A create that was sent and has no result is not
// sent again. Its lookup cannot read the services of such a site, so it
// stays unknown, and its run unfinished, until the site answers again.
//
// A run that is unfinished keeps plan from running, so the text about the
// stated plan names the way that is open to apply and resume alike first,
// and each text names a new plan only as what it would hold.
func (s Step) CheckItemConfig(review.Item) error {
	switch {
	case s.free():
		return fmt.Errorf("it has calls for services, and the site's plan is stated as JSM Free now, which has no services; "+
			"state the plan the site has with %s; a plan made while the site is stated as JSM Free lists each service to create by hand", jsmPlanFlag)
	case s.NotInPlan:
		return fmt.Errorf("it has calls for services, and the site answered that its plan has no services; "+
			"apply it once the site has services again; "+
			"if the site is on JSM Free, a plan made with %s free lists each service to create by hand", jsmPlanFlag)
	}
	return nil
}

// Apply makes the call of one item: it creates a service, or gives the
// service the item before it created its owner.
func (s Step) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	switch {
	case it.Action != review.Create || it.PagerDuty == nil:
	case it.Key == serviceKey(it.PagerDuty.ID):
		return s.applyCreate(ctx, it)
	case it.Key == ownerKey(it.PagerDuty.ID):
		return s.applyOwner(ctx, it, deps)
	}
	return run.Outcome{}, errors.New("the services step has no call for this item")
}

func (s Step) applyCreate(ctx context.Context, it review.Item) (run.Outcome, error) {
	var c creation
	if err := json.Unmarshal(it.Payload, &c); err != nil || c.Name == "" {
		return run.Outcome{}, errors.New("the plan's item does not say which service to create")
	}
	input := map[string]any{
		"cloudId": s.CloudID, "name": c.Name,
		"serviceTier": map[string]any{"level": tier},
		"serviceType": map[string]any{"key": softwareService},
	}
	if c.Description != "" {
		input["description"] = c.Description
	}
	if c.Team != "" {
		input["properties"] = []any{map[string]any{"key": "responders", "value": map[string]any{"teams": []string{identityTeam(c.Team)}}}}
	}
	var data struct {
		Create struct {
			graphql.Payload
			Service *struct {
				ID string `json:"id"`
			} `json:"service"`
		} `json:"createDevOpsService"`
	}
	res, err := s.Graph.Create(ctx, graphql.CreateService, createMutation, map[string]any{"input": input}, &data)
	out := run.Outcome{RequestID: res.RequestID}
	if err == nil {
		err = data.Create.Err()
	}
	if err != nil {
		return out, err
	}
	svc := data.Create.Service
	if svc == nil || !plainID(svc.ID) {
		// The answer says that the create was made and does not name the
		// service. A service is found by its name only, and a lookup never
		// takes one for the run's own on its name (lookupService), so held
		// as acknowledged this create could never end. Without a receipt
		// it is a call with an unknown outcome, which the operator can
		// leave to a new plan once the lookup has had its say.
		return out, fmt.Errorf("the create answered without naming the service it made: %w", httperr.ErrUnknownOutcome)
	}
	// The API answers 200 to a create it refused too, so the status is a
	// receipt for the create only now that the payload names what it made.
	out.Status = res.Status
	out.JSM = &review.Ref{Type: refService, ID: svc.ID}
	return out, nil
}

// ownedService is the ARI of the service the item gives its owner: the one
// the item before it created, or linked.
func ownedService(it review.Item, deps run.Results) (string, bool) {
	r := deps[serviceKey(it.PagerDuty.ID)]
	if r.State != review.Done || r.JSM == nil || r.JSM.Type != refService {
		return "", false
	}
	return r.JSM.ID, true
}

func (s Step) applyOwner(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	var o ownership
	if err := json.Unmarshal(it.Payload, &o); err != nil || o.Team == "" || o.OpsgenieTeam == "" {
		return run.Outcome{}, errors.New("the plan's item does not say which team owns the service")
	}
	service, ok := ownedService(it, deps)
	if !ok {
		return run.Outcome{Declined: true}, nil
	}
	if !o.Created {
		// The service is an earlier run's, and this call may be one that such
		// a run sent already, with an outcome that stayed unknown or that
		// the operator skipped. A call is not sent again without a look at
		// whether it took effect, and the plan's read can be older than what
		// happened to the service since, so the service is read first.
		now, err := s.readOwner(ctx, service)
		note := func(class messages.Class, code, text string) []messages.Message {
			return []messages.Message{{Class: class, Code: code, Text: text}}
		}
		switch {
		case err != nil && ctx.Err() != nil:
			// The run was stopped during the read, so no call was sent. Returned
			// as an error, this would be held as a call that may have taken
			// effect, which only a skip by the operator ends.
			return run.Outcome{Declined: true, Messages: note(messages.Information, "owner_not_sent",
				"The run was stopped while the JSM service was read, so its owner call was not sent. A new plan can plan the call again.")}, nil
		case err != nil:
			return run.Outcome{}, fmt.Errorf("reading the service before its owner is set: %w", err)
		case !now.exists:
			// The next plan may link the PagerDuty service to another JSM
			// service of its name, so the text does not promise a create.
			return run.Outcome{Declined: true, Messages: note(messages.Information, "service_gone",
				"The site no longer has the JSM service, so its owner team was not set. A new plan plans the service again.")}, nil
		case now.owned && now.team == o.OpsgenieTeam:
			return run.Outcome{JSM: &review.Ref{Type: refTeam, ID: o.Team}, Messages: note(messages.Information, "owner_present",
				"The JSM service had this owner team already, so nothing was sent.")}, nil
		case now.owned:
			// The owner the service has by now is someone's choice, which the
			// run does not replace. Where the API does not name the team, it
			// may even be the planned one, so the text says no more than the
			// read does.
			owner := "Another team owns"
			if now.team == "" {
				owner = "A team that the site does not name owns"
			}
			return run.Outcome{Declined: true, Messages: note(messages.ManualTask, "owner_taken", fmt.Sprintf(
				"%s JSM service %s by now, so its owner team was not set and the service is left as it is. Check its owner in JSM, and change it there if it is not the team you want.",
				owner, review.Quote(service)))}, nil
		}
	}
	var data struct {
		Own graphql.Payload `json:"createDevOpsServiceAndOpsgenieTeamRelationship"`
	}
	res, err := s.Graph.Mutate(ctx, ownerMutation, map[string]any{"input": map[string]any{
		"cloudId": s.CloudID, "serviceId": service, "opsgenieTeamId": o.OpsgenieTeam,
	}}, &data)
	out := run.Outcome{RequestID: res.RequestID}
	if err == nil {
		err = data.Own.Err()
	}
	switch {
	case err == nil:
		out.Status = res.Status
		// The link from the PagerDuty service to its owner's JSM team, for
		// the steps that place what the service uses with that team.
		out.JSM = &review.Ref{Type: refTeam, ID: o.Team}
		return out, nil
	case errors.Is(err, httperr.ErrUnknownOutcome):
		// The owner may be set, and a service with its owner is as planned,
		// so the engine looks it up before anything else is done.
		return out, err
	case !o.Created:
		// Only a service this run created is deleted again, and only on the
		// plan's word that it does. An earlier run made this one, and what
		// uses it by now is not the run's to break.
		out.Messages = []messages.Message{{Class: messages.ManualTask, Code: "owner_not_made", Text: fmt.Sprintf(
			"The owner team could not be set. JSM service %s is left as it is: set its owner in JSM.", review.Quote(service))}}
		return out, err
	}
	out.Messages = s.rollBack(ctx, service)
	return out, err
}

// rollBack deletes a service the run created and could not give its owner,
// so that a run leaves no service half made: the site has it with its owner
// or not at all. It looks at the service before it deletes it, and leaves
// one that has an owner after all. A service it has to leave is not lost:
// the next plan offers the owner call again for a service a run created.
func (s Step) rollBack(ctx context.Context, service string) []messages.Message {
	kept := func(code, why string) []messages.Message {
		return []messages.Message{{Class: messages.ManualTask, Code: code, Text: fmt.Sprintf(
			"The owner team could not be set, and %s. JSM service %s is left as it is. Check it in JSM: a new plan plans the owner again for a service that has none.",
			why, review.Quote(service))}}
	}
	now, err := s.readOwner(ctx, service)
	switch {
	case err != nil:
		return kept("rollback_not_made", fmt.Sprintf("the service could not be read before deleting it (%v)", err))
	case !now.exists:
		return []messages.Message{{Class: messages.Information, Code: "service_gone",
			Text: "The owner team could not be set, and the site no longer has the JSM service. A new plan plans it again."}}
	case now.owned:
		return kept("rollback_not_made", "the service has an owner team all the same")
	}
	var data struct {
		Delete graphql.Payload `json:"deleteDevOpsService"`
	}
	_, err = s.Graph.Mutate(ctx, deleteMutation, map[string]any{"input": map[string]any{"id": service}}, &data)
	if err == nil {
		err = data.Delete.Err()
	}
	if err != nil {
		return kept("rollback_failed", fmt.Sprintf("the service could not be deleted (%v)", err))
	}
	return []messages.Message{{Class: messages.Information, Code: "rolled_back",
		Text: "The owner team could not be set, so the JSM service was deleted. A new plan plans it again."}}
}

// ownerState is who owns a service now.
type ownerState struct {
	// exists is false for a service the site does not have.
	exists bool
	// owned reports that a team owns the service; team is its Opsgenie
	// team's ARI, when the API names it.
	owned bool
	team  string
}

func (s Step) readOwner(ctx context.Context, service string) (ownerState, error) {
	var data struct {
		Service *struct {
			Owner *struct {
				Team *opsgenieTeam `json:"opsgenieTeam"`
			} `json:"opsgenieTeamRelationship"`
		} `json:"devOpsService"`
	}
	err := s.Graph.Query(ctx, serviceQuery, map[string]any{"id": service}, &data)
	switch {
	case errors.Is(err, httperr.ErrNotFound):
		return ownerState{}, nil
	case err != nil:
		return ownerState{}, err
	case data.Service == nil:
		return ownerState{}, nil
	}
	state := ownerState{exists: true, owned: data.Service.Owner != nil}
	if state.owned && data.Service.Owner.Team != nil {
		state.team = data.Service.Owner.Team.ID
	}
	return state, nil
}

// Lookup says whether a call whose outcome is unknown took effect.
func (s Step) Lookup(ctx context.Context, it review.Item, deps run.Results, jsmAtPlan *discover.Snapshot) (run.Lookup, error) {
	switch {
	case it.PagerDuty == nil:
	case it.Key == serviceKey(it.PagerDuty.ID):
		return s.lookupService(ctx, it, jsmAtPlan)
	case it.Key == ownerKey(it.PagerDuty.ID):
		return s.lookupOwner(ctx, it, deps)
	}
	return run.Lookup{}, errors.New("the services step has no call to look up for this item")
}

// lookupService says whether a create of a service took effect. It never
// says that it did. The API finds a service by its name only, and a service
// of the create's name that the run's JSM read did not hold may be what the
// create made, or what someone else made since: the name does not say which.
// Taken for the run's own, someone else's service would be given this owner,
// or deleted when the owner cannot be set. So the lookup says that nothing
// was made when the site has no such service, and otherwise that it cannot
// attribute the services it names. The engine then lets the operator leave
// the create to a new plan, which reads the site again and says what it can
// do with what it finds.
//
// The create's name is the one the service was created under, which is not
// its PagerDuty name where the operator gave it one: the item's payload
// carries it.
//
// A service of that name that the run's read already held is not what the
// create made: it was there before the run. The plan creates no service
// under a name its own read holds, so the read that holds one is a newer
// one that the run compares with, or the plan is one of a build that
// created a second service of a name on the operator's word.
func (s Step) lookupService(ctx context.Context, it review.Item, jsmAtPlan *discover.Snapshot) (run.Lookup, error) {
	var c creation
	if err := json.Unmarshal(it.Payload, &c); err != nil || c.Name == "" {
		return run.Lookup{}, errors.New("the plan's item does not say which service was created")
	}
	services, err := s.listServices(ctx, c.Name)
	if err != nil {
		return run.Lookup{}, err
	}
	var since []string
	for _, svc := range services {
		if !strings.EqualFold(svc.Name, c.Name) {
			continue
		}
		known := false
		if plainID(svc.ID) {
			if known, err = jsmAtPlan.Get(ctx, s.Name(), kindService, svc.ID, new(target)); err != nil {
				return run.Lookup{}, err
			}
		}
		if !known {
			since = append(since, svc.ID)
		}
	}
	if len(since) == 0 {
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	}
	return run.Lookup{Outcome: run.LookupUnattributed, Note: unattributed(since, c.Chosen)}, nil
}

// unattributed is why a lookup cannot say whether a create took effect: the
// site has services of the create's name that the run's JSM read did not
// hold, and the name is all that ties them to the create. The engine prints
// it with the item and adds how the item can be ended, so it says what there
// is to check in JSM and what a new plan does, in both cases.
//
// chosen reports that the operator named the service in --create-services.
// A new plan links no such service by a name, and creates none under a name
// the site has, so what the run made of it is kept only at the price of
// another name for the next create.
func unattributed(services []string, chosen bool) string {
	var named []string
	for _, id := range services {
		if plainID(id) {
			named = append(named, review.Quote(id))
		}
	}
	list := ""
	if len(named) == len(services) && len(named) <= maxListed {
		list = " (" + strings.Join(named, ", ") + ")"
	}
	const notLinked = "The service is in " + createFlag + ", and a plan links no such service by a name. "
	if len(services) == 1 {
		found := fmt.Sprintf("The site has a JSM service%s of this name that the JSM read this run compares with did not hold, and the name does not say "+
			"whether this create made it or someone else did. ", list)
		if chosen {
			return found + notLinked + "If this run made it, delete it in JSM, and a new plan creates the service again. " +
				"If someone else made it, leave it as it is: a new plan then asks for another name for the service."
		}
		return found + "If this run made it, keep it, and a new plan offers to link it by its name; " +
			"or delete it in JSM, and a new plan creates the service again. If someone else made it, leave it as it is."
	}
	found := fmt.Sprintf("The site has %d JSM services%s of this name that the JSM read this run compares with did not hold, and the name does not say "+
		"whether this create made one of them. ", len(services), list)
	if chosen {
		return found + notLinked + "Delete what this run made in JSM, and a new plan creates the service again. " +
			"Leave what someone else made as it is: while the site has a service of this name, a new plan asks for another name for the service."
	}
	return found + "Keep what this run made, and a new plan decides what to link; " +
		"or delete it in JSM, and a new plan creates the service again. Leave what someone else made as it is."
}

func (s Step) lookupOwner(ctx context.Context, it review.Item, deps run.Results) (run.Lookup, error) {
	var o ownership
	if err := json.Unmarshal(it.Payload, &o); err != nil || o.Team == "" || o.OpsgenieTeam == "" {
		return run.Lookup{}, errors.New("the plan's item does not say which team owns the service")
	}
	service, ok := ownedService(it, deps)
	if !ok {
		return run.Lookup{}, nil
	}
	now, err := s.readOwner(ctx, service)
	switch {
	case err != nil:
		return run.Lookup{}, err
	case !now.exists || !now.owned:
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	case now.team == o.OpsgenieTeam:
		return run.Lookup{Outcome: run.LookupFound, JSM: &review.Ref{Type: refTeam, ID: o.Team}}, nil
	case now.team != "":
		// Another team owns the service, so the effect of this call, this
		// team as the owner, is absent. The engine sends no create again on
		// that word; it lets the operator skip the item. "Cannot tell" would
		// hold the run until someone changed an owner that is not the run's
		// to change.
		return run.Lookup{Outcome: run.LookupNotFound}, nil
	}
	// The service has an owner that the API does not name. It may be this
	// call's team, so the answer is neither yes nor no. The engine reports
	// the reason with the item: without it the operator would be told to
	// check the call in JSM, and not what keeps the lookup from telling.
	return run.Lookup{Note: fmt.Sprintf("The site says that JSM service %s has an owner team and does not name it, so the lookup cannot tell "+
		"whether this call set it. Check the service's owner in JSM. A resume can tell once the site names the owner, or shows the service without one.",
		review.Quote(service))}, nil
}
