package teams

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

const (
	// maxDescription is the longest description the Teams API takes.
	maxDescription = 360
	// batchSize is the most members the Teams API adds in one call.
	batchSize = 50
	// shown is how many IDs a message lists before it counts the rest.
	shown = 10
)

// The payloads of the step's three calls. They hold PagerDuty user IDs, not
// accounts: the account of each is the result of its users item when apply
// reaches the call, so it is the one the admin approved.
type (
	teamPayload struct {
		Name        string `json:"display_name"`
		Description string `json:"description"`
	}
	membersPayload struct {
		Users []string `json:"users"`
	}
	operationsPayload struct {
		// Admins are the team's PagerDuty Team Managers.
		Admins []string `json:"admins,omitempty"`
	}
)

func teamKey(id string) string { return stepName + "/" + id }

func membersKey(main string, batch int) string {
	return fmt.Sprintf("%s/members/%d", main, batch)
}

func operationsKey(id string) string { return stepName + "/" + id + "/operations" }

func userKey(id string) string { return usersStep + "/" + id }

func teamRef(id string) *review.Ref { return &review.Ref{Type: teamKind, ID: id} }

// nameKey is a team's name as two names are compared: a name that differs
// only in letter case or in the spaces around it is the same name to a
// person looking for the team.
func nameKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// listIDs names up to shown IDs and counts the rest.
func listIDs(ids []string) string {
	quoted := make([]string, 0, min(len(ids), shown))
	for _, id := range ids[:min(len(ids), shown)] {
		quoted = append(quoted, review.Quote(id))
	}
	out := strings.Join(quoted, ", ")
	if rest := len(ids) - shown; rest > 0 {
		out += fmt.Sprintf(" and %d more", rest)
	}
	return out
}

// choice is what the plan does with one PagerDuty team.
type choice struct {
	action  review.Action
	target  *targetTeam
	summary string
	notes   []messages.Message
}

func (c *choice) note(class messages.Class, code, format string, args ...any) {
	c.notes = append(c.notes, messages.Message{Class: class, Code: code, Text: fmt.Sprintf(format, args...)})
}

// manual leaves the team to the operator, saying why.
func (c *choice) manual(summary string) {
	c.action, c.target, c.summary = review.Manual, nil, summary
}

// planner holds what every team's choice is decided from.
type planner struct {
	s          Step
	in         run.PlanInput
	targets    map[string]targetTeam
	byName     map[string][]string
	sameSource map[string]int
	// incomplete means the organization's teams were not read in full, so
	// neither a name that looks free nor a team that looks absent is.
	incomplete bool
}

func (p planner) decide(t sourceTeam) choice {
	var c choice
	d, decided := p.s.Decisions[t.ID]
	if decided && d.Kind == DecisionSkip {
		c.action, c.summary = review.Skip, "The operator chose to leave this team out."
		return c
	}
	if prior, ok := p.in.Mappings.Find(review.Ref{Type: teamKind, ID: t.ID}, teamKind); ok {
		target, found := p.targets[prior.ID]
		switch {
		case decided && (d.Kind != DecisionMap || d.Team != prior.ID):
			c.manual("An earlier run linked this team, and the operator's decision says otherwise.")
			c.note(messages.Blocker, "team_already_migrated",
				"An earlier run migrated this PagerDuty team to Atlassian team %s. Remove its entry from team-decisions, or set it to skip.", review.Quote(prior.ID))
		case p.incomplete:
			c.manual("The organization's teams were not read in full. Plan again.")
		case !found || !target.active():
			c.manual("The Atlassian team an earlier run linked this team to is archived or deleted.")
			c.note(messages.Warning, "team_link_gone",
				"An earlier run migrated this PagerDuty team to Atlassian team %s, which is now archived or deleted, so nothing more is done for it. Restore the team, or use a separate workspace to migrate it again.", review.Quote(prior.ID))
		default:
			c.action, c.target = review.Map, &target
			c.summary = fmt.Sprintf("Already linked to the Atlassian team %s by an earlier run.", review.Quote(target.ID))
		}
		return c
	}
	if p.incomplete {
		c.manual("The organization's teams were not read in full. Plan again.")
		return c
	}
	if decided && d.Kind == DecisionMap {
		target, found := p.targets[d.Team]
		switch {
		case !found:
			c.manual("The operator's decision names an Atlassian team that was not found.")
			c.note(messages.Blocker, "team_decision_unknown",
				"team-decisions links this team to Atlassian team %s, which is not among the organization's teams on this site. Correct the ID and plan again.", review.Quote(d.Team))
		case !target.active():
			c.manual("The operator's decision names an archived Atlassian team.")
			c.note(messages.Blocker, "team_decision_archived",
				"team-decisions links this team to Atlassian team %s, which is archived. Operations cannot be turned on for an archived team. Restore it or choose another.", review.Quote(d.Team))
		default:
			c.action, c.target = review.Map, &target
			c.summary = fmt.Sprintf("Link to the existing Atlassian team %s, as the operator chose. Its name and description stay as they are.", review.Quote(target.ID))
		}
		return c
	}
	if t.NameWithheld || t.Name == "" {
		c.manual("The team's name is empty or holds sensitive data, so the team is not created.")
		c.note(messages.ManualTask, "team_name_unusable",
			"This team's name is empty or holds sensitive data, such as a phone number, which the workspace never stores. Create the team by hand, then link it with team-decisions %s=<Atlassian team ID>.", t.ID)
		return c
	}
	same := p.byName[nameKey(t.Name)]
	if len(same) > 0 && !decided {
		c.manual(fmt.Sprintf("An Atlassian team is already named %s. Waiting for the operator's decision.", review.Quote(t.Name)))
		c.note(messages.Warning, review.TeamUndecided,
			"The organization already has a team with this name: %s. Nothing is linked by name alone, so this team is left out until you decide. "+
				"Choose with plan review-teams, or set team-decisions %s=<Atlassian team ID> to link it, %s=create to create a second team with the same name, or %s=skip.",
			listIDs(same), t.ID, t.ID, t.ID)
		return c
	}
	c.action = review.Create
	c.summary = fmt.Sprintf("Create the Atlassian team %s as invite-only.", review.Quote(t.Name))
	if len(same) > 0 {
		c.note(messages.Warning, "team_name_taken",
			"The organization already has a team with this name: %s. Creating another gives two teams that look the same. Rename one of them afterwards.", listIDs(same))
	}
	if p.sameSource[nameKey(t.Name)] > 1 {
		c.note(messages.Warning, "team_name_repeated",
			"Another PagerDuty team has the same name, so two Atlassian teams with one name are created. Rename one of them afterwards.")
	}
	return c
}

// planner is what the choices for these teams are decided from.
func (s Step) planner(in run.PlanInput, source []sourceTeam, targets map[string]targetTeam) planner {
	p := planner{s: s, in: in, targets: targets, byName: map[string][]string{}, sameSource: map[string]int{}}
	p.incomplete = slices.ContainsFunc(in.JSM.Problems(), func(m messages.Message) bool {
		return m.Code == stepName+"_"+string(review.JSM)+"_read" && m.Class == messages.Blocker
	})
	for _, t := range targets {
		if t.active() && !t.NameWithheld && t.Name != "" {
			p.byName[nameKey(t.Name)] = append(p.byName[nameKey(t.Name)], t.ID)
		}
	}
	for _, ids := range p.byName {
		slices.Sort(ids)
	}
	for _, t := range source {
		if !t.NameWithheld && t.Name != "" {
			p.sameSource[nameKey(t.Name)]++
		}
	}
	return p
}

// Plan plans one item per PagerDuty team and, when the plan migrates teams,
// one per call that fills it: each batch of members, and Operations.
func (s Step) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	source, err := sourceTeams(ctx, in.PagerDuty)
	if err != nil {
		return run.Planned{}, err
	}
	targets, err := targetTeams(ctx, in.JSM)
	if err != nil {
		return run.Planned{}, err
	}
	users, err := knownUsers(ctx, in.PagerDuty)
	if err != nil {
		return run.Planned{}, err
	}
	var plan run.Planned
	step := func(class messages.Class, code, text string) {
		plan.Messages = append(plan.Messages, messages.Message{Class: class, Code: code, Text: text})
	}
	var unmatched []string
	for id := range s.Decisions {
		if !slices.ContainsFunc(source, func(t sourceTeam) bool { return t.ID == id }) {
			unmatched = append(unmatched, id)
		}
	}
	if len(unmatched) > 0 {
		slices.Sort(unmatched)
		step(messages.Warning, "team_decision_unmatched", "team-decisions names IDs that are not PagerDuty teams: "+listIDs(unmatched))
	}
	if len(source) == 0 {
		return plan, nil
	}

	p := s.planner(in, source, targets)
	writes := s.Migrate && s.UsersVerified
	if s.Migrate && !s.UsersVerified {
		step(messages.Blocker, "teams_need_verified_users",
			"Teams are migrated with the members whose accounts this plan verifies, and this plan verifies none. Choose a user provisioning policy (--user-provisioning scim or non-scim) and plan again.")
	}

	linked := map[string]string{}
	created, enabling := false, false
	for _, t := range source {
		c := p.decide(t)
		if c.action == review.Map {
			if other, twice := linked[c.target.ID]; twice {
				id := c.target.ID
				c.manual("The Atlassian team is linked to another PagerDuty team too.")
				c.notes = nil
				c.note(messages.Blocker, "team_linked_twice",
					"Atlassian team %s is also linked to PagerDuty team %s. An Atlassian team takes the place of one PagerDuty team. Change team-decisions and plan again.", review.Quote(id), review.Quote(other))
			} else {
				linked[c.target.ID] = t.ID
			}
		}
		main := review.Item{Key: teamKey(t.ID), Action: c.action, Summary: c.summary, PagerDuty: teamRef(t.ID)}
		acts := c.action == review.Create || c.action == review.Map
		if acts {
			s.describe(t, &c)
		}
		switch {
		case acts && !writes:
			// A plan that migrates no teams records no link either.
			main.Action = review.Manual
			main.Summary = "Review only, nothing is written. When teams are migrated: " + c.summary
			if s.Migrate {
				main.Summary = "Not written until this plan verifies users: " + c.summary
			}
		case c.action == review.Create:
			description := t.Description
			if utf8.RuneCountInString(description) > maxDescription {
				description = string([]rune(description)[:maxDescription])
			}
			if main.Payload, err = json.Marshal(teamPayload{Name: t.Name, Description: description}); err != nil {
				return run.Planned{}, err
			}
			created = true
		case c.action == review.Map:
			main.JSM = teamRef(c.target.ID)
		}
		plan.Items = append(plan.Items, main)
		if acts && writes {
			items, err := s.fill(t, &c, users)
			if err != nil {
				return run.Planned{}, err
			}
			enabling = enabling || slices.ContainsFunc(items, func(it review.Item) bool { return it.Key == operationsKey(t.ID) })
			plan.Items = append(plan.Items, items...)
		}
		for _, m := range c.notes {
			m.Item = main.Key
			plan.Messages = append(plan.Messages, m)
		}
	}

	step(messages.Information, "team_tags_not_migrated", "PagerDuty team tags and status update subscriptions are not migrated.")
	if created {
		step(messages.ManualTask, "operator_membership",
			"The Teams API adds you as the first member of every team this plan creates, and this build does not remove you. "+
				"After the run, leave the teams you do not belong to, once each has another team admin.")
	}
	if enabling {
		step(messages.Warning, "operations_invitations",
			"Turning on Operations for a team emails every member of it who has an Operations account. Tell the teams before you apply.")
	}
	return plan, nil
}

// describe notes what the migration changes about a team that it creates or
// links, beyond the calls themselves.
func (s Step) describe(t sourceTeam, c *choice) {
	if t.Private {
		c.note(messages.Information, "team_visibility",
			"This PagerDuty team is private. Atlassian teams and their members are visible to the whole organization, so the migration makes this team visible.")
	}
	if t.Parent != "" {
		c.note(messages.Information, "team_hierarchy_flattened",
			"PagerDuty team %s is this team's parent. Atlassian teams have no hierarchy, so the two are migrated side by side.", review.Quote(t.Parent))
	}
	if c.action != review.Create {
		return
	}
	switch {
	case t.DescriptionWithheld:
		c.note(messages.Information, "team_description_withheld",
			"The description holds sensitive data, such as a phone number, so the team is created without one.")
	case utf8.RuneCountInString(t.Description) > maxDescription:
		c.note(messages.Information, "team_description_cut",
			"The description is longer than the %d characters an Atlassian team takes, so it is cut there.", maxDescription)
	}
}

// fill plans the calls that fill a team: its members in batches, managers
// first, then Operations.
func (s Step) fill(t sourceTeam, c *choice, users map[string]bool) ([]review.Item, error) {
	main := teamKey(t.ID)
	// Taken first: a team whose members are not added keeps its managers,
	// who become team admins where they are members already.
	managers := t.managers()
	var add, unknown []string
	managersOnly := false
	switch {
	case c.target == nil:
	case c.target.Type == typeExternal:
		if len(t.Members) > 0 {
			c.note(messages.Warning, "team_membership_locked",
				"This Atlassian team's members are managed in a group or an identity provider, so no PagerDuty member is added to it. Add the missing members there. "+
					"A PagerDuty Team Manager who is not a member does not become team admin.")
		}
		t.Members = nil
	case c.target.CanAddMembers != nil && !*c.target.CanAddMembers:
		if len(t.Members) > 0 {
			c.note(messages.Warning, "team_members_not_allowed",
				"You may not add members to this Atlassian team, so no PagerDuty member is added to it. Ask a team member or an organization admin to add them. "+
					"A PagerDuty Team Manager who is not a member does not become team admin.")
		}
		t.Members = nil
	case c.target.Type == typeOrgManaged:
		managersOnly = true
		if len(t.Members) > len(managers) {
			c.note(messages.Information, "team_members_managed",
				"Organization admins manage this Atlassian team's members, so only the PagerDuty Team Managers are added to it.")
		}
	}
	for _, m := range t.Members {
		switch {
		case managersOnly && m.Role != managerRole:
		case !users[m.User]:
			unknown = append(unknown, m.User)
		default:
			add = append(add, m.User)
		}
	}
	var admins []string
	for _, id := range managers {
		if users[id] {
			admins = append(admins, id)
		} else if !slices.Contains(unknown, id) {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		c.note(messages.Information, "members_unknown",
			"These members are not among the PagerDuty users this plan read, so they are left out: %s", listIDs(unknown))
	}

	var items []review.Item
	deps := []string{main}
	batches := (len(add) + batchSize - 1) / batchSize
	for i := range batches {
		batch := add[i*batchSize : min((i+1)*batchSize, len(add))]
		payload, err := json.Marshal(membersPayload{Users: batch})
		if err != nil {
			return nil, err
		}
		it := review.Item{
			Key: membersKey(main, i+1), Action: review.Create, Payload: payload, DependsOn: []string{main},
			Summary: fmt.Sprintf("Add %s to the team (batch %d of %d). A member without a verified account in this run is left out.",
				quantity(len(batch), "PagerDuty member"), i+1, batches),
		}
		for _, id := range batch {
			it.DependsOn = append(it.DependsOn, userKey(id))
		}
		items = append(items, it)
		deps = append(deps, it.Key)
	}

	if c.target != nil && c.target.Operations {
		if len(managers) > 0 {
			c.note(messages.ManualTask, "team_admins_manual",
				"This Atlassian team already has Operations, so its default schedule, escalation and routing rule stay as they are, and no team admin is named. "+
					"Make its PagerDuty Team Managers team admins by hand in the team's Operations settings: %s", listIDs(managers))
		}
		return items, nil
	}
	payload, err := json.Marshal(operationsPayload{Admins: admins})
	if err != nil {
		return nil, err
	}
	summary := "Turn on Operations for the team, with you as team admin, because it has no PagerDuty Team Manager."
	if len(admins) > 0 {
		summary = fmt.Sprintf("Turn on Operations for the team, naming its %s team admin.", quantity(len(admins), "PagerDuty Team Manager"))
		if batches > 0 {
			summary += " Wait for all verified managers to appear as members. If any stay missing, leave Operations off."
		}
	}
	it := review.Item{Key: operationsKey(t.ID), Action: review.Create, Payload: payload, DependsOn: deps, Summary: summary}
	for _, id := range admins {
		it.DependsOn = append(it.DependsOn, userKey(id))
	}
	return append(items, it), nil
}

func quantity(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// knownUsers are the PagerDuty users the users step read, each of which it
// plans an item for. A member who is not one of them has no item to take an
// account from.
func knownUsers(ctx context.Context, source *discover.Snapshot) (map[string]bool, error) {
	rows, err := source.List(ctx, usersStep, userKind)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		out[row.ID] = true
	}
	return out, nil
}
