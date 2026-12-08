package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// specReviewTeams holds the lock for as long as the operator chooses, so
// the plan the choices are made for stays the latest one, and for the plan
// it builds from them. Where it builds none, it says what to run next
// itself: the workspace's state is still that of the plan before.
var specReviewTeams = commandSpec{name: "review-teams", lock: true, ownNext: true}

// newTeam is how the review names the team a create makes.
const newTeam = "a new team"

// runReviewTeams lets the operator choose, for each PagerDuty team of the
// latest plan, the Atlassian team that takes its place: in the terminal, or
// in a CSV that exportPath writes and importPath reads back. The choices
// are saved as the team_decisions setting, which the next plan follows.
// Nothing is approved here and nothing is sent: the plan made from the
// choices is what apply confirms. replan says the choices were saved and
// the caller is to build that plan now, which it does once the store this
// command read from is closed.
func runReviewTeams(ctx context.Context, env *Env, importPath, exportPath string) (replan bool, err error) {
	if importPath == "" && exportPath == "" && (!env.Interactive || env.Output == OutputJSON) {
		return false, fmt.Errorf("the review needs a terminal and text output; "+
			"without them, run '%s' with --export, fill in the decision column and run it with --csv", env.command("plan review-teams"))
	}
	st, err := env.OpenStore(ctx, store.OpenExisting)
	if err != nil {
		return false, err
	}
	defer func() { _ = st.Close() }()
	e := env.newEngine(st)
	v, err := e.Latest(ctx)
	if err != nil {
		return false, err
	}
	if v == nil {
		return false, messages.ValidationFailed(fmt.Errorf("there is no plan to choose teams for yet; run '%s' first", env.command("plan")))
	}
	creds, err := env.credentials(st)
	if err != nil {
		return false, err
	}
	if e.Steps, err = env.Steps(creds.set); err != nil {
		return false, err
	}
	subjects, err := e.TeamSubjects(ctx, v)
	if err != nil {
		return false, err
	}
	if len(subjects) == 0 {
		_, err := fmt.Fprintf(env.Stdout, "Plan v%d has no PagerDuty teams to choose for.\n", v.Version)
		return false, err
	}

	if exportPath != "" {
		file, err := os.OpenFile(exportPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return false, err
		}
		if err := errors.Join(review.WriteTeamChoices(file, subjects), file.Close()); err != nil {
			return false, err
		}
		if env.Output == OutputJSON {
			return false, writeJSON(env.Stdout, map[string]any{"plan_version": v.Version, "exported": exportPath, "teams": len(subjects)})
		}
		_, err = fmt.Fprintln(env.Stdout, env.wrapped(fmt.Sprintf(
			"Wrote the %s of plan v%d to %s. Set decision to create, skip or the ID of an Atlassian team, or leave it empty, then run '%s --csv %s'.",
			count(len(subjects), "PagerDuty team"), v.Version, displayPath(exportPath), env.command("plan review-teams"), exportPath)))
		return false, err
	}

	var decisions []review.TeamDecision
	var clashes map[string][]string
	if importPath != "" {
		file, err := os.Open(importPath)
		if err != nil {
			return false, err
		}
		defer func() { _ = file.Close() }()
		if decisions, err = review.ReadTeamChoices(file, subjects); err != nil {
			return false, messages.ValidationFailed(err)
		}
	} else {
		rows := teamRows(subjects)
		choices, save, err := env.Review(ctx, tui.Review{
			Title: fmt.Sprintf("Choose Atlassian teams: plan v%d", v.Version),
			Users: rows,
			Words: tui.ReviewWords{
				Noun: "team", Label: "PagerDuty team", Target: "team",
				Question: "Which Atlassian team takes this team's place?",
				Nothing:  "There is no Atlassian team to choose for this team: ← and → change the decision.",
			},
			Saving: "Saving writes these choices to team_decisions in this workspace's config.yaml and builds a new plan that follows them. " +
				"It changes nothing in Atlassian: apply confirms that plan. A team left on defer is left out of the plan, like one you skip.",
		})
		if err != nil {
			return false, err
		}
		if !save {
			env.summarize([]string{"Left the team review without saving"})
			_, err := fmt.Fprintln(env.Stdout, "Left the review without saving: the choices are as they were.")
			return false, err
		}
		if len(choices) != len(subjects) {
			return false, fmt.Errorf("the review returned %d decisions for %d teams", len(choices), len(subjects))
		}
		for i, c := range choices {
			choice := teamChoice(subjects[i], c)
			if err := subjects[i].CheckTeamChoice(choice); err != nil {
				return false, messages.ValidationFailed(err)
			}
			if d, keep := subjects[i].Decide(choice); keep {
				decisions = append(decisions, d)
			}
		}
		// The screen takes each team's choice by itself. Two teams sent to
		// one Atlassian team are both left undecided, so that everything
		// else the operator chose is kept.
		decisions, clashes = review.LinkedOnce(decisions)
	}

	saved, err := LoadConfigFile(env.Workspace)
	if err != nil {
		return false, err
	}
	// A flag or the environment that sets the choices wins over the file,
	// so the next plan would not follow what is saved here.
	overridden := strings.TrimSpace(env.Config.TeamDecisions) != strings.TrimSpace(saved.TeamDecisions)
	saved.TeamDecisions = review.FormatTeamDecisions(decisions)
	if err := SaveConfig(env.Workspace, saved); err != nil {
		return false, err
	}
	if env.Output == OutputJSON {
		// One document: a plan would write a second one after it.
		return false, writeJSON(env.Stdout, map[string]any{"plan_version": v.Version, "team_decisions": saved.TeamDecisions, "decisions": len(decisions)})
	}
	lines := []string{fmt.Sprintf("Saved the choices for the %s of plan v%d in %s: %s.",
		count(len(subjects), "PagerDuty team"), v.Version, displayPath(env.Workspace.ConfigPath()), teamTally(subjects, decisions))}
	for _, target := range sortedKeys(clashes) {
		lines = append(lines, fmt.Sprintf("Not saved: Atlassian team %s was chosen for PagerDuty teams %s, and an Atlassian team takes the place of one. Choose again for these teams.",
			review.Quote(target), strings.Join(clashes[target], ", ")))
	}
	if overridden {
		// A plan made now would follow the flag, not what was just saved.
		lines = append(lines, "The --team-decisions flag or "+envPrefix+"_TEAM_DECISIONS is set and wins over the saved choices. Leave it out when you plan.",
			fmt.Sprintf("Run '%s' to build a plan that follows them.", env.command("plan")))
	} else {
		lines = append(lines, "Building a plan that follows them.", "")
		env.Config.TeamDecisions = saved.TeamDecisions
	}
	if _, err := fmt.Fprintln(env.Stdout, env.wrapped(strings.Join(lines, "\n"))); err != nil {
		return false, err
	}
	if overridden {
		// Only here: where a plan follows, the menu shows its result, or
		// the error that kept it from being built.
		env.summarize([]string{fmt.Sprintf("Saved the team choices of plan v%d", v.Version), "Choose Plan to build a plan that follows them"})
	}
	return !overridden, nil
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// teamTally counts the saved decisions by what they do.
func teamTally(subjects []review.TeamSubject, decisions []review.TeamDecision) string {
	link, create, skip := 0, 0, 0
	for _, d := range decisions {
		switch d.Choice {
		case review.TeamCreate:
			create++
		case review.TeamSkip:
			skip++
		default:
			link++
		}
	}
	return fmt.Sprintf("%d linked to an existing team, %d created beside a team of the same name, %d left out, %d as the plan proposes",
		link, create, skip, len(subjects)-len(decisions))
}

// teamChoice is the screen's decision for s as a team choice. A deferred
// team that the plan would create or keep linked by itself is left out: on
// the screen, defer leaves a team unresolved, and a team the operator did
// not accept must not be written anyway.
func teamChoice(s review.TeamSubject, c tui.ReviewChoice) string {
	switch c.Decision {
	case tui.Accept:
		return c.Account
	case tui.Skip:
		return review.TeamSkip
	}
	if s.Proposed == string(review.Create) || s.Proposed == string(review.Map) {
		return review.TeamSkip
	}
	return ""
}

// teamRows are the teams as the review screen shows them, in the plan's
// order. Every text shown is made fit for a terminal first, because the
// names are PagerDuty's and the organization's, not ours. An Atlassian team
// is known to the screen by its ID, which is what a choice gives back: two
// teams can have one name.
func teamRows(subjects []review.TeamSubject) []tui.ReviewUser {
	shown := func(name, missing string) string {
		if name = messages.OneLine(name); name == "" {
			return missing
		}
		return name
	}
	rows := make([]tui.ReviewUser, len(subjects))
	for i, s := range subjects {
		u := tui.ReviewUser{
			Email:       shown(s.Name, "(name not kept)"),
			Source:      fmt.Sprintf("PagerDuty team %s, %s", messages.OneLine(s.ID), count(s.Members, "member")),
			Proposed:    messages.OneLine(s.Proposed),
			Reason:      messages.Clean(s.Reason),
			NeedsReview: s.Proposed == string(review.Manual),
		}
		switch s.Proposed {
		case string(review.Create):
			// Unnamed: the proposal says create already.
			u.Acceptable, u.AccountID = true, review.TeamCreate
		case string(review.Map):
			u.Acceptable, u.AccountID, u.Account = true, s.Linked, shown(s.LinkedName, messages.OneLine(s.Linked))
		}
		if s.NameTaken {
			// Only here: where the name is free, accepting the proposal is
			// the create, and a second way to say so would be one too many.
			u.Candidates = append(u.Candidates, tui.ReviewCandidate{
				ID: review.TeamCreate, Account: newTeam,
				Facts: "Create a second team with this name, invite-only. Two teams will look the same until you rename one.",
			})
		}
		for _, o := range s.Options {
			facts := []string{"Operations off"}
			if o.Operations {
				facts[0] = "Operations already on: its setup and team admins stay as they are"
			}
			if o.Membership != "" {
				facts = append([]string{o.Membership}, facts...)
			}
			if o.SameName {
				facts = append([]string{"same name"}, facts...)
			}
			u.Candidates = append(u.Candidates, tui.ReviewCandidate{
				ID: o.ID, Account: shown(o.Name, "(name not kept)"),
				Facts:   messages.Clean(strings.Join(facts, "; ") + ". ID " + o.ID),
				Problem: messages.Clean(o.Problem),
			})
		}
		// An earlier choice that can no longer be made, such as a team
		// archived since, is not shown as made: the team needs a new one.
		switch {
		case s.Choice == "":
		case s.CheckTeamChoice(s.Choice) != nil:
			u.NeedsReview = true
		case s.Choice == review.TeamSkip:
			u.Saved = tui.ReviewChoice{Decision: tui.Skip}
		default:
			u.Saved = tui.ReviewChoice{Decision: tui.Accept, Account: s.Choice}
		}
		rows[i] = u
	}
	return rows
}
