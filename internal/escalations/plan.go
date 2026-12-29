package escalations

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
)

const (
	// freePlan is the JSM plan that has neither global escalations nor a
	// repeat for an escalation.
	freePlan = "free"
	// standardPlan has global escalations and, like freePlan, no repeat.
	standardPlan = "standard"
	// shown is how many IDs a message lists before it counts the rest.
	shown = 10
	// byHand is what the operator does about a policy that is not migrated.
	byHand = "Create the escalation by hand in JSM."
	// notRead is the summary of a policy that an incomplete read of the site
	// leaves undecided: neither a name that looks free nor a team that looks
	// absent is.
	notRead = "JSM escalations were not read in full. Plan again."
)

// withoutRepeat names the JSM plans on which an escalation cannot repeat, as
// Atlassian's guide to escalation policies lists them.
var withoutRepeat = map[string]string{freePlan: "JSM Free", standardPlan: "JSM Standard"}

// unshown stands in for the name of an escalation in a text that cannot
// show it.
const unshown = "(a name this text does not show; plan.json holds it)"

// nameIn is the name of an escalation as a text of the plan shows it. The
// plan's texts are redacted by a filter that catches more than the screen a
// payload must pass, so a name the escalation keeps can be one a text cannot
// show. The text then says where the name is, and not that it is withheld.
func nameIn(name string) string {
	if quoted := review.Quote(name); quoted == strconv.Quote(name) {
		return quoted
	}
	return unshown
}

func itemKey(policyID string) string { return stepName + "/" + policyID }

func userKey(id string) string { return usersStep + "/" + id }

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

// count is n of something, named one for a single one and many otherwise.
func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// ruleNumbers names escalation rules by their place in the policy, counted
// from 1.
func ruleNumbers(levels []int) string {
	numbers := make([]string, len(levels))
	for i, l := range levels {
		numbers[i] = strconv.Itoa(l)
	}
	if len(numbers) == 1 {
		return "escalation rule " + numbers[0]
	}
	return "escalation rules " + strings.Join(numbers, ", ")
}

// settingWords are the service settings as a message names them, in the
// order it lists them.
var settingWords = []struct{ setting, words string }{
	{settingLowUrgency, "low urgency"},
	{settingSeverityUrgency, "urgency by severity"},
	{settingSupportHours, "support hours"},
	{settingAckTimeout, "an acknowledgement timeout"},
	{settingAutoResolve, "auto-resolve"},
}

// choice is what the plan does with one policy.
type choice struct {
	action  review.Action
	summary string
	// jsm is the escalation a map item links the policy to.
	jsm *review.Ref
	// create is the escalation a create item makes.
	create payload
	// linked means an earlier run migrated the policy, so this plan decides
	// nothing more about it.
	linked bool
	// operations means the plan turns Operations on for the team the
	// escalation goes to, so the create waits for that item too.
	operations bool
	// inTurn means the escalation notifies every target of a round robin
	// rule, so it notifies more people than the policy does.
	inTurn bool
	// reasons are why the policy is not migrated, a sentence each.
	reasons []string
	notes   []messages.Message
}

func (c *choice) note(class messages.Class, code, format string, args ...any) {
	c.notes = append(c.notes, messages.Message{Class: class, Code: code, Text: fmt.Sprintf(format, args...)})
}

// leave leaves the policy to the operator. why is kept for the item's
// summary, because a manual item takes no message into the record of a run,
// and how follows it in the manual task.
func (c *choice) leave(code, why, how string) {
	c.reasons = append(c.reasons, why)
	c.note(messages.ManualTask, code, "%s %s", why, how)
}

// placement is where the policies that PagerDuty lists no team for go. It is
// the same for all of them: the site's global escalations where the site and
// its plan have them, and otherwise the one team the operator named.
type placement struct {
	// team is the owner team, or empty for the global escalations.
	team string
	// because says why they are not global escalations, or is empty when
	// they are.
	because string
	// code, why and how are the manual task of a policy that has nowhere to
	// go; code is empty when it has.
	code, why, how string
}

// teamless decides the placement from the site's plan, whether it lists
// global escalations, and the teams that have Operations.
func (s Step) teamless(global bool, teams map[string]bool) placement {
	var pl placement
	switch {
	case s.JSMPlan == freePlan:
		pl.because = "JSM Free has no global escalations"
	case !global:
		pl.because = "this site does not list global escalations"
	default:
		return pl
	}
	owner := teamID(s.OwnerTeam)
	switch {
	case owner == "":
		pl.code = "owner_team_needed"
		pl.why = fmt.Sprintf("PagerDuty lists no team for the policy, and %s.", pl.because)
		pl.how = "Name the Atlassian team that gets such policies with --escalation-owner-team, and plan again."
	case !teams[owner]:
		pl.code = "owner_team_unusable"
		pl.why = fmt.Sprintf("PagerDuty lists no team for the policy, and --escalation-owner-team names the team %s, which is not among the teams that have Operations on this site.", review.Quote(owner))
		pl.how = "Turn Operations on for the team or name another, and plan again."
	default:
		pl.team = owner
	}
	return pl
}

// note says where n policies without a PagerDuty team go.
func (pl placement) note(n int) string {
	what := count(n, "escalation policy has", "escalation policies have") + " no PagerDuty team"
	switch {
	case pl.code != "":
		return fmt.Sprintf("%s, and %s. Such a policy is not migrated until --escalation-owner-team names a team that has Operations.", what, pl.because)
	case pl.team != "":
		return fmt.Sprintf("%s, and %s. Such a policy goes to the Atlassian team %s, which --escalation-owner-team names.", what, pl.because, review.Quote(pl.team))
	}
	return what + ". Such a policy becomes a global escalation of the site."
}

// planner holds what every policy's choice is decided from.
type planner struct {
	s    Step
	in   run.PlanInput
	asOf time.Time // Use the same coverage cutoff for every policy in this plan.
	// users are the PagerDuty users the users step read, each of which it
	// plans an item for. A target that is not one of them has no item to
	// take an account from.
	users map[string]bool
	// escalations are the IDs of the site's escalations, and taken their
	// names with the names chosen for the policies before this one.
	escalations, taken map[string]bool
	// held counts the escalations of each team: those the site has, and
	// those the plan creates for the policies before this one.
	held map[string]int
	// own are the names of the escalations JSM gives the teams this plan
	// turns Operations on for.
	own map[string]bool
	// teams are the teams that have Operations.
	teams map[string]bool
	// planned is what the plan does for each PagerDuty team, as the teams
	// step plans it.
	planned map[string]plannedTeam
	home    placement
	// uses are the services that use each policy. unlinked means PagerDuty
	// gave a service without its policy, so a policy that looks unused may
	// not be.
	uses     map[string][]service
	unlinked bool
	// incomplete means the site's escalations were not read in full.
	incomplete bool
}

// planner gathers what the choices are decided from out of both snapshots.
func (s Step) planner(ctx context.Context, in run.PlanInput) (*planner, error) {
	p := &planner{
		s: s, in: in, asOf: time.Now(), users: map[string]bool{}, escalations: map[string]bool{}, taken: map[string]bool{},
		teams: map[string]bool{}, uses: map[string][]service{}, held: map[string]int{}, own: map[string]bool{},
	}
	users, err := in.PagerDuty.List(ctx, usersStep, userKind)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		p.users[u.ID] = true
	}
	services, err := stored[service](ctx, in.PagerDuty, serviceKind)
	if err != nil {
		return nil, err
	}
	for _, svc := range services {
		if svc.Policy == "" {
			p.unlinked = true
			continue
		}
		p.uses[svc.Policy] = append(p.uses[svc.Policy], svc)
	}
	existing, err := stored[escalation](ctx, in.JSM, escalationKind)
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		p.escalations[e.ID] = true
		if e.Name != "" {
			p.taken[e.Name] = true
		}
		if e.Team != "" {
			p.held[e.Team]++
		}
	}
	teams, err := stored[opsTeam](ctx, in.JSM, teamKind)
	if err != nil {
		return nil, err
	}
	for _, t := range teams {
		p.teams[t.ID] = true
	}
	site, read, err := globalEndpoint(ctx, in.JSM)
	if err != nil {
		return nil, err
	}
	p.incomplete = !read
	p.home = s.teamless(site.Available, p.teams)
	if p.planned, err = s.plannedTeams(ctx, in); err != nil {
		return nil, err
	}
	// JSM gives a team an escalation of its own when Operations is turned
	// on for it, which is after the plan is made. It takes a place in the
	// team and, on the whole site, its name.
	counted := map[string]bool{}
	for source, t := range p.planned {
		if !t.operations {
			continue
		}
		if at := (payload{Team: t.jsm, TeamOf: source}).slot(); !counted[at] {
			counted[at] = true
			p.held[at]++
		}
		if t.name != "" {
			p.own[ownName(t.name)], p.taken[ownName(t.name)] = true, true
		}
	}
	return p, nil
}

// decide decides what the plan does with pol. Every reason that keeps a
// policy from being migrated is collected, not only the first, so the
// operator sees all of them in one plan.
func (p *planner) decide(pol policy) choice {
	c := choice{create: payload{JSMPlan: p.s.JSMPlan}}
	if prior, ok := p.in.Mappings.Find(review.Ref{Type: policyRef, ID: pol.ID}, escalationRef); ok {
		c.linked = true
		switch {
		case p.incomplete:
			c.action, c.summary = review.Manual, notRead
		case !p.escalations[prior.ID]:
			// Not that it is gone: the read can be older than the run that
			// made the escalation.
			c.action, c.summary = review.Manual, "The JSM escalation an earlier run made of this policy is not in the read of JSM this plan used."
			c.note(messages.ManualTask, "link_gone",
				"An earlier run migrated this policy to the JSM escalation %s, which is not in the read of JSM this plan used, so nothing more is done for it. "+
					"A plan that reads PagerDuty alone uses an earlier read of JSM, which can be older than that run. "+
					"Plan again with a read of JSM first, either a full plan or plan --only jsm. "+
					"Only if the escalation is still not found, create it by hand, or use a separate workspace to migrate the policy again.", review.Quote(prior.ID))
		default:
			c.action, c.jsm = review.Map, &prior
			c.summary = fmt.Sprintf("Already migrated to the JSM escalation %s by an earlier run.", review.Quote(prior.ID))
		}
		return c
	}
	if pol.Unreadable != "" {
		c.leave("policy_unreadable", pol.Unreadable, "Nothing is put in the place of what is missing. "+byHand)
	}
	levels := p.rules(pol, &c)
	p.name(pol, &c)
	if !p.incomplete {
		p.place(pol, &c)
		p.room(&c)
	}
	switch {
	case len(c.reasons) > 0:
		c.action, c.summary = review.Manual, "Not migrated. "+strings.Join(c.reasons, " ")
	case p.incomplete:
		c.action, c.summary = review.Manual, notRead
	default:
		c.action = review.Create
		p.taken[c.create.Name] = true
		if at := c.create.slot(); at != "" {
			p.held[at]++
		}
		p.describe(pol, levels, &c)
		c.summary = c.create.summary(p.sent(c.create.Rules))
	}
	return c
}

// sent is how many rules the create of rules sends. A rule names an account
// once, so the users an earlier run gave one account count once where they
// are notified at the same time. A user no run has given an account counts
// alone: the account shows only when apply reaches the call.
func (p *planner) sent(rules []rulePayload) int {
	type notified struct {
		delay    int
		id       string
		linked   bool
		schedule bool
	}
	seen := map[notified]bool{}
	for _, r := range rules {
		if r.Schedule != "" {
			seen[notified{delay: r.Delay, id: r.Schedule, schedule: true}] = true
			continue
		}
		who := notified{delay: r.Delay, id: r.User}
		if account, ok := p.in.Mappings.Find(review.Ref{Type: userKind, ID: r.User}, userKind); ok {
			who = notified{delay: r.Delay, id: account.ID, linked: true}
		}
		seen[who] = true
	}
	return len(seen)
}

// summary says what the create of p does, as the plan shows it. sent is the
// number of rules the create sends, which can be under the users it names.
func (p payload) summary(sent int) string {
	where := "as a global escalation"
	switch {
	case p.Team != "":
		where = "in the Atlassian team " + review.Quote(p.Team)
	case p.TeamOf != "":
		where = "in the Atlassian team of the PagerDuty team " + review.Quote(p.TeamOf)
	}
	text := fmt.Sprintf("Create the escalation %s %s, with %s.", nameIn(p.Name), where, count(sent, "rule", "rules"))
	if p.Repeat != nil {
		text += fmt.Sprintf(" It repeats %s, %s after its last rule.", count(p.Repeat.Count, "time", "times"), count(p.Repeat.WaitInterval, "minute", "minutes"))
	}
	return text
}

// rules turns the levels of pol into the rules and the repeat of c's
// escalation, and leaves the policy to the operator for each part of them
// that is not carried over. Of a policy PagerDuty gave without a part of it,
// only what shows without that part is said: its targets and the ways it
// assigns incidents, and nothing that is counted from its delays or its
// repeat count.
func (p *planner) rules(pol policy, c *choice) spread {
	whole := pol.Unreadable == ""
	levels := rulesOf(pol.Levels)
	if len(levels.unknown) > 0 {
		c.leave("strategy_unknown",
			fmt.Sprintf("The way PagerDuty assigns an incident among the targets of %s is one this tool does not know.", ruleNumbers(levels.unknown)),
			"Nothing is guessed about who such a rule notifies. "+byHand)
	}
	if level, minutes, over := overADay(delays(pol.Levels)); whole && over {
		c.leave("delay_over_a_day",
			fmt.Sprintf("Escalation rule %d is reached %d minutes after the incident, and a JSM escalation rule waits at most %d.", level, minutes, maxDelay),
			byHand)
	}

	var unavailable, rechecks, blocked, unsupported, missing, types []string
	var hasResponder bool
	for _, t := range levels.others {
		if t.Kind == scheduleTarget {
			unsupported = append(unsupported, t.ID)
		} else {
			types = append(types, t.Type)
		}
	}
	for _, r := range levels.rules {
		if r.Schedule != "" {
			recipient, ok := schedules.PlannedRecipient(r.Schedule, p.in.Earlier)
			if !ok {
				verified, recheck := schedules.ActivationStatus(p.in.Mappings, r.Schedule)
				switch {
				case recheck != "" && p.in.Earlier[recheck].Action == review.Verify:
					rechecks = append(rechecks, recheck)
				case !verified:
					unavailable = append(unavailable, r.Schedule)
				case whole && levels.supported():
					// ScheduleTargets intentionally skips checks for policies
					// whose targets cannot be translated.
					blocked = append(blocked, "schedules/"+r.Schedule)
				}
				continue
			}
			if c.create.Schedules == nil {
				c.create.Schedules = make(map[string]schedules.Recipient)
			}
			c.create.Schedules[r.Schedule] = recipient
			hasResponder = hasResponder || recipient.HasCoverageAfter(p.asOf)
		} else if !p.users[r.User] {
			missing = append(missing, r.User)
		} else {
			hasResponder = true
		}
	}
	var left []string
	for _, group := range []struct {
		what string
		ids  []string
	}{
		{"schedules without a verified active destination: ", unavailable},
		{"incomplete activations to recheck: ", rechecks},
		{"active schedule checks to review: ", blocked},
		{"schedules on rules with an unsupported assignment strategy: ", unsupported},
		{"users that are not among the PagerDuty users the plan read: ", missing},
		{"targets of a type this tool does not know: ", types},
	} {
		if len(group.ids) > 0 {
			slices.Sort(group.ids)
			left = append(left, group.what+listIDs(slices.Compact(group.ids)))
		}
	}
	if len(left) > 0 {
		next := byHand
		if len(unavailable)+len(rechecks)+len(blocked) > 0 {
			next = "Resolve the listed schedule items and run a fresh plan in the default schedule mode or with --schedules activate. Resolve any other missing targets or create the escalation by hand."
			if len(unavailable) > 0 {
				next = "Enable only schedules that are still disabled: choose them in the review's plan form or plan with --activate-schedules, then apply. " + next
			}
			if len(rechecks) > 0 {
				next = "Keep routing on PagerDuty until the listed read-only rechecks pass. " + next
			}
		}
		c.leave("target_not_migrated",
			"The policy notifies targets that are not migrated: "+strings.Join(left, "; ")+".",
			"An escalation without them would look migrated until an incident needs them, so none is created. "+next)
	}
	if !whole {
		return levels
	}
	if len(left) == 0 && levels.supported() {
		if !hasResponder && len(c.create.Schedules) > 0 {
			c.leave("no_remaining_responders",
				"No current or upcoming responder remains in the reviewed schedule timelines.",
				"Review schedule coverage and plan again.")
		}
		var gaps []string
		for i, level := range pol.Levels {
			if i+1 < len(pol.Levels) && level.Delay > 0 && !levelCovered(level, c.create.Schedules) {
				gaps = append(gaps, fmt.Sprintf("Escalation rule %d has a coverage gap. A fixed delay of %d minutes could notify the next level late.", i+1, level.Delay))
			}
		}
		if len(gaps) > 0 {
			c.leave("schedule_coverage_gap", strings.Join(gaps, " "),
				"Review coverage across the recipients of each affected rule. "+byHand)
		}
	}
	if n := p.sent(levels.rules); n > maxRules {
		c.leave("too_many_rules",
			fmt.Sprintf("The policy spreads into %d rules in JSM, one for each recipient a rule notifies, and a JSM escalation holds at most %d.", n, maxRules),
			"An escalation cut to fit would stop notifying where the policy carries on, so none is created. "+byHand)
	}

	repeat, why := repeatOf(pol)
	if why != "" {
		c.leave("repeat_unsupported", why, byHand)
	}
	if plan, without := withoutRepeat[p.s.JSMPlan]; without && pol.Loops > 0 {
		c.leave("repeat_not_in_plan",
			fmt.Sprintf("PagerDuty repeats the policy %s, and %s has no repeat for an escalation.", count(pol.Loops, "time", "times"), plan),
			"An escalation without its repeat would stop where the policy carries on, so none is created. Create it by hand, or plan again once the site is on JSM Premium or Enterprise, which have repeat.")
	}
	c.create.Rules, c.create.Repeat = levels.rules, repeat
	return levels
}

// name gives c's escalation a name that is free among the site's
// escalations and those of the policies before pol, or leaves the policy to
// the operator when it has none to give.
func (p *planner) name(pol policy, c *choice) {
	name, _ := uniqueName(pol.Name, pol.ID, p.taken)
	// Screened again: the policy's ID after the name can read as what
	// neither is alone.
	if name == "" || len(credentials.DetectSecrets(name)) != 0 {
		c.leave("name_unusable",
			"The policy has no name an escalation can take: it is empty, or it holds sensitive data, such as a phone number, which the workspace never stores.",
			byHand)
		return
	}
	c.create.Name = name
}

// place sends c's escalation to the team of pol, or leaves the policy to the
// operator when it has nowhere to go.
func (p *planner) place(pol policy, c *choice) {
	if len(pol.Teams) == 0 {
		if p.home.code != "" {
			c.leave(p.home.code, p.home.why, p.home.how)
		}
		c.create.Team = p.home.team
		return
	}
	// The first team: an escalation belongs to one.
	source := pol.Teams[0]
	planned, known := p.planned[source]
	const later = "Plan again once the team is migrated, or create the escalation by hand in JSM."
	switch {
	case known && planned.hosts():
		// The team's ID is taken from its item when the escalation is
		// created: a team the run creates has none yet.
		c.create.TeamOf, c.create.Team, c.operations = source, planned.jsm, planned.operations
	case known && planned.action == review.Skip:
		c.leave("team_not_migrated",
			fmt.Sprintf("The policy belongs to the PagerDuty team %s, which the plan leaves out.", review.Quote(source)),
			"Choose an Atlassian team for it with plan review-teams and plan again, or create the escalation by hand in JSM.")
	case known:
		c.leave("team_not_migrated",
			fmt.Sprintf("The policy belongs to the PagerDuty team %s, which this plan does not migrate. The item %s says why.", review.Quote(source), review.Quote(teamItemKey(source))),
			later)
	default:
		p.follow(source, c, later)
	}
}

// room leaves the policy to the operator when the team its escalation goes
// to holds as many as a team can. The policies without a PagerDuty team all
// go to one team, so it is the plan that sees a team fill up, before apply
// is refused one create at a time.
func (p *planner) room(c *choice) {
	at := c.create.slot()
	if at == "" || p.held[at] < maxInTeam {
		return
	}
	team := "The Atlassian team " + review.Quote(c.create.Team)
	if c.create.Team == "" {
		team = "The Atlassian team this plan creates for the PagerDuty team " + review.Quote(c.create.TeamOf)
	}
	why := fmt.Sprintf("%s holds %d escalations, with those this plan creates before this one, and a team holds at most %d.", team, p.held[at], maxInTeam)
	if c.operations {
		why = fmt.Sprintf("%s gets %d escalations in this plan, with the one JSM gives a team when Operations is turned on, and a team holds at most %d.", team, p.held[at], maxInTeam)
	}
	how := "Make room in the team, or send the policies that have no PagerDuty team to another team with --escalation-owner-team, and plan again. Or create the escalation by hand in JSM."
	if c.create.TeamOf != "" {
		how = "Create the escalation by hand in JSM, or plan again once the team has room."
	}
	c.leave("team_full", why, how)
}

// follow sends c's escalation to the Atlassian team an earlier run linked
// the PagerDuty team to. It is for a team no item of the plan is about: one
// that PagerDuty no longer lists, which a policy can still name.
func (p *planner) follow(source string, c *choice, later string) {
	team, linked := p.in.Mappings.Find(review.Ref{Type: teamRef, ID: source}, teamRef)
	id := teamID(team.ID)
	switch {
	case !linked:
		c.leave("team_not_migrated",
			fmt.Sprintf("No Atlassian team is known for the policy's PagerDuty team %s: the plan migrates no such team, and no earlier run linked it.", review.Quote(source)),
			later)
	case !p.teams[id]:
		c.leave("team_without_operations",
			fmt.Sprintf("The policy's PagerDuty team was migrated to the Atlassian team %s, which is not among the teams that have Operations on this site.", review.Quote(id)),
			"Turn Operations on for the team and plan again, or create the escalation by hand in JSM.")
	default:
		c.create.Team = id
	}
}

// describe notes what the migration changes about a policy it creates an
// escalation for, beyond the call itself, and gives the escalation its
// description.
func (p *planner) describe(pol policy, levels spread, c *choice) {
	info := func(code, format string, args ...any) { c.note(messages.Information, code, format, args...) }
	if name := c.create.Name; name != pol.Name {
		short := strings.TrimSpace(cut(pol.Name, maxName))
		switch {
		case name == short:
			info("name_changed", "The policy's name is longer than the %d characters a JSM escalation's name takes, so it is cut there.", maxName)
		case reserved(short):
			info("name_changed", "JSM takes no escalation named %s, so the policy's ID is added to the name: %s.", nameIn(short), nameIn(name))
		case p.own[short]:
			info("name_changed", "JSM gives a team this plan turns Operations on for an escalation of its own named %s, so the policy's ID is added to the name: %s.",
				nameIn(short), nameIn(name))
		default:
			info("name_changed", "An escalation named %s is on the site already, or is planned for another policy, so the policy's ID is added to the name: %s.",
				nameIn(short), nameIn(name))
		}
	}
	text, shortened := descriptionOf(pol.Description)
	switch {
	// Screened again: a cut can leave what the whole text did not read as.
	case pol.DescriptionWithheld || sensitive(text):
		info("description_withheld", "The description reads as holding sensitive data, such as a phone number or a credential, so the escalation is created without one.")
	case shortened:
		c.create.Description = text
		info("description_cut", "The description is longer than the %d characters a JSM escalation takes, so it is cut there.", maxDescription)
	default:
		c.create.Description = text
	}
	if len(levels.roundRobin) > 0 {
		c.inTurn = true
		info("round_robin",
			"PagerDuty assigns an incident that reaches %s to one of its targets in turn. A JSM rule notifies its one recipient, so the escalation notifies every target of such a rule. "+
				"This rule of the migration is provisional and may change.", ruleNumbers(levels.roundRobin))
	}
	if len(pol.Teams) > 1 {
		info("extra_teams", "PagerDuty lists %d teams for this policy. An escalation belongs to one team, so it goes to the first, %s.", len(pol.Teams), review.Quote(pol.Teams[0]))
	}

	services := p.uses[pol.ID]
	if len(services) == 0 && !p.unlinked {
		info("unused", "No PagerDuty service uses this policy.")
	}
	var settings []string
	for _, s := range settingWords {
		var ids []string
		for _, svc := range services {
			if slices.Contains(svc.Settings, s.setting) {
				ids = append(ids, svc.ID)
			}
		}
		if len(ids) > 0 {
			settings = append(settings, s.words+" on "+listIDs(ids))
		}
	}
	if len(settings) > 0 {
		info("service_settings",
			"Services that use this policy have settings that change how an incident escalates in PagerDuty, and that a JSM escalation does not hold: %s.", strings.Join(settings, "; "))
	}
	if len(pol.Teams) == 0 {
		return
	}
	var others []string
	for _, svc := range services {
		if len(svc.Teams) > 0 && !slices.Contains(svc.Teams, pol.Teams[0]) {
			others = append(others, svc.ID)
		}
	}
	if len(others) > 0 {
		info("services_other_team",
			"These services use the policy and belong to another PagerDuty team than the policy's: %s. The escalation is created in the policy's team only, and this build makes no copy for the others.",
			listIDs(others))
	}
}

// Plan plans one item per PagerDuty escalation policy: a create for a policy
// that JSM can hold as it is, a map for one an earlier run migrated, and a
// manual item with the reason for every other.
func (s Step) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	policies, err := stored[policy](ctx, in.PagerDuty, policyKind)
	if err != nil {
		return run.Planned{}, err
	}
	var plan run.Planned
	if len(policies) == 0 {
		return plan, nil
	}
	step := func(class messages.Class, code, text string) {
		plan.Messages = append(plan.Messages, messages.Message{Class: class, Code: code, Text: text})
	}
	ref := func(pol policy) *review.Ref { return &review.Ref{Type: policyRef, ID: pol.ID} }
	if s.JSMPlan == "" {
		// The site's JSM plan decides where a policy goes and whether it may
		// repeat, so nothing is decided without it.
		for _, pol := range policies {
			plan.Items = append(plan.Items, review.Item{
				Key: itemKey(pol.ID), Action: review.Manual, PagerDuty: ref(pol),
				Summary: "Not planned, because the site's JSM plan is not stated.",
			})
		}
		step(messages.ManualTask, "escalations_need_jsm_plan",
			"Where an escalation policy goes, and whether it can repeat, depends on the site's JSM plan, which is not stated. State it with --jsm-plan and plan again.")
		return plan, nil
	}

	p, err := s.planner(ctx, in)
	if err != nil {
		return run.Planned{}, err
	}
	teamless, enabled := 0, 0
	var inTurn []string
	for _, pol := range policies {
		c := p.decide(pol)
		it := review.Item{Key: itemKey(pol.ID), Action: c.action, Summary: c.summary, PagerDuty: ref(pol), JSM: c.jsm}
		switch {
		case c.action != review.Create:
		case !s.UsersVerified:
			// No target has a verified account in such a plan, so it shows
			// what a plan that verifies users would do, and records no call.
			it.Action = review.Manual
			it.Summary = "Review only, nothing is written. With a user provisioning policy: " + c.summary
		default:
			if it.Payload, err = json.Marshal(c.create); err != nil {
				return run.Planned{}, err
			}
			for _, r := range c.create.Rules {
				if r.Schedule != "" {
					it.DependsOn = append(it.DependsOn, schedules.RecipientKey(r.Schedule))
				} else {
					it.DependsOn = append(it.DependsOn, userKey(r.User))
				}
			}
			if len(c.create.Schedules) > 0 {
				for _, id := range slices.Sorted(maps.Keys(c.create.Schedules)) {
					it.Details = append(it.Details, "Notify the on-call responders of PagerDuty schedule "+id+" through verified JSM schedule "+c.create.Schedules[id].ID+".")
				}
				it.Details = append(it.Details, "To roll back, remove this escalation’s schedule references before removing any schedule.")
			}
			if team := c.create.TeamOf; team != "" {
				it.DependsOn = append(it.DependsOn, teamItemKey(team))
				if c.operations {
					it.DependsOn = append(it.DependsOn, operationsKey(team))
					enabled++
				}
			}
			slices.Sort(it.DependsOn)
			it.DependsOn = slices.Compact(it.DependsOn)
			if c.inTurn {
				inTurn = append(inTurn, pol.ID)
			}
		}
		plan.Items = append(plan.Items, it)
		for _, m := range c.notes {
			m.Item = it.Key
			plan.Messages = append(plan.Messages, m)
		}
		// A policy whose team has no ID has a team, which is not known.
		if len(pol.Teams) == 0 && pol.Unreadable != noTeamID && !c.linked {
			teamless++
		}
	}
	if len(inTurn) > 0 {
		// Notifying more people than before is not for a note to say: the
		// operator accepts it before apply, once for the plan.
		step(messages.Warning, "escalations_round_robin", fmt.Sprintf(
			"%s every target of a rule that PagerDuty assigns to one of its targets in turn, so more people are notified than in PagerDuty: %s. "+
				"The note of such a policy names the rules. This rule of the migration is provisional and may change.",
			count(len(inTurn), "policy becomes an escalation that notifies", "policies become escalations that notify"), listIDs(inTurn)))
	}
	if teamless > 0 && !p.incomplete {
		step(messages.Information, "escalations_teamless", p.home.note(teamless))
	}
	if enabled > 0 {
		step(messages.Information, "escalations_team_defaults_kept", fmt.Sprintf(
			"%s to a team this plan turns Operations on for. JSM gives such a team an escalation of its own, and the team's default routing rule sends alerts to that one. "+
				"After migration, run plan --review-defaults to choose and confirm a replacement for each team. A recommendation alone leaves routing, the escalation and the schedule unchanged.",
			count(enabled, "escalation goes", "escalations go")))
	}
	step(messages.Information, "escalations_settings_not_migrated",
		"PagerDuty's on-call hand-off notification setting and the tags of an escalation policy are not migrated.")
	return plan, nil
}

// PagerDuty can skip an uncovered first level immediately. JSM rules have
// fixed delays, so conservatively check every level with a delayed successor.
func levelCovered(l level, planned map[string]schedules.Recipient) bool {
	var recipients []schedules.Recipient
	for _, t := range l.Targets {
		if t.Kind == userTarget {
			return true
		}
		recipients = append(recipients, planned[t.ID])
	}
	return schedules.CoverTogether(recipients)
}

// ScheduleTargets includes linked policies only for a team default review.
// A schedule need not list its policies in reverse.
func ScheduleTargets(ctx context.Context, in run.PlanInput) (map[string]bool, error) {
	policies, err := stored[policy](ctx, in.PagerDuty, policyKind)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool)
	for _, pol := range policies {
		if _, linked := in.Mappings.Find(review.Ref{Type: policyRef, ID: pol.ID}, escalationRef); linked {
			if err := activeTargets(in, pol.ID, ids); err != nil {
				return nil, err
			}
			continue
		}
		if pol.Unreadable != "" {
			continue
		}
		levels := rulesOf(pol.Levels)
		if !levels.supported() {
			continue
		}
		for _, r := range levels.rules {
			if r.Schedule != "" {
				ids[r.Schedule] = true
			}
		}
	}
	return ids, nil
}
