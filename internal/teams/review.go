package teams

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// TeamSubjects are the PagerDuty teams of in for the team review, in the
// plan's order. What is proposed for each is what a plan without any
// decision does, so the review shows the operator's earlier choice beside
// the proposal it changes.
func (s Step) TeamSubjects(ctx context.Context, in run.PlanInput) ([]review.TeamSubject, error) {
	source, err := sourceTeams(ctx, in.PagerDuty)
	if err != nil {
		return nil, err
	}
	targets, err := targetTeams(ctx, in.JSM)
	if err != nil {
		return nil, err
	}
	undecided := s
	undecided.Decisions = nil
	p := undecided.planner(in, source, targets)
	if p.incomplete {
		// A team that looks absent may only be unread, and a choice among
		// half the teams would be made without the one that matters.
		return nil, messages.ValidationFailed(errors.New("the plan did not read the organization's teams in full, so there is nothing sound to choose from; plan again"))
	}

	// An Atlassian team takes the place of one PagerDuty team, so one that
	// an earlier run linked is no choice for another.
	linkedTo := map[string]string{}
	for _, t := range source {
		if prior, ok := in.Mappings.Find(review.Ref{Type: teamKind, ID: t.ID}, teamKind); ok {
			linkedTo[prior.ID] = t.ID
		}
	}
	var active []targetTeam
	for _, t := range targets {
		if t.active() {
			active = append(active, t)
		}
	}
	slices.SortFunc(active, func(a, b targetTeam) int {
		return cmp.Or(strings.Compare(nameKey(a.Name), nameKey(b.Name)), strings.Compare(a.ID, b.ID))
	})

	out := make([]review.TeamSubject, 0, len(source))
	for _, t := range source {
		c := p.decide(t)
		sub := review.TeamSubject{ID: t.ID, Members: len(t.Members), Proposed: string(c.action), Reason: c.summary}
		if !t.NameWithheld {
			sub.Name = t.Name
		}
		switch d := s.Decisions[t.ID]; d.Kind {
		case DecisionCreate:
			sub.Choice = review.TeamCreate
		case DecisionSkip:
			sub.Choice = review.TeamSkip
		case DecisionMap:
			sub.Choice = d.Team
		}
		if prior, ok := in.Mappings.Find(review.Ref{Type: teamKind, ID: t.ID}, teamKind); ok {
			// Linked for good: also to a team that is gone, which the plan
			// reports and no other choice gets around.
			sub.Linked = prior.ID
			if target, found := targets[prior.ID]; found && !target.NameWithheld {
				sub.LinkedName = target.Name
			}
			out = append(out, sub)
			continue
		}
		usable := !t.NameWithheld && t.Name != ""
		sub.Create = usable
		sub.NameTaken = usable && len(p.byName[nameKey(t.Name)]) > 0
		var same, others []review.TeamOption
		for _, target := range active {
			o := review.TeamOption{ID: target.ID, Membership: membership(target), Operations: target.Operations}
			if !target.NameWithheld {
				o.Name = target.Name
				o.SameName = usable && target.Name != "" && nameKey(target.Name) == nameKey(t.Name)
			}
			if other := linkedTo[target.ID]; other != "" {
				o.Problem = "An earlier run linked it to PagerDuty team " + review.Quote(other) + "."
			}
			if o.SameName {
				same = append(same, o)
			} else {
				others = append(others, o)
			}
		}
		sub.Options = append(same, others...)
		out = append(out, sub)
	}
	return out, nil
}

// membership says in words who adds members to t, which decides what the
// migration can add to it once it is linked.
func membership(t targetTeam) string {
	switch {
	case t.Type == typeExternal:
		return "membership managed in a group or identity provider: no member is added"
	case t.Type == typeOrgManaged:
		return "membership managed by organization admins: only Team Managers are added"
	case t.CanAddMembers != nil && !*t.CanAddMembers:
		return "you may not add members to it: no member is added"
	case t.Type == typeMemberInvite:
		return "invite-only"
	case t.Type == "":
		return ""
	}
	return "open to join"
}
