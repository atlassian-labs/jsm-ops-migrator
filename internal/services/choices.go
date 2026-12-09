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
// leave out or to create beside a service of the same name. They are read
// before the plan is made, so the plan shows what apply does and every step
// that needs a service's owner sees the same one.
type Choices struct {
	// Owners names the PagerDuty team that owns a service, by the service's
	// PagerDuty ID.
	Owners map[string]string
	// Exclude are the services that are not migrated, and Defer the ones
	// left for a later plan.
	Exclude, Defer map[string]bool
	// Create are the services to create although the site has a service
	// with the same name, instead of linking them to it.
	Create map[string]bool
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
// comma-separated PagerDuty service IDs. A setting that cannot be read, a
// service with two owners and a service in more than one of the lists are
// errors: a typing mistake must not pass for a decision.
func ParseChoices(owners, exclude, deferred, create string) (Choices, error) {
	c := Choices{Owners: map[string]string{}}
	var errs []error
	for _, pair := range fields(owners) {
		service, team, ok := strings.Cut(pair, "=")
		service, team = strings.TrimSpace(service), strings.TrimSpace(team)
		switch {
		case !ok || !plainID(service) || !plainID(team):
			errs = append(errs, fmt.Errorf("%s: want SERVICE=TEAM, with the PagerDuty IDs of a service and of its owner team, not %s", ownersFlag, review.Quote(pair)))
		case c.Owners[service] != "" && c.Owners[service] != team:
			errs = append(errs, fmt.Errorf("%s names two owners for service %s", ownersFlag, review.Quote(service)))
		default:
			c.Owners[service] = team
		}
	}
	listed := map[string]string{}
	set := func(flag, value string) map[string]bool {
		out := map[string]bool{}
		for _, id := range fields(value) {
			switch {
			case !plainID(id):
				errs = append(errs, fmt.Errorf("%s: %s is not a PagerDuty service ID", flag, review.Quote(id)))
			case listed[id] != "" && listed[id] != flag:
				errs = append(errs, fmt.Errorf("service %s is in both %s and %s", review.Quote(id), listed[id], flag))
			default:
				listed[id], out[id] = flag, true
			}
		}
		return out
	}
	c.Exclude, c.Defer, c.Create = set(excludeFlag, exclude), set(deferFlag, deferred), set(createFlag, create)
	return c, errors.Join(errs...)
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
