package services

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// Choices are what the operator decides about services, because the plan
// cannot: which team owns a service that has several, and which services to
// leave out or to create as services of their own, under which name. They
// are read before the plan is made, so the plan shows what apply does and
// every step that needs a service's owner sees the same one.
type Choices struct {
	// Owners names the PagerDuty team that owns a service, by the service's
	// PagerDuty ID.
	Owners map[string]string
	// Exclude are the services that are not migrated, and Defer the ones
	// left for a later plan.
	Exclude, Defer map[string]bool
	// Create are the services to create as services of their own, which the
	// plan therefore links to no JSM service by their name.
	Create map[string]bool
	// CreateAs is the name the operator gave a service of Create, by the
	// service's PagerDuty ID: the service is created under it and not under
	// its PagerDuty name. Atlassian asks for a name that is unique in the
	// site's schema, so a name of its own is what lets a service be created
	// while the site, or another service of the plan, has its PagerDuty
	// name. It is nil when no service is given a name.
	CreateAs map[string]string
}

// The settings that hold the choices, as the operator names them.
const (
	ownersFlag  = "--service-owners"
	excludeFlag = "--exclude-services"
	deferFlag   = "--defer-services"
	createFlag  = "--create-services"
)

// ParseChoices reads the choices as the settings give them: owners as
// comma-separated SERVICE=TEAM pairs of PagerDuty IDs, and the others as
// comma-separated PagerDuty service IDs. An entry of create can give its
// service a name, as ID=NAME. A setting that cannot be read, a service with
// two owners or with two names and a service in more than one of the lists
// are errors: a typing mistake must not pass for a decision.
//
// A name is whatever the operator typed, so it is screened as a PagerDuty
// name is when it is read (storable), and here, before a plan can hold it.
// A comma ends an entry, so the entries after a name that give no name are
// screened with it: they can be the rest of what was typed as the name. No
// error repeats a name, or a part of a setting that looks like it holds a
// phone number or a credential: a name can be typed into any of the lists.
// An ID gets the same screen in every list, for the same reason: written
// with hyphens and no space, a phone number or a name that holds one passes
// for an ID, and the plan would repeat it as an ID that is no service's.
func ParseChoices(owners, exclude, deferred, create string) (Choices, error) {
	c := Choices{Owners: map[string]string{}}
	var errs []error
	for _, pair := range fields(owners) {
		service, team, ok := strings.Cut(pair, "=")
		service, team = strings.TrimSpace(service), strings.TrimSpace(team)
		switch {
		case !ok || !plainID(service) || !plainID(team) || !isStorable(service) || !isStorable(team):
			what := shown(pair)
			if !isStorable(service) || !isStorable(team) {
				// One side can be refused where the pair, read whole, is not.
				what = withheldEntry
			}
			errs = append(errs, fmt.Errorf("%s: want SERVICE=TEAM, with the PagerDuty IDs of a service and of its owner team, not %s", ownersFlag, what))
		case c.Owners[service] != "" && c.Owners[service] != team:
			errs = append(errs, fmt.Errorf("%s names two owners for service %s", ownersFlag, review.Quote(service)))
		default:
			c.Owners[service] = team
		}
	}
	listed := map[string]string{}
	// add puts id into out, the list of flag, and reports whether it did.
	add := func(flag, id string, out map[string]bool) bool {
		if listed[id] != "" && listed[id] != flag {
			errs = append(errs, fmt.Errorf("service %s is in both %s and %s", review.Quote(id), listed[id], flag))
			return false
		}
		listed[id], out[id] = flag, true
		return true
	}
	set := func(flag, value string) map[string]bool {
		out := map[string]bool{}
		for _, id := range fields(value) {
			if !plainID(id) || !isStorable(id) {
				errs = append(errs, fmt.Errorf("%s: %s is not a PagerDuty service ID", flag, shown(id)))
				continue
			}
			add(flag, id, out)
		}
		return out
	}
	c.Exclude, c.Defer, c.Create = set(excludeFlag, exclude), set(deferFlag, deferred), map[string]bool{}
	// written is how the list names each of its services: the name it gives
	// the service, or none.
	written := map[string]string{}
	// typed is the last name the list gave, with the entries after it that
	// give none, and namedID the service the name is for. A comma inside a
	// name ends the entry, so those entries can be the rest of what the
	// operator typed as the name. Read apart, the two parts of a phone
	// number can each pass the screen that the name as typed does not.
	typed, namedID := "", ""
	for _, entry := range fields(create) {
		id, name, named := strings.Cut(entry, "=")
		id, name = strings.TrimSpace(id), strings.TrimSpace(name)
		if named {
			typed, namedID = name, id
		} else if typed != "" {
			typed += ", " + id
		}
		before, twice := written[id]
		switch {
		case !named && isStorable(id) && !isStorable(typed):
			// Before the case that repeats an entry: this one must not be.
			errs = append(errs, fmt.Errorf("%s holds, after the name of service %s, an entry that is not repeated here: read with the name, it looks like it holds a phone number or a credential, which the workspace never stores; "+
				"give the service another name, and none with a comma, which separates the entries", createFlag, review.Quote(namedID)))
			// Said once: the entries after this one add nothing to it.
			typed = ""
		case !plainID(id) || !isStorable(id):
			// A comma inside a name ends the entry, so what follows it is
			// read as an entry of its own and often ends up here. It can
			// pass for an ID and still be what no plan may hold: a phone
			// number written with hyphens has no space in it.
			errs = append(errs, fmt.Errorf("%s: want ID or ID=NAME, with a PagerDuty service ID and a name without a comma, which separates the entries, not %s as the ID",
				createFlag, shown(id)))
			if named {
				// The entry names no service, so nothing is read with its
				// name.
				typed = ""
			}
		case twice && before != name:
			errs = append(errs, fmt.Errorf("%s lists service %s twice, and not the same way; give the service one name there, or none", createFlag, review.Quote(id)))
		case named && name == "":
			errs = append(errs, fmt.Errorf("%s gives service %s an empty name; write the ID alone, or ID=NAME with the name to create the service under", createFlag, review.Quote(id)))
		case named && !isStorable(name):
			errs = append(errs, fmt.Errorf("%s gives service %s a name that looks like it holds a phone number or a credential, which the workspace never stores; give the service another name",
				createFlag, review.Quote(id)))
			// The name is refused as it is, so what follows it has nothing
			// more to add to it.
			typed = ""
		case named && tooLong(name):
			errs = append(errs, fmt.Errorf("%s gives service %s a name that is longer than the %d characters a JSM service's name can have; give the service a shorter name",
				createFlag, review.Quote(id), maxName))
		case add(createFlag, id, c.Create):
			written[id] = name
			if named {
				if c.CreateAs == nil {
					c.CreateAs = map[string]string{}
				}
				c.CreateAs[id] = name
			}
		}
	}
	return c, errors.Join(errs...)
}

// withheldEntry stands in for a part of a setting that an error must not
// repeat. The reason is in brackets, so that it reads the same in each of
// the sentences it stands in.
const withheldEntry = "an entry that is not repeated here (it looks like it holds a phone number or a credential)"

// shown is what stands where an ID or a pair of IDs should as an error
// repeats it. It can be a name, or what a comma left of one, and a name is
// never repeated where it looks like it holds a phone number or a
// credential.
func shown(part string) string {
	if !isStorable(part) {
		return withheldEntry
	}
	return review.Quote(part)
}

// isStorable reports whether the workspace can store text (storable).
func isStorable(text string) bool {
	_, ok := storable(text)
	return ok
}

// tooLong reports whether name is longer than the name a JSM service takes.
// A name the operator gives is not cut to fit, as a PagerDuty name is: cut,
// it would be a name the operator did not choose.
func tooLong(name string) bool {
	_, cut := fit(name)
	return cut
}

// fields are the parts of a comma-separated setting, without the empty ones.
func fields(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// services are the IDs of every service a choice names, by ID.
func (c Choices) services() []string {
	seen := map[string]bool{}
	for id := range c.Owners {
		seen[id] = true
	}
	for _, set := range []map[string]bool{c.Exclude, c.Defer, c.Create} {
		for id := range set {
			seen[id] = true
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// ownerChoiceInvalid is the code of a choice that names a team PagerDuty
// does not list for the service, and ownerChoiceRequired that of a choice
// the operator has yet to make.
const (
	ownerChoiceInvalid  = "owner_choice_invalid"
	ownerChoiceRequired = "owner_choice_required"
)

// ownerOf applies the owner rule to a service: no PagerDuty team means no
// owner, one team is the owner, and among several the operator chooses.
// problem says why the rule gives no answer, under code.
func (c Choices) ownerOf(svc sourceService) (team *sourceTeam, code, problem string) {
	if chosen := c.Owners[svc.ID]; chosen != "" {
		for i := range svc.Teams {
			if svc.Teams[i].ID == chosen {
				return &svc.Teams[i], "", ""
			}
		}
		if len(svc.Teams) == 0 {
			return nil, ownerChoiceInvalid, fmt.Sprintf("%s names team %s as the owner of this service, but PagerDuty lists no team for it, and a service without a team gets no owner. Remove the service from the setting, then run plan again.",
				ownersFlag, review.Quote(chosen))
		}
		return nil, ownerChoiceInvalid, fmt.Sprintf("%s names team %s as the owner of this service, but PagerDuty lists %s for it. Correct the setting, then run plan again.",
			ownersFlag, review.Quote(chosen), teamList(svc.Teams))
	}
	switch len(svc.Teams) {
	case 0:
		return nil, "", ""
	case 1:
		return &svc.Teams[0], "", ""
	}
	return nil, ownerChoiceRequired, fmt.Sprintf("PagerDuty lists %s for this service, and a JSM service has one owner team. Name the owner with %s %s=TEAM, or leave the service out with %s or %s, then run plan again.",
		teamList(svc.Teams), ownersFlag, svc.ID, deferFlag, excludeFlag)
}

// label is the team as a message names it.
func (t sourceTeam) label() string {
	if t.Name == "" {
		return "team " + t.ID
	}
	return fmt.Sprintf("team %s (%s)", review.Quote(t.Name), t.ID)
}

// teamList names the teams in the order of their IDs, whatever order
// PagerDuty gave them in, so that the same teams give the same text: a
// message's text is part of what makes a plan a new version.
func teamList(teams []sourceTeam) string {
	teams = slices.Clone(teams)
	slices.SortFunc(teams, func(a, b sourceTeam) int { return strings.Compare(a.ID, b.ID) })
	labels := make([]string, len(teams))
	for i, t := range teams {
		labels[i] = t.label()
	}
	return strings.Join(labels, ", ")
}
