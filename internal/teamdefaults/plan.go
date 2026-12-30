// Package teamdefaults reviews a team's generated alert path after migration.
// Only an explicit team choice can produce writes in the reviewed plan.
package teamdefaults

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/services"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/teams"
)

type Step struct {
	Teams    teams.Step
	Services services.Step
	mappings run.Mappings
}

func (Step) Name() string { return "team_defaults" }

func (s Step) WithMappings(m run.Mappings) discover.Reader {
	s.mappings = m
	return s
}

type enabledTeam struct {
	source     string
	defaults   teams.Defaults
	attempt    run.Attempt
	reassigned bool
}

// A team mapping alone doesn't say who enabled Operations. Never adopt an
// existing configuration, even if it looks exactly like the generated one.
func enabled(m run.Mappings) ([]enabledTeam, error) {
	var out []enabledTeam
	for l := range m.All() {
		if l.PagerDuty.Type != "team" || l.JSM.Type != "team" || l.Item != "teams/"+l.PagerDuty.ID {
			continue
		}
		a := m.LatestAttempt(l.Item + "/operations")
		if a.State != review.Done || a.JSM != l.JSM || len(a.Receipt) == 0 {
			continue
		}
		var d teams.Defaults
		if err := json.Unmarshal(a.Receipt, &d); err != nil || d.Team != l.JSM.ID || d.Request == "" || d.Fingerprint == "" {
			return nil, errors.New("invalid team enablement receipt")
		}
		team := enabledTeam{source: l.PagerDuty.ID, defaults: d, attempt: a}
		// Once the rule has moved, its new target must never be treated
		// as another generated escalation. Only resume can finish that run.
		key := "team_defaults/" + team.source
		change := m.LatestAttempt(key)
		if change.PlanVersion > a.PlanVersion && change.State == review.Done && change.JSM == (review.Ref{Type: route, ID: d.Route}) {
			removed := func(kind, id string) bool {
				r := m.LatestAttempt(key + "/" + kind)
				return r.RunID == change.RunID && r.State == review.Done && r.JSM == (review.Ref{Type: kind, ID: id})
			}
			if removed(escalationKind, d.Escalation) && removed(scheduleKind, d.Schedule) {
				continue
			}
			team.reassigned = true
		}
		out = append(out, team)
	}
	slices.SortFunc(out, func(a, b enabledTeam) int { return cmp.Compare(a.source, b.source) })
	return out, nil
}

type check struct {
	RunID   string
	Problem string
}

func (s Step) Read(ctx context.Context, side review.Side, w *discover.Writer) error {
	if side != review.JSM {
		return nil
	}
	list, err := enabled(s.mappings)
	if err != nil {
		return err
	}
	for _, team := range list {
		if team.reassigned {
			continue
		}
		result := check{RunID: team.attempt.RunID}
		if err := s.Teams.CheckDefaults(ctx, team.defaults); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A problem here rules out cleanup for this team only.
			result.Problem = "Review the defaults in JSM (" + err.Error() + ")."
		}
		if err := w.Put("check", team.source, result); err != nil {
			return err
		}
	}
	return nil
}

type option struct {
	policy, id, name string
	count            int
	target           escalations.Replacement
	schedules        map[string]schedules.Recipient
	checks           []string
}

func serviceCounts(links []services.Link) map[string]map[string]int {
	counts := map[string]map[string]int{}
	seen := map[string]bool{}
	for _, l := range links {
		if l.LeftOut || l.OwnerTeam == "" || l.Policy == "" || l.Service == "" || seen[l.Service] {
			continue
		}
		seen[l.Service] = true
		if counts[l.OwnerTeam] == nil {
			counts[l.OwnerTeam] = map[string]int{}
		}
		counts[l.OwnerTeam][l.Policy]++
	}
	return counts
}

// recommend counts only eligible policies. A tie must never be resolved
// by iteration order or the alphabetical order used for display.
func recommend(options []option, counts map[string]int) string {
	best, policy := 0, ""
	for i, o := range options {
		n := counts[o.policy]
		options[i].count = n
		switch {
		case len(options) == 1 || n > best:
			best, policy = n, o.policy
		case n == best:
			policy = ""
		}
	}
	return policy
}

// The escalations step records ownership from the team-scoped list. Require
// that read and the journal of the actual write to agree on the same ID.
type escalation struct {
	Name, Team string
	Enabled    bool
}

func candidates(ctx context.Context, in run.PlanInput) (map[string][]option, error) {
	out := map[string][]option{}
	for l := range in.Mappings.All() {
		if !l.Called || l.PagerDuty.Type != "escalation_policy" || l.JSM.Type != "escalation" || l.Item != "escalations/"+l.PagerDuty.ID {
			continue
		}
		it := in.Earlier[l.Item]
		a := in.Mappings.LatestAttempt(l.Item)
		if it.Action != review.Map || it.JSM == nil || *it.JSM != l.JSM || a.State != review.Done || a.JSM != l.JSM || in.JSM.ID() <= a.LastReadAtStart {
			continue
		}
		var e escalation
		ok, err := in.JSM.Get(ctx, "escalations", "escalation", l.JSM.ID, &e)
		if err != nil {
			return nil, err
		}
		if ok && e.Team != "" && e.Enabled {
			o := option{policy: l.PagerDuty.ID, id: l.JSM.ID, name: e.Name}
			if len(a.Receipt) == 0 {
				continue
			}
			if err := json.Unmarshal(a.Receipt, &o.target); err != nil {
				return nil, err
			}
			if o.target.Team != e.Team || o.target.ID != o.id || o.target.Fingerprint == "" {
				continue
			}
			out[e.Team] = append(out[e.Team], o)
		}
	}
	return out, nil
}

func (s Step) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	var plan run.Planned
	list, err := enabled(in.Mappings)
	if err != nil || len(list) == 0 {
		return plan, err
	}
	links, err := s.Services.Links(ctx, in.PagerDuty)
	if err != nil {
		return plan, err
	}
	counts := serviceCounts(links)
	options, err := candidates(ctx, in)
	if err != nil {
		return plan, err
	}
	for _, team := range list {
		key := "teams/" + team.source
		it := in.Earlier[key]
		if it.Action != review.Map || it.JSM == nil || *it.JSM != team.attempt.JSM {
			continue
		}
		item := review.Item{Key: s.Name() + "/" + team.source, Action: review.Skip, DependsOn: []string{key}}
		d := team.defaults
		if team.reassigned {
			item.Summary = "The default rule for team " + review.Quote(d.Team) + " was reassigned. Check the previous run report and review any remaining generated objects in JSM."
			plan.Items = append(plan.Items, item)
			plan.Messages = append(plan.Messages, messages.Message{Class: messages.ManualTask, Item: item.Key, Code: "team_defaults_partial", Text: item.Summary})
			continue
		}
		var target struct {
			Name       string
			Operations bool
		}
		active, err := in.JSM.Get(ctx, "teams", "team", d.Team, &target)
		if err != nil {
			return plan, err
		}
		var result check
		found, err := in.JSM.Get(ctx, s.Name(), "check", team.source, &result)
		if err != nil {
			return plan, err
		}
		var current escalation
		present, err := in.JSM.Get(ctx, "escalations", "escalation", d.Escalation, &current)
		if err != nil {
			return plan, err
		}
		reason := ""
		switch {
		case !in.JSM.Complete() || !in.PagerDuty.Complete():
			reason = "The inventory is incomplete. Run a full plan again."
		case !active || !target.Operations || !found || result.RunID != team.attempt.RunID || in.JSM.ID() <= team.attempt.LastReadAtStart || in.Earlier[key+"/operations"].Action == review.Create:
			reason = "Read JSM again after Operations is enabled."
		case result.Problem != "":
			reason = result.Problem
		case !d.ValidFor(in.JSM.Read().ID) || mapped(in.Mappings, d):
			reason = "The generated objects are mapped or the original evidence is incomplete."
		case !present || !current.Enabled || current.Team != d.Team:
			reason = "The recorded default escalation was not found in this team."
		default:
			item.Details = append(item.Details, "Current default escalation "+label(current.Name, d.Escalation)+".")
			var eligible []option
			for _, o := range options[d.Team] {
				if o.id == d.Escalation {
					continue
				}
				if in.ChooseDefault != nil {
					var ready bool
					o.schedules, o.checks, ready = o.target.Checks(in, d.Schedule)
					if !ready {
						item.Details = append(item.Details, "Cannot use "+label(o.name, o.id)+" without a successful creation record and current recipient checks.")
						continue
					}
				}
				eligible = append(eligible, o)
			}
			prompt := run.DefaultReview{Team: label(target.Name, d.Team), Current: label(current.Name, d.Escalation), Schedule: review.Quote(d.Schedule)}
			prompt.Options, reason = describe(&item, eligible, counts[team.source])
			if in.ChooseDefault != nil && len(eligible) > 0 {
				chosen, err := in.ChooseDefault(ctx, prompt)
				if err != nil {
					return plan, err
				}
				if chosen != "" {
					items, err := confirmed(team, eligible, chosen)
					if err != nil {
						return plan, err
					}
					items[0].Details = item.Details
					plan.Items = append(plan.Items, items...)
					continue
				}
				reason = "The operator did not confirm a replacement."
			}
		}
		item.Summary = "Keep the JSM defaults for team " + label(target.Name, d.Team) + ". " + reason
		plan.Items = append(plan.Items, item)
		plan.Messages = append(plan.Messages, messages.Message{Class: messages.Information, Item: item.Key, Code: "team_defaults_kept", Text: item.Summary})
	}
	return plan, nil
}

func label(name, id string) string {
	if name == "" {
		return review.Quote(id)
	}
	return review.Quote(name) + " (" + review.Quote(id) + ")"
}

func describe(item *review.Item, options []option, counts map[string]int) ([]run.DefaultOption, string) {
	if len(options) == 0 {
		return nil, "No migrated replacement was verified in this team."
	}
	best := recommend(options, counts)
	var choices []run.DefaultOption
	slices.SortFunc(options, func(a, b option) int {
		return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(a.policy, b.policy))
	})
	for _, o := range options {
		choices = append(choices, run.DefaultOption{Policy: o.policy, Label: o.label(), Recommended: o.policy == best})
		suffix := ""
		if o.policy == best {
			suffix = " Recommended."
		}
		item.Details = append(item.Details, o.label()+"."+suffix)
		item.DependsOn = append(item.DependsOn, "escalations/"+o.policy)
	}
	if best == "" {
		return choices, "No recommendation because the highest service count is tied. Run plan --review-defaults to choose for this team."
	}
	return choices, "Review only. Run plan --review-defaults for separate confirmation for this team."
}

func (o option) label() string {
	unit := "services"
	if o.count == 1 {
		unit = "service"
	}
	return fmt.Sprintf("%s from policy %s, %d %s", label(o.name, o.id), review.Quote(o.policy), o.count, unit)
}

func mapped(links run.Mappings, d teams.Defaults) bool {
	for l := range links.All() {
		if l.JSM.ID == d.Schedule || l.JSM.ID == d.Escalation || l.JSM.ID == d.Route {
			return true
		}
	}
	return false
}
