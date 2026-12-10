package services

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"strings"
	"unicode"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// The types of the objects the step's items name. A PagerDuty team is
// linked to its JSM team by the step that migrates teams, under these same
// types on both sides; the owner of a service is found through that link.
const (
	refService = "service"
	refTeam    = "team"
)

// What every service is created as. PagerDuty has neither a tier nor a kind
// to read, so the customer adjusts both after the migration.
const (
	tier            = 3
	softwareService = "SOFTWARE_SERVICES"
)

// maxName is the longest name a JSM service takes, in UTF-16 code units,
// the smaller of the two ways the limit can be counted.
const maxName = 255

// maxListed keeps a message that lists services readable.
const maxListed = 20

// creation is the payload of the item that creates a service.
type creation struct {
	// Name is the name the service is created under: the one the operator
	// gave it, or else its PagerDuty name, cut to fit.
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Team is the ID of the JSM team that owns the service, which is
	// written as its responders too.
	Team string `json:"team,omitempty"`
	// Chosen reports that the operator named the service in
	// --create-services. A plan links no such service by a name, so what a
	// lookup tells the operator about a service of the create's name must
	// not promise that link (unattributed).
	Chosen bool `json:"chosen,omitempty"`
}

// ownership is the payload of the item that gives a service its owner.
type ownership struct {
	// Team is the owner's JSM team ID, and OpsgenieTeam the ARI the API
	// names that team by.
	Team         string `json:"team"`
	OpsgenieTeam string `json:"opsgenie_team"`
	// Created reports that the item this one depends on creates the
	// service in the same run. Only such a service is deleted again when
	// its owner cannot be set. One that an earlier run created, which the
	// item this one depends on only links, may be in use by now, and an
	// item that does not say is taken for that.
	Created bool `json:"created,omitempty"`
}

func serviceKey(id string) string { return "services/" + id }
func ownerKey(id string) string   { return "services/owner/" + id }

// links are the JSM objects earlier runs linked PagerDuty objects with.
type links interface {
	Find(pd review.Ref, jsmType string) (review.Ref, bool)
	All() iter.Seq[run.Mapping]
}

// The settings of plan that decide what a JSM read holds, as the operator
// names them.
const (
	onlyFlag    = "--only"
	jsmPlanFlag = "--jsm-plan"
)

// Plan plans one item for each PagerDuty service, and a second one for the
// owner of each service it creates.
func (s Step) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	sources, err := sourceServices(ctx, in.PagerDuty)
	if err != nil {
		return run.Planned{}, err
	}
	t, err := readTargets(ctx, in.JSM)
	if err != nil {
		return run.Planned{}, err
	}
	note, err := fieldsNote(ctx, in.PagerDuty)
	if err != nil {
		return run.Planned{}, err
	}
	return s.plan(sources, t, in.Mappings, note)
}

// planner collects what plan makes of the services.
type planner struct {
	run.Planned
	skipped []string
	inUse   map[string]int
	// read is the ID of the JSM read the plan is built from, and
	// teamLinkedAfter the JSM read that the link of each PagerDuty team is
	// newer than (run.Mapping.NewerThanJSMRead), by the team's ID.
	read            int64
	teamLinkedAfter map[string]int64
}

// stale reports that the JSM read is from before the run that linked team,
// so it cannot hold what that run did for the team: Operations that the run
// turned on are missing from it, and missing there is not missing on the
// site.
func (p *planner) stale(team string) bool {
	return p.read != 0 && p.read <= p.teamLinkedAfter[team]
}

// What the owner of a service waits for. The teams step links a PagerDuty
// team to its JSM team and turns Operations on for it in the run of a plan
// that migrates the team, so the texts name that run and do not send the
// operator to JSM to do by hand what a plan does. They promise nothing of
// the plan on hand: it may leave the team out or only list it.
const (
	teamNotLinked = "%s, is not linked to a JSM team yet. The run of a plan that migrates the team links it. " +
		"Run plan again after that run, so that the service is planned with its owner."
	teamWithoutOperations = "%s, is JSM team %s, and the JSM read lists no Operations for that team: only a team with Operations can own a service. " +
		"The run of a plan that migrates the team turns Operations on for it. " +
		"Run plan again after that run, or once you have turned Operations on for the team in JSM. " +
		"Where the plan reports the team as archived or deleted (team_link_gone), no plan migrates it until that is settled."
	teamReadStale = "%s, is JSM team %s, which an earlier run linked after the JSM read this plan uses was made, so the read cannot say whether the team has Operations by now. " +
		"Run plan again without " + onlyFlag + ", or with " + onlyFlag + " jsm, so that JSM is read again."
)

func (p *planner) note(class messages.Class, code, item, text string) {
	p.Messages = append(p.Messages, messages.Message{Class: class, Code: code, Item: item, Text: text})
}

// plan makes the items and the messages. fieldsNote is why the read lists
// no or not all custom field values, if it does not.
func (s Step) plan(sources []sourceService, t targets, linked links, fieldsNote string) (run.Planned, error) {
	p := &planner{inUse: map[string]int{}, read: t.read, teamLinkedAfter: map[string]int64{}}
	byName := map[string][]string{}
	for ari, svc := range t.services {
		if !svc.NameWithheld {
			byName[fold(svc.Name)] = append(byName[fold(svc.Name)], ari)
		}
	}
	for _, aris := range byName {
		slices.Sort(aris)
	}

	// What earlier runs made of the services. A JSM service stands for the
	// one PagerDuty service a run linked it to, so no other is linked to it,
	// whatever became of that PagerDuty service since: linked to another
	// while the first is left out or gone from PagerDuty, it would stand for
	// both once the first is back. And a service a run created is the step's
	// to finish, where one it only linked is someone else's and stays as it
	// is.
	//
	// created relies on two things: the item of a service is only ever a
	// create or a map, and a lookup never names a service for a create
	// (lookupService), so a link that an item's call ended with is to the
	// service that call made.
	//
	// The links come in no order. Of two to one JSM service, the one with
	// the smaller PagerDuty ID is the one a message names, so that the same
	// links give the same plan.
	claimed, created, linkedAfter := map[string]string{}, map[string]bool{}, map[string]int64{}
	for l := range linked.All() {
		if l.PagerDuty.Type == refService && l.JSM.Type == refService {
			if other := claimed[l.JSM.ID]; other == "" || l.PagerDuty.ID < other {
				claimed[l.JSM.ID] = l.PagerDuty.ID
			}
			created[l.PagerDuty.ID] = l.Called
			linkedAfter[l.PagerDuty.ID] = l.NewerThanJSMRead
		}
		if l.PagerDuty.Type == refTeam && l.JSM.Type == refTeam {
			p.teamLinkedAfter[l.PagerDuty.ID] = l.NewerThanJSMRead
		}
	}

	// The plan takes a JSM service's name for unique: Atlassian asks for a
	// name that is unique in the site's schema, and what a site answers to
	// a second service of a name was never seen. So two PagerDuty services
	// of one name are not both created, and neither can be told to be the
	// one a JSM service of that name stands for. A service counts under the
	// name a create of it would use (createName), so the operator can name
	// two services of one PagerDuty name apart, and a name given to one
	// service is not also used for another. The whole names decide that. A
	// name that is cut to fit is also compared as a create would send it,
	// and there only the service whose name is cut gives way: one that has
	// the name whole keeps what its name gives it.
	sameName, sameCut := map[string][]string{}, map[string][]string{}
	// current is the name of every service of the PagerDuty read, by ID.
	current := map[string]string{}
	for _, svc := range sources {
		current[svc.ID] = svc.Name
		if s.leftOut(svc) == "" && knownStatus(svc.Status) && svc.Name != "" {
			whole, name, _ := s.createName(svc)
			sameName[fold(whole)] = append(sameName[fold(whole)], svc.ID)
			sameCut[fold(name)] = append(sameCut[fold(name)], svc.ID)
		}
	}

	found := map[string]bool{}
	// unread counts the services that are not planned because the JSM read
	// holds none of the site's.
	unread := 0
	for _, svc := range sources {
		found[svc.ID] = true
		key := serviceKey(svc.ID)
		if len(svc.Fields) > 0 {
			p.note(messages.Information, fieldsNotMigrated, key, listFields(svc.Fields))
		}
		if svc.FieldsUnread != "" {
			p.note(messages.ManualTask, "custom_fields_not_read", key, fieldsNotRead(svc.FieldsUnread))
		}
		it := review.Item{Key: key, Action: review.Skip, PagerDuty: &review.Ref{Type: refService, ID: svc.ID}}
		whole, name, given := s.createName(svc)
		cut := name != whole
		existing, isLinked := linked.Find(*it.PagerDuty, refService)
		_, exists := t.services[existing.ID]
		// The JSM services of the same name: the ones the service can be
		// linked to, and a PagerDuty service another one already stands for.
		// Only the whole PagerDuty name counts: a name cut to fit or given by
		// the operator is what a create would use, and says nothing about a
		// service that has it already.
		var free []string
		var taken string
		for _, ari := range byName[fold(svc.Name)] {
			if other := claimed[ari]; other != "" && other != svc.ID {
				taken = other
			} else {
				free = append(free, ari)
			}
		}
		create := s.Choices.Create[svc.ID]
		// gone notes that the service's own link is to a JSM service the site
		// no longer has. Every case that then plans the service as one no run
		// has linked raises it: without it, a service the operator knows as
		// migrated is asked about again, and nothing says why.
		gone := func() {
			if isLinked && !exists {
				p.note(messages.Information, "linked_service_gone", key, "An earlier run linked this service to a JSM service that the site no longer has.")
			}
		}

		why := s.leftOut(svc)
		// A choice that names no team of the service is a mistake whatever
		// the plan does with the service: the steps that place what the
		// service uses get no owner from it (Links). Only a service that is
		// left out needs none, so the plan says it exactly where Links
		// reports a service as not left out.
		if _, code, problem := s.Choices.ownerOf(svc); code == ownerChoiceInvalid && why == "" {
			p.note(messages.Blocker, code, key, problem)
		}
		switch {
		case why != "":
			it.Summary = svc.title() + " is left out: " + why
			// What the operator left out needs no warning: it is their choice.
			if !s.Choices.Exclude[svc.ID] && !s.Choices.Defer[svc.ID] {
				p.skipped = append(p.skipped, svc.ID)
			}
		case !knownStatus(svc.Status):
			it.Action = review.Manual
			it.Summary = svc.title() + " is not migrated: PagerDuty reports a status for it that this build does not know."
			p.note(messages.ManualTask, "status_unknown", key, "Check the service in PagerDuty. A service that is enabled there can be created in JSM by hand.")
		case s.free():
			it.Action = review.Manual
			it.Summary = svc.title() + " is not migrated: services are not available on JSM Free. Create it by hand once the site's plan has services."
		case t.notRead:
			// Planned from such a read, every service would be one the site
			// lacks, and the plan would create the ones it has.
			it.Action = review.Manual
			it.Summary = svc.title() + " is not planned: the JSM read holds none of the site's services."
			unread++
		case isLinked && !exists && t.read != 0 && t.read <= linkedAfter[svc.ID]:
			// The read is from before the run that linked the service, so
			// it cannot hold a service that run created: missing here is
			// not gone from the site. Planned from it, the service would be
			// created a second time.
			it.Action = review.Manual
			it.Summary = svc.title() + " is not planned: the JSM read is older than the run that linked it."
			p.note(messages.Blocker, "jsm_read_older_than_link", key,
				"An earlier run linked this service to a JSM service after the JSM read this plan uses was made, so the read cannot say whether the site still has it. "+
					"Run plan again without --only, or with --only jsm, so that JSM is read again.")
		case isLinked && exists:
			it.Action, it.JSM = review.Map, &existing
			it.Summary = svc.title() + " is already migrated: an earlier run linked it to this JSM service." + leftInPagerDuty(svc.Settings)
			p.count(svc.Settings)
			owner, err := s.linkedOwner(p, it, svc, t, linked, created[svc.ID], t.read != 0 && t.read <= linkedAfter[svc.ID])
			if err != nil {
				return run.Planned{}, err
			}
			if owner != nil {
				p.Items = append(p.Items, it, *owner)
				continue
			}
		case svc.Name == "":
			it.Action = review.Manual
			it.Summary = "This service is not migrated: the plan cannot carry its name."
			text := "PagerDuty gave no name for this service. Give it one in PagerDuty, then run plan again."
			code := "name_missing"
			if svc.NameWithheld {
				code, text = "name_withheld", "The service's name holds what looks like a phone number or a credential, which the workspace never stores. Create the service in JSM by hand, or change its name in PagerDuty and run plan again."
			}
			p.note(messages.ManualTask, code, key, text)
			gone()
		case len(sameName[fold(whole)]) > 1:
			it.Action = review.Manual
			why, text := s.sharedName(svc.ID, sameName[fold(whole)], given)
			it.Summary = svc.title() + " is not migrated: " + why
			p.note(messages.ManualTask, "name_not_unique", key, text)
			gone()
		case !create && len(free) == 1:
			it.Action, it.JSM = review.Map, &review.Ref{Type: refService, ID: free[0]}
			it.Summary = "Link " + svc.title() + " to the JSM service of the same name. Nothing in that service changes." + leftInPagerDuty(svc.Settings)
			p.count(svc.Settings)
			p.note(messages.Warning, "matched_by_name", key, fmt.Sprintf(
				"The site already has a service with this name, and the name is all that says they are the same service. Accept this to link them. "+
					"To create a service of its own instead, give it a name the site does not have with %s; to leave the service out, use %s or %s.",
				nameOfItsOwn(svc.ID), deferFlag, excludeFlag))
			gone()
			if _, err := s.linkedOwner(p, it, svc, t, linked, false, false); err != nil {
				return run.Planned{}, err
			}
		case !create && len(free) > 1:
			it.Action = review.Manual
			it.Summary = svc.title() + " is not migrated: several JSM services have its name."
			p.note(messages.Blocker, "several_services_match", key, fmt.Sprintf(
				"%d JSM services have this name, so the plan cannot tell which one to link. Create one under a name the site does not have with %s, or leave the service out with %s or %s, then run plan again.",
				len(free), nameOfItsOwn(svc.ID), deferFlag, excludeFlag))
			gone()
		case !create && taken != "":
			it.Action = review.Manual
			it.Summary = svc.title() + " is not migrated: the JSM service of its name stands for another PagerDuty service."
			p.note(messages.Blocker, "service_linked_elsewhere", key, fmt.Sprintf(
				"The site has a service with this name, but an earlier run linked it to %s, and a JSM service stands for one PagerDuty service. "+
					"To create a service for this one, give it a name the site does not have with %s; to leave the service out, use %s or %s; then run plan again.",
				claimant(taken, current), nameOfItsOwn(svc.ID), deferFlag, excludeFlag))
			gone()
		case cut && len(sameCut[fold(name)]) > 1:
			// Whether or not the operator would have it created: a create
			// under the cut name is what the other service's name stands
			// against. Only a PagerDuty name is cut, so this is a service the
			// operator gave no name.
			it.Action = review.Manual
			it.Summary = svc.title() + " is not migrated: cut to fit, its name is that of another PagerDuty service."
			forms := "whole or cut to fit"
			if s.anyNamed(sameCut[fold(name)]) {
				forms = "whole, cut to fit or given with " + createFlag
			}
			p.note(messages.ManualTask, "cut_name_not_unique", key, fmt.Sprintf(
				"The name is longer than the %d characters a JSM service's name can have, and cut to fit it is no longer its own: %s, the names of PagerDuty services %s are the same, whatever the case. "+
					"Shorten the name in PagerDuty, give the service a name of its own with %s, or leave all but one of them out with %s or %s, then run plan again.",
				maxName, forms, strings.Join(sameCut[fold(name)], ", "), nameOfItsOwn(svc.ID), deferFlag, excludeFlag))
			gone()
		case !create && cut && len(byName[fold(name)]) > 0:
			it.Action = review.Manual
			it.Summary = svc.title() + " is not migrated: cut to fit, its name is that of a JSM service the site already has."
			p.note(messages.Blocker, "cut_name_in_use", key, fmt.Sprintf(
				"The name is longer than the %d characters a JSM service's name can have, and cut to fit it is the name of a service the site already has. "+
					"That does not say that they are the same service, so the plan does not link them. "+
					"If they are, shorten the name in PagerDuty to that service's name, and the next plan offers to link them. "+
					"To create a service for this one, give it a name the site does not have with %s; to leave the service out, use %s or %s; then run plan again.",
				maxName, nameOfItsOwn(svc.ID), deferFlag, excludeFlag))
			gone()
		case len(byName[fold(name)]) > 0:
			// No create is planned under a name the read holds: not under the
			// PagerDuty name of a service the operator would have created and
			// not linked, not under that name cut to fit, and not under a name
			// the operator gave. The links by name above take every service
			// without that choice whose name the site has, so this asks
			// nothing of the choice: no way to a create passes it.
			it.Action = review.Manual
			// The plan would link the two if the service were not named to
			// create: by its whole PagerDuty name, to the one service of it.
			link := create && fold(name) == fold(svc.Name) && len(free) == 1
			summary, text := nameInUse(svc, t.services[byName[fold(name)][0]].Name, given, cut, link)
			it.Summary = summary
			p.note(messages.Blocker, "create_name_in_use", key, text)
			gone()
		default:
			if isLinked {
				p.note(messages.Information, "linked_service_gone", key, "An earlier run linked this service to a JSM service that the site no longer has, so it is planned again.")
			}
			owner, err := s.planCreate(p, &it, svc, name, given, t, linked)
			if err != nil {
				return run.Planned{}, err
			}
			if it.Action == review.Create {
				if cut {
					p.note(messages.Information, "name_truncated", key, fmt.Sprintf("The name is longer than the %d characters a JSM service's name can have, so it is cut to fit.", maxName))
				}
				if svc.DescriptionWithheld {
					p.note(messages.ManualTask, "description_withheld", key, "The description holds what looks like a phone number or a credential, which the workspace never stores, so the service is created without it. Add the description in JSM by hand.")
				}
				p.count(svc.Settings)
			}
			p.Items = append(p.Items, it)
			if owner != nil {
				p.Items = append(p.Items, *owner)
			}
			continue
		}
		p.Items = append(p.Items, it)
	}
	if unread > 0 {
		p.note(messages.Blocker, "services_not_read", "", s.notReadText(t.whyNotRead))
	}
	s.report(p, len(sources), found, fieldsNote)
	return p.Planned, nil
}

// notReadText says why the plan plans none of the services from a JSM read
// that holds none of the site's, and how the operator gets one that does.
// Reading JSM again is no way out for a site that answers the same again,
// so for such a site the text names the one that is.
func (s Step) notReadText(why string) string {
	now := "No plan is stated for the site now"
	if s.JSMPlan != "" {
		now = "The site's plan is stated as " + review.Quote(s.JSMPlan) + " now"
	}
	now += ", and from this read the plan cannot tell which of the PagerDuty services the site already has, so it plans none of them."
	again := fmt.Sprintf("run plan again with %s jsm, or without %s, so that JSM is read again", onlyFlag, onlyFlag)
	if why == notInPlan {
		return fmt.Sprintf("The JSM read holds none of the site's services: the site answered that its plan does not include what this step reads. %s "+
			"If the site has services by now, %s. If it has none, state its plan as free with %s free and run plan again, and the plan lists each service to create by hand.",
			now, again, jsmPlanFlag)
	}
	return fmt.Sprintf("The JSM read holds none of the site's services: it was made while the site's plan was stated as JSM Free. %s To plan them, %s.", now, again)
}

// claimant names the PagerDuty service an earlier run linked a JSM service
// to, as the operator can find it: with the name it has now, which need not
// be the one it was linked under, or as one PagerDuty no longer lists.
func claimant(id string, current map[string]string) string {
	name, listed := current[id]
	if !listed {
		return fmt.Sprintf("PagerDuty service %s, which PagerDuty no longer lists", review.Quote(id))
	}
	// The name is screened again: a read made by a build that withheld less
	// can hold one that this build would not store.
	if name, ok := storable(name); ok && name != "" {
		return fmt.Sprintf("PagerDuty service %s, which is named %s now", review.Quote(id), review.Quote(name))
	}
	return "PagerDuty service " + review.Quote(id)
}

// createName is the name a create of svc uses: the one the operator gave
// the service, or else its PagerDuty name, cut to fit. whole is the name
// before the cut, which only a PagerDuty name gets, and given reports that
// the name is the operator's. Every check of a create's name goes by this
// name. A link by name does not: it goes by the PagerDuty name alone.
func (s Step) createName(svc sourceService) (whole, name string, given bool) {
	if whole, given = s.Choices.CreateAs[svc.ID]; given {
		return whole, whole, true
	}
	name, _ = fit(svc.Name)
	return svc.Name, name, false
}

// anyNamed reports whether the operator gave one of the services a name.
func (s Step) anyNamed(ids []string) bool {
	return slices.ContainsFunc(ids, func(id string) bool {
		_, given := s.Choices.CreateAs[id]
		return given
	})
}

// nameOfItsOwn is the choice that gives a service the name it is created
// under, as a message tells the operator to make it.
func nameOfItsOwn(id string) string { return createFlag + " " + id + "=NAME" }

// sharedName says that the plan has one name for the services ids, of which
// id is the one the message is about, and what the operator can do. why is
// the item's reason. One of the services can be linked by an earlier run,
// which gets no name from this plan, so the text says what the names are
// and not what a service would get.
func (s Step) sharedName(id string, ids []string, given bool) (why, text string) {
	list := strings.Join(ids, ", ")
	if !s.anyNamed(ids) {
		return "another PagerDuty service has the same name.", fmt.Sprintf(
			"PagerDuty services %s have this name, whatever the case, and the plan creates no two services of one name. "+
				"Rename them in PagerDuty, give this one a name of its own with %s, or leave all but one out with %s or %s, then run plan again.",
			list, nameOfItsOwn(id), deferFlag, excludeFlag)
	}
	ways := fmt.Sprintf("Rename this one in PagerDuty, give it a name of its own with %s", nameOfItsOwn(id))
	if given {
		// Its PagerDuty name is not the one that counts.
		ways = fmt.Sprintf("Give this one another name with %s", nameOfItsOwn(id))
	}
	return "the plan has one name for it and for another PagerDuty service.", fmt.Sprintf(
		"PagerDuty services %s have one name for the plan, whatever the case: the name a service has in PagerDuty, or the one %s gives it. "+
			"The plan creates no two services of one name. %s, or leave all but one of them out with %s or %s, then run plan again.",
		list, createFlag, ways, deferFlag, excludeFlag)
}

// nameInUse is the summary and the blocker of a service that is not created
// because the site has a service of the name its create would use. has is
// that name as the site has it, and link reports that the plan would link
// the two if the service were not named to create.
//
// Atlassian's guide asks for a name that is unique in the site's schema. It
// does not say what a site answers to a second service of a name, and that
// was never seen, so the text claims no more than the guide does.
//
// Only a service in --create-services gets here, and a service is in one
// list alone (ParseChoices). So the way to leave it out is said as a move:
// added to another list while it is in this one, it stops the command.
func nameInUse(svc sourceService, has string, given, cut, link bool) (summary, text string) {
	way := "Give the service a name of its own with " + nameOfItsOwn(svc.ID)
	switch {
	case given:
		summary = fmt.Sprintf("%s is not migrated: the site already has a service of the name %s gives it.", svc.title(), createFlag)
		text = fmt.Sprintf("The site already has a service named %s, which is the name %s gives this service.", review.Quote(has), createFlag)
		way = "Give the service another name with " + nameOfItsOwn(svc.ID)
	case cut:
		summary = svc.title() + " is not migrated: cut to fit, its name is that of a JSM service the site already has."
		text = fmt.Sprintf("The name is longer than the %d characters a JSM service's name can have, and cut to fit it is the name of a service the site already has.", maxName)
	default:
		summary = svc.title() + " is not migrated: the site already has a service of its name, and the plan creates none under a name the site has."
		text = fmt.Sprintf("The site already has a service named %s, which is this service's name.", review.Quote(has))
	}
	if link {
		way += fmt.Sprintf("; take it out of %s to link the two", createFlag)
	}
	return summary, fmt.Sprintf("%s Atlassian asks for a name that is unique in the site's schema, so the plan creates no service under a name the site already has, whatever its case. "+
		"%s; or move it from %s to %s or %s to leave it out; then run plan again.", text, way, createFlag, deferFlag, excludeFlag)
}

// leftOut says why a service is not migrated whatever the site holds, or
// nothing for a service that is: the operator left it out, or PagerDuty
// reports it as disabled or in maintenance.
func (s Step) leftOut(svc sourceService) string {
	switch {
	case s.Choices.Exclude[svc.ID]:
		return "excluded with " + excludeFlag + "."
	case s.Choices.Defer[svc.ID]:
		return "deferred with " + deferFlag + "."
	case svc.Status == "disabled":
		return "PagerDuty reports it as disabled."
	case svc.Status == "maintenance":
		return "PagerDuty reports it as in maintenance."
	}
	return ""
}

// knownStatus reports whether status is one PagerDuty gives an enabled
// service. The other two are leftOut's.
func knownStatus(status string) bool {
	return status == "active" || status == "warning" || status == "critical"
}

// planCreate makes it the item that creates svc under name, and returns the
// item that sets its owner, when it has one. A service whose owner cannot be
// set yet is left for a later plan instead of being created without one.
// given reports that name is the operator's and not the PagerDuty name.
func (s Step) planCreate(p *planner, it *review.Item, svc sourceService, name string, given bool, t targets, linked links) (*review.Item, error) {
	team, code, problem := s.Choices.ownerOf(svc)
	if problem != "" {
		it.Action = review.Manual
		it.Summary = svc.title() + " is not migrated: its owner team is not settled."
		// plan has raised a choice that names no team of the service.
		if code != ownerChoiceInvalid {
			p.note(messages.Blocker, code, it.Key, problem)
		}
		return nil, nil
	}
	c := creation{Name: name, Description: svc.Description, Chosen: s.Choices.Create[svc.ID]}
	var o *ownership
	if team != nil {
		jsmTeam, migrated := linked.Find(review.Ref{Type: refTeam, ID: team.ID}, refTeam)
		opsTeam, operations := t.opsTeams[jsmTeam.ID]
		switch {
		case !migrated:
			it.Summary = svc.title() + " is left out for now: its owner team is not migrated yet."
			p.note(messages.ManualTask, "owner_team_not_migrated", it.Key, fmt.Sprintf(
				"The service's owner, "+teamNotLinked, team.label()))
			return nil, nil
		case !operations && t.incomplete:
			// The read's own blocker says what to fix. A task that sends the
			// operator to turn Operations on would be a wrong step for a
			// team that has them.
			it.Summary = svc.title() + " is left out for now: the JSM read is incomplete, so it cannot say whether its owner team has Operations."
			return nil, nil
		case !operations && p.stale(team.ID):
			it.Summary = svc.title() + " is left out for now: the JSM read is older than the run that linked its owner team."
			p.note(messages.ManualTask, "owner_team_read_older_than_link", it.Key, fmt.Sprintf(
				"The service's owner, "+teamReadStale, team.label(), review.Quote(jsmTeam.ID)))
			return nil, nil
		case !operations:
			it.Summary = svc.title() + " is left out for now: its owner team has no Operations on the site."
			p.note(messages.ManualTask, "owner_team_without_operations", it.Key, fmt.Sprintf(
				"The service's owner, "+teamWithoutOperations, team.label(), review.Quote(jsmTeam.ID)))
			return nil, nil
		}
		c.Team = jsmTeam.ID
		o = &ownership{Team: jsmTeam.ID, OpsgenieTeam: opsTeam, Created: true}
	}

	var err error
	if it.Payload, err = json.Marshal(c); err != nil {
		return nil, err
	}
	it.Action = review.Create
	// A summary names the service by its PagerDuty name, which is how the
	// operator knows it. Where the JSM service gets another one from the
	// operator, the create says so, and what follows the create names the
	// JSM service by the name it has then.
	as, created := "", svc.title()
	if given && name != svc.Name {
		created = review.Quote(name)
		as = " under the name " + created + ","
	}
	if o == nil {
		it.Summary = fmt.Sprintf("Create the JSM service %s%s as a Software Service of Tier %d, without an owner: PagerDuty lists no team for it.%s",
			svc.title(), as, tier, leftInPagerDuty(svc.Settings))
		return nil, nil
	}
	it.Summary = fmt.Sprintf("Create the JSM service %s%s as a Software Service of Tier %d, with %s as its responders.%s",
		svc.title(), as, tier, team.label(), leftInPagerDuty(svc.Settings))
	owner := review.Item{
		Key: ownerKey(svc.ID), Action: review.Create, PagerDuty: it.PagerDuty, DependsOn: []string{it.Key},
		Summary: fmt.Sprintf("Make %s the owner team of the JSM service %s.", team.label(), created),
	}
	if owner.Payload, err = json.Marshal(o); err != nil {
		return nil, err
	}
	return &owner, nil
}

// linkedOwner looks at the owner of a JSM service the plan links, and
// returns the item that sets it, when the plan is to set it. The plan leaves
// a service someone else made as it is, and says where its owner is not the
// team that owns the service in PagerDuty. A service a run created is the
// step's to finish: when it has no owner team now, the plan sets the one the
// owner rule gives, or says on the service's item what that waits for, as no
// later plan would if this one did not.
//
// The rule is no narrower than that on purpose. It also holds for a service
// that was created while PagerDuty named no team for it, and for one whose
// owner someone removed in JSM after a run had set it. What the runs record
// does not tell these from an owner call that never took effect, and a call
// the plan shows is better than a service that stays without its owner and
// without a word.
//
// olderRead reports that the JSM read is from before the run that linked the
// service last. That run may be the one that set the owner, so the texts then
// say what the read lists and not what the site has: the call stays planned,
// and the run reads the service before it sends it (applyOwner).
func (s Step) linkedOwner(p *planner, it review.Item, svc sourceService, t targets, linked links, created, olderRead bool) (*review.Item, error) {
	existing := t.services[it.JSM.ID]
	ownerless, which := "it has no owner team now.", "which has no owner team now."
	if olderRead {
		ownerless = "the JSM read this plan uses lists no owner team for it. The read is from before the run that linked the service last, so the service can have its owner by now."
		which = "for which the JSM read this plan uses lists no owner team. The read is from before the run that linked the service last: apply reads the service first, and sends nothing if it has its owner by now."
	}
	// outstanding says what the owner of a service a run created waits for.
	outstanding := func(format string, args ...any) {
		if created && !existing.Owned {
			p.note(messages.ManualTask, "owner_outstanding", it.Key,
				"An earlier run created this JSM service, and "+ownerless+" "+fmt.Sprintf(format, args...))
		}
	}
	team, code, _ := s.Choices.ownerOf(svc)
	if code == ownerChoiceRequired {
		// The site has the service already, so leaving it out, which a
		// create is offered, is no way to settle its owner.
		outstanding("PagerDuty lists %s for the service, and a JSM service has one owner team. Name the owner with %s %s=TEAM, then run plan again, or set the owner in JSM.",
			teamList(svc.Teams), ownersFlag, svc.ID)
	}
	if team == nil {
		return nil, nil
	}
	jsmTeam, migrated := linked.Find(review.Ref{Type: refTeam, ID: team.ID}, refTeam)
	opsTeam, operations := t.opsTeams[jsmTeam.ID]
	switch {
	case !migrated:
		outstanding("The service's owner in PagerDuty, "+teamNotLinked, team.label())
	case existing.Owned && existing.OwnerTeam == jsmTeam.ID:
	case existing.Owned:
		p.note(messages.Information, "owner_differs", it.Key, fmt.Sprintf(
			"In PagerDuty the service belongs to %s. The JSM service is owned by another team, and the plan leaves it so.", team.label()))
	case !created:
		p.note(messages.Information, "owner_not_set", it.Key, fmt.Sprintf(
			"In PagerDuty the service belongs to %s. The JSM service has no owner team, and the plan leaves it so. Set its owner in JSM if it should have one.", team.label()))
	case !operations && p.stale(team.ID):
		outstanding("The service's owner in PagerDuty, "+teamReadStale, team.label(), review.Quote(jsmTeam.ID))
	case !operations:
		outstanding("The service's owner in PagerDuty, "+teamWithoutOperations, team.label(), review.Quote(jsmTeam.ID))
	default:
		// The JSM service by the name the read holds for it: a run can have
		// created it under a name the operator gave, and not under the
		// PagerDuty name.
		service := svc.title()
		if existing.Name != "" {
			service = review.Quote(existing.Name)
		}
		owner := review.Item{
			Key: ownerKey(svc.ID), Action: review.Create, PagerDuty: it.PagerDuty, DependsOn: []string{it.Key},
			Summary: fmt.Sprintf("Make %s the owner team of the JSM service %s, which an earlier run created and %s", team.label(), service, which),
		}
		var err error
		if owner.Payload, err = json.Marshal(ownership{Team: jsmTeam.ID, OpsgenieTeam: opsTeam}); err != nil {
			return nil, err
		}
		return &owner, nil
	}
	return nil, nil
}

// report adds the messages about the services as a whole.
func (s Step) report(p *planner, services int, found map[string]bool, fieldsNote string) {
	var unmatched []string
	// afterComma notes an ID that can be the rest of a name: a comma ends
	// an entry of --create-services, so what follows one inside a name is
	// read as an entry of its own, and passes for an ID where it looks like
	// one.
	afterComma := false
	for _, id := range s.Choices.services() {
		if !found[id] {
			unmatched = append(unmatched, review.Quote(id))
			afterComma = afterComma || (s.Choices.Create[id] && len(s.Choices.CreateAs) > 0)
		}
	}
	if len(unmatched) > 0 {
		text := fmt.Sprintf("These IDs in %s, %s, %s or %s are no PagerDuty service's: %s", ownersFlag, excludeFlag, deferFlag, createFlag, listed(unmatched))
		if afterComma {
			text += fmt.Sprintf(" A comma separates the entries of %s, so what follows a comma inside a NAME is read as an entry of its own, and the service gets the name without it: check the names the plan creates services under.", createFlag)
		}
		p.note(messages.Warning, "choice_unmatched", "", text)
	}
	if services == 0 {
		return
	}
	if len(p.skipped) > 0 {
		p.note(messages.Warning, "skipped_by_status", "", fmt.Sprintf(
			"PagerDuty reports these services as disabled or in maintenance, so they are not migrated: %s", listed(p.skipped)))
	}
	if s.free() {
		p.note(messages.Information, "free_plan", "",
			"Services are not available on JSM Free, so the plan creates none and lists each PagerDuty service to create by hand.")
	}
	if len(p.inUse) > 0 {
		var counts []string
		for _, name := range settingOrder {
			if n := p.inUse[name]; n > 0 {
				counts = append(counts, fmt.Sprintf("%s (%d)", settingLabels[name], n))
			}
		}
		text := fmt.Sprintf("A JSM service has no place for these PagerDuty service settings, so they are not migrated. "+
			"In brackets, how many of the migrated services use each: %s. Each item's summary names what its service uses.", strings.Join(counts, ", "))
		if slices.ContainsFunc(escalationSettings, func(name string) bool { return p.inUse[name] > 0 }) {
			text += " Urgency rules, the acknowledgement timeout and auto-resolve change how PagerDuty escalates an incident, which JSM then does its own way."
		}
		p.note(messages.Information, "settings_not_migrated", "", text)
	}
	if fieldsNote != "" {
		// Not information: the operator has the values to look up.
		p.note(messages.ManualTask, "custom_fields_not_listed", "", fieldsNote)
	}
	p.note(messages.Information, "related_data_not_migrated", "",
		"Service dependencies, business services, event rules, event orchestration and maintenance windows are not migrated, and the plan does not read them."+
			p.customFields(fieldsNote))
}

func (p *planner) count(settings []string) {
	for _, name := range settings {
		p.inUse[name]++
	}
}

// settingOrder is the order reports name the settings in, settingLabels
// what they call them, and escalationSettings the ones that change how an
// incident escalates in PagerDuty.
var (
	escalationSettings = []string{lowUrgency, severityUrgency, supportHoursUrgency, unknownUrgency, ackTimeout, autoResolve}
	settingOrder       = []string{lowUrgency, severityUrgency, supportHoursUrgency, unknownUrgency, ackTimeout, autoResolve,
		scheduledActions, alertGrouping, autoPause, integrations, addons, responsePlay}
	settingLabels = map[string]string{
		lowUrgency:          "low urgency",
		severityUrgency:     "urgency by severity",
		supportHoursUrgency: "urgency by support hours",
		unknownUrgency:      "an urgency rule this build does not know",
		ackTimeout:          "acknowledgement timeout",
		autoResolve:         "auto-resolve",
		scheduledActions:    "scheduled actions",
		alertGrouping:       "alert grouping",
		autoPause:           "auto-pause of notifications",
		integrations:        "integrations",
		addons:              "add-ons",
		responsePlay:        "response play",
	}
)

// leftInPagerDuty is the sentence a summary ends with for a service that
// uses settings JSM services have no place for.
func leftInPagerDuty(settings []string) string {
	var labels []string
	for _, name := range settingOrder {
		if slices.Contains(settings, name) {
			labels = append(labels, settingLabels[name])
		}
	}
	if len(labels) == 0 {
		return ""
	}
	return " Not migrated: " + strings.Join(labels, ", ") + "."
}

// listed joins ids, and says how many it leaves out of a long list. Each
// service has its own item, so none goes unreported.
func listed(ids []string) string {
	if len(ids) <= maxListed {
		return strings.Join(ids, ", ") + "."
	}
	return fmt.Sprintf("%s and %d more. Each has its own item in the plan.", strings.Join(ids[:maxListed], ", "), len(ids)-maxListed)
}

// title is the service as a summary names it.
func (svc sourceService) title() string {
	if svc.Name == "" {
		return "This service"
	}
	return review.Quote(svc.Name)
}

// fit cuts name to the longest name a JSM service takes, and reports whether
// it had to.
func fit(name string) (string, bool) {
	units := 0
	for i, r := range name {
		n := 1
		if r > 0xFFFF {
			n = 2
		}
		if units+n > maxName {
			// The spaces a cut leaves at the end are no part of the name, as
			// the ones around a whole name are none. The site's services are
			// read without them, so kept here, the cut name would not be the
			// name of the service a create under it leaves.
			return strings.TrimRightFunc(name[:i], unicode.IsSpace), true
		}
		units += n
	}
	return name, false
}

// fold is s with every letter replaced by the smallest of its case
// variants, so two names are the same without regard to case exactly when
// their folds are equal, as strings.EqualFold decides it.
func fold(s string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, s)
}

// Link is what another step needs of a PagerDuty service to place what the
// service uses: JSM keeps an escalation with a team, not with a service, so
// a service's policy goes to the team that owns the service.
type Link struct {
	// Service is the PagerDuty service's ID.
	Service string
	// Policy is the ID of the escalation policy the service uses, or empty
	// when PagerDuty named none.
	Policy string
	// OwnerTeam is the ID of the PagerDuty team that owns the service by
	// the owner rule. It is empty when the service has no team, when it has
	// several and the operator has yet to choose one of them, and when the
	// operator's choice names a team PagerDuty does not list for it. The
	// plan raises a blocker for such a choice on every service that is not
	// left out. That a choice is yet to make, it says only where a call
	// waits for the owner: with a blocker on a service it would create, and
	// with a task on one an earlier run created that has no owner team.
	OwnerTeam string
	// LeftOut reports that the service is not migrated whatever the site
	// holds: the operator left it out, or PagerDuty reports it as disabled
	// or in maintenance.
	LeftOut bool
}

// Links returns the link of every PagerDuty service in a read, by service
// ID. It applies the rules and the operator's choices Plan applies, so both
// give a service the same owner.
func (s Step) Links(ctx context.Context, pagerDuty *discover.Snapshot) ([]Link, error) {
	sources, err := sourceServices(ctx, pagerDuty)
	if err != nil {
		return nil, err
	}
	out := make([]Link, len(sources))
	for i, svc := range sources {
		out[i] = Link{Service: svc.ID, Policy: svc.Policy, LeftOut: s.leftOut(svc) != ""}
		if team, _, _ := s.Choices.ownerOf(svc); team != nil {
			out[i].OwnerTeam = team.ID
		}
	}
	return out, nil
}
