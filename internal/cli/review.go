package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// ReviewFlags are the review command's own flags.
type ReviewFlags struct {
	// Version is the plan version to show, or 0 for the latest.
	Version int
}

// runReview shows a plan version in the terminal: what stands between it
// and apply, and every item in the order apply takes them. It shows what
// plan.md and the other review files hold, so the operator does not have
// to open them, and it changes nothing: not what the workspace holds, and
// not the schema it holds it in.
func runReview(ctx context.Context, env *Env, f ReviewFlags) error {
	if !env.Interactive || env.Output == OutputJSON {
		return fmt.Errorf("the review needs a terminal and text output; without them, read the review files under %s",
			displayPath(filepath.Join(env.Workspace.ArtifactsDir(), "plans")))
	}
	st, err := env.OpenStore(ctx, store.OpenUnchanged)
	if errors.Is(err, store.ErrSchemaOlder) {
		// An upgrade is what a command that writes does: the binary that
		// wrote the workspace last could not open it afterwards.
		return fmt.Errorf("review does not upgrade a workspace, and an earlier jsm-ops-migrator wrote this one last; "+
			"run '%s', which upgrades it and plans with this version: %w", env.command("plan"), err)
	}
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	e := env.newEngine(st)
	var v *engine.PlanVersion
	if f.Version != 0 {
		v, err = e.Version(ctx, f.Version)
	} else {
		v, err = e.Latest(ctx)
	}
	switch {
	case errors.Is(err, engine.ErrNoVersion):
		return messages.ValidationFailed(fmt.Errorf("there is no plan v%d in this workspace", f.Version))
	case err != nil:
		return err
	case v == nil:
		return fmt.Errorf("there is no plan to review yet; run '%s' first", env.command("plan"))
	}
	r, err := planReview(ctx, env, e, v)
	if err != nil {
		return err
	}
	if err := env.ReviewPlan(ctx, r); err != nil {
		return err
	}
	env.summarize([]string{fmt.Sprintf("Reviewed %s", planName(v))})
	// Apply by itself takes the plan shown last. Where that is another
	// one, as after plan --contacts, the plan that was read here has to be
	// named, and the hint after the command would speak of the other.
	if shown, err := e.Latest(ctx); err == nil && shown != nil && shown.Version != v.Version && r.ReadOnly == "" && !r.Preview {
		_, err := fmt.Fprintln(env.Stdout, env.wrapped(fmt.Sprintf("Apply by itself takes %s, which was shown last. To apply %s, run '%s'.",
			planName(shown), planName(v), r.Apply)))
		return err
	}
	return nil
}

// planName is a plan version as a sentence names it.
func planName(v *engine.PlanVersion) string {
	if v.ContactPreview {
		return fmt.Sprintf("contact preview v%d", v.Version)
	}
	return fmt.Sprintf("plan v%d", v.Version)
}

// planReview is v as the review shows it. Every text shown is made fit for
// a terminal first: the keys, the summaries and the messages hold what
// PagerDuty and the directory hold, not only what this tool wrote.
func planReview(ctx context.Context, env *Env, e *engine.Engine, v *engine.PlanVersion) (tui.PlanReview, error) {
	before, err := e.Before(ctx, v)
	if err != nil {
		return tui.PlanReview{}, err
	}
	var earlier *review.Plan
	if before != nil {
		earlier = &before.Plan
	}
	diff := review.Compare(earlier, v.Plan)
	sum := review.Summarize(v.Plan)
	// The user mappings saved for the plan, if any: apply makes no call for
	// a user they defer or skip.
	var saved *engine.MappingApproval
	if !v.ContactPreview && v.Plan.HasUserMappings() {
		if saved, err = e.MappingApproval(ctx, v); err != nil {
			return tui.PlanReview{}, err
		}
	}

	r := tui.PlanReview{
		Title:     capitalize(planName(v)),
		Made:      madeLine(v.Plan),
		Preview:   v.ContactPreview,
		Apply:     env.command(fmt.Sprintf("apply --version %d", v.Version)),
		Since:     diff.From,
		Reordered: reordered(diff),
		Items:     reviewItems(v.Plan, diff, saved),
		Messages:  reviewMessages(v.Plan, diff),
		Changes:   reviewChanges(diff),
	}
	if where := madeFor(env, v.Plan); where != "" {
		r.Title += " • " + where
	}
	if diff.From > 0 {
		r.Changed = changedWords(diff)
	}
	names := []string{"Step"}
	for _, a := range review.Actions {
		names = append(names, string(a))
	}
	r.Counts = [][]string{names}
	for _, s := range sum.Steps {
		cells := []string{messages.OneLine(s.Step)}
		for _, a := range review.Actions {
			cells = append(cells, strconv.Itoa(s.Of(a)))
		}
		r.Counts = append(r.Counts, cells)
	}
	if r.ReadOnly, err = undecidable(ctx, env, e, v, saved); err != nil {
		return tui.PlanReview{}, err
	}
	r.Mappings = mappingsLine(v, saved)
	return r, nil
}

// madeFor names the site a plan was made for, by what the plan holds of it:
// the cloudId of its JSM read. The hostname is shown only where config.yaml
// has it saved with that cloudId, as login saves the two once it has
// checked them together. The site this run is set to says nothing of the
// plan: a flag or the environment can name another, and so can a later
// login.
func madeFor(env *Env, p review.Plan) string {
	cloudID := ""
	for _, read := range p.Reads {
		if read.Side == review.JSM {
			cloudID = read.ID
		}
	}
	if cloudID == "" {
		return ""
	}
	if saved, err := LoadConfigFile(env.Workspace); err == nil && saved.CloudID == cloudID {
		if site, err := normalizeSite(saved.Site); err == nil && site != "" {
			return messages.OneLine(site)
		}
	}
	return "JSM cloudId " + messages.OneLine(cloudID)
}

// undecidable says why nothing can be decided for v, where that is so: a
// contact preview, a version that is not the latest, one that was applied,
// one in a workspace with a run to finish first, one whose read this
// build's steps cannot use, or one whose user mappings nothing can review.
// A plan with a blocker is none of those: its blockers are the first thing
// the review shows. saved are the user mappings saved for v, or nil.
func undecidable(ctx context.Context, env *Env, e *engine.Engine, v *engine.PlanVersion, saved *engine.MappingApproval) (string, error) {
	said := func(err error) string { return startUpper(credentials.RedactText(err.Error())) + "." }
	if v.ContactPreview {
		return "This is a read-only contact preview: it proposes contacts and notification rules, and apply runs none of it.", nil
	}
	err := e.CheckPlan(ctx, v)
	if code, _ := messages.ExitCodeOf(err); err != nil && code != messages.ExitBlocked {
		return said(err), nil
	}
	// Apply finds this out once it has built its steps, which takes the
	// credentials. The formats they read in tell the same without them.
	err = e.CheckReadFormats(ctx, v, env.readFormats...)
	if code, _ := messages.ExitCodeOf(err); err != nil && code != messages.ExitValidationFailed {
		return "", err
	} else if err != nil {
		return said(err), nil
	}
	if unreviewable(v, saved) {
		return "This plan was made by an earlier version of jsm-ops-migrator, and its user mappings cannot be reviewed: " +
			"run plan again to make a new one.", nil
	}
	return "", nil
}

// unreviewable reports whether v is a plan whose user mappings nothing can
// review: an earlier version of the tool made it, its mapping.csv has no
// place for the decisions, and none are saved. Both ways of reviewing them
// refuse it and apply waits for the review, so only a new plan gets past
// it, as the menu and the hint after a command say.
func unreviewable(v *engine.PlanVersion, saved *engine.MappingApproval) bool {
	return v.LegacyMappingExport && saved == nil && !v.ContactPreview && v.Plan.HasUserMappings()
}

// mappingsLine says where the review of v's user mappings stands: how many
// users still need one, what was saved, or that this plan cannot take one.
// It is nil for a plan without user mappings, a preview among them.
func mappingsLine(v *engine.PlanVersion, saved *engine.MappingApproval) *tui.Line {
	if v.ContactPreview || !v.Plan.HasUserMappings() {
		return nil
	}
	if unreviewable(v, saved) {
		// A count of the users to review would send the operator to a
		// command that refuses this plan.
		return &tui.Line{Tone: tui.Bad, Text: "User mappings: cannot be reviewed in this plan, so plan again"}
	}
	if saved == nil {
		needs := 0
		for _, it := range v.Plan.Items {
			if it.NeedsMappingReview() {
				needs++
			}
		}
		return &tui.Line{Tone: tui.Note, Text: fmt.Sprintf("User mappings: not saved yet, %d need review", needs)}
	}
	of := map[string]int{}
	for _, d := range saved.Decisions {
		of[d.Decision]++
	}
	return &tui.Line{Tone: tui.Good, Text: fmt.Sprintf("User mappings saved: %d accept, %d defer, %d skip",
		of[review.DecisionAccept], of[review.DecisionDefer], of[review.DecisionSkip])}
}

// madeLine says when p was made and which reads it was built from.
func madeLine(p review.Plan) string {
	made := p.CreatedAt.UTC()
	reads := make([]string, len(p.Reads))
	for i, r := range p.Reads {
		// A read of the day the plan was made says the time alone.
		at := r.At.UTC().Format("2 Jan 2006 15:04")
		if y, m, d := r.At.UTC().Date(); y == made.Year() && m == made.Month() && d == made.Day() {
			at = r.At.UTC().Format("15:04")
		}
		state := "complete"
		if !r.Complete {
			state = "incomplete"
		}
		reads[i] = fmt.Sprintf("the %s read of %s (%s)", r.Side.Label(), at, state)
	}
	line := "Made " + made.Format("2 Jan 2006 15:04 UTC")
	if len(reads) > 0 {
		line += " from " + joinWords(reads)
	}
	return line + "."
}

// changedWords counts what a diff holds, as diff.md does in its first
// line.
func changedWords(d review.Diff) string {
	if d.Empty() {
		return "Nothing changed."
	}
	words := fmt.Sprintf("%s added, %d removed, %d changed • %s, %d no longer raised, %d changed",
		count(len(d.Added), "item"), len(d.Removed), len(d.Changed),
		count(len(d.NewMessages), "new message"), len(d.GoneMessages), len(d.ChangedMessages))
	if d.ItemsReordered {
		words += " • the items are in another order"
	}
	if d.MessagesReordered {
		words += " • the messages are in another order"
	}
	return words
}

// reordered names what a diff found in another order: the items, the
// messages or both. It is empty where both are in the order they were in.
func reordered(d review.Diff) string {
	switch {
	case d.ItemsReordered && d.MessagesReordered:
		return "the items and the messages"
	case d.ItemsReordered:
		return "the items"
	case d.MessagesReordered:
		return "the messages"
	}
	return ""
}

// maxNamed keeps a line that names item keys readable when thousands of
// items wait for one.
const maxNamed = 5

// reviewItems are the plan's items as the review lists them, in the plan's
// order: each with how it differs from the version before, with what
// plan.json alone holds of it, what it sends and what waits for it, and
// with the messages about it. saved are the user mappings saved for the
// plan, or nil: apply makes no call for a user they defer or skip, as the
// engine's approved plan has it.
func reviewItems(p review.Plan, d review.Diff, saved *engine.MappingApproval) []tui.PlanItem {
	decided := map[string]string{}
	if saved != nil {
		for _, decision := range saved.Decisions {
			decided[decision.PagerDutyID] = decision.Decision
		}
	}
	since := map[string]string{}
	for _, it := range d.Added {
		since[it.Key] = "new"
	}
	for _, c := range d.Changed {
		since[c.After.Key] = "changed"
	}
	needed := map[string][]string{}
	for _, it := range p.Items {
		for _, dep := range it.DependsOn {
			needed[dep] = append(needed[dep], messages.OneLine(it.Key))
		}
	}
	said := map[string][]string{}
	for _, m := range messages.ByClass(p.Messages) {
		if m.Item != "" {
			said[m.Item] = append(said[m.Item], fmt.Sprintf("%s %s: %s", capitalize(m.Class.Label()), messages.OneLine(m.Code), messages.Clean(m.Text)))
		}
	}
	items := make([]tui.PlanItem, len(p.Items))
	for i, it := range p.Items {
		item := tui.PlanItem{
			Key: messages.OneLine(it.Key), Action: messages.OneLine(string(it.Action)), Summary: messages.Clean(it.Summary),
			Calls: it.Action.Calls(), Since: since[it.Key],
		}
		// all are the details with every name of a long list, which the
		// details under the list have no room for.
		var all []string
		capped := false
		say := func(format string, args ...any) {
			item.Details = append(item.Details, fmt.Sprintf(format, args...))
			all = append(all, fmt.Sprintf(format, args...))
		}
		list := func(what string, names []string) {
			item.Details = append(item.Details, what+" "+named(names))
			all = append(all, what+" "+strings.Join(names, ", "))
			capped = capped || len(names) > maxNamed
		}
		switch {
		case it.JSM == nil:
		case it.Action == review.Map:
			say("Links to JSM %s", messages.OneLine(it.JSM.String()))
		default:
			say("Changes JSM %s", messages.OneLine(it.JSM.String()))
		}
		if len(it.Payload) > 0 {
			// As plan.json holds it: apply sends what it says, so it is
			// shown as it is, on one line.
			say("Sends: %s", messages.OneLine(string(it.Payload)))
		}
		if it.ApprovalFor != "" && it.Action.Calls() {
			user := messages.OneLine(it.ApprovalFor)
			switch decision := decided[it.ApprovalFor]; decision {
			case review.DecisionDefer, review.DecisionSkip:
				item.LeftOut = decision
				say("Left out: the user mappings %s PagerDuty user %s, so apply makes no call for this item.", decision, user)
			case review.DecisionAccept:
				say("Runs: PagerDuty user %s is accepted in the user mappings.", user)
			default:
				say("Runs only once PagerDuty user %s is accepted in the user mappings.", user)
			}
		}
		if len(it.DependsOn) > 0 {
			deps := make([]string, len(it.DependsOn))
			for n, dep := range it.DependsOn {
				deps[n] = messages.OneLine(dep)
			}
			list("After", deps)
		}
		if len(needed[it.Key]) > 0 {
			list("Needed by", needed[it.Key])
		}
		item.Details = append(item.Details, said[it.Key]...)
		if capped {
			item.Full = append(all, said[it.Key]...)
		}
		items[i] = item
	}
	return items
}

// named lists up to maxNamed names, and says how many more there are.
func named(names []string) string {
	if len(names) <= maxNamed {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:maxNamed], ", "), len(names)-maxNamed)
}

// messageClasses are the classes as the review has them. A class it does
// not know needs nothing done here, as information does: plan refuses a
// message of one, so a plan that has one was made by a later build.
var messageClasses = map[messages.Class]tui.MessageClass{
	messages.Blocker:     tui.BlockerMessage,
	messages.Warning:     tui.WarningMessage,
	messages.ManualTask:  tui.ManualMessage,
	messages.Information: tui.InformationMessage,
}

// todoWords say what each class asks of the operator, in a plan apply can
// run and in a preview, which it never runs.
var todoWords = map[bool]map[messages.Class]string{
	false: {
		messages.Blocker:     "Fix this, then plan again: apply runs no plan with a blocker.",
		messages.Warning:     "Apply runs only after this warning is accepted, with a reason.",
		messages.ManualTask:  "Do this by hand.",
		messages.Information: "Nothing to do.",
	},
	true: {
		messages.Blocker:     "Resolve this, then refresh the contact preview.",
		messages.ManualTask:  "Do this by hand.",
		messages.Information: "Nothing to do.",
	},
}

// reviewMessages are the plan's messages as the review lists them, the
// most urgent first: each with what it asks of the operator and how it
// differs from the version before.
func reviewMessages(p review.Plan, d review.Diff) []tui.PlanMessage {
	since, was := map[string]string{}, map[string][]string{}
	for _, m := range d.NewMessages {
		since[m.ID()] = "new"
	}
	for _, c := range d.ChangedMessages {
		id := c.After.ID()
		since[id] = "changed"
		if c.Before.Class != c.After.Class {
			was[id] = append(was[id], fmt.Sprintf("Was %s in v%d.", c.Before.Class.Label(), d.From))
		}
		if c.Before.Text != c.After.Text {
			was[id] = append(was[id], "Was: "+messages.Clean(c.Before.Text))
		}
	}
	// Without a version before, nothing is new: everything would be.
	if d.From == 0 {
		since = map[string]string{}
	}
	out := make([]tui.PlanMessage, 0, len(p.Messages))
	for _, m := range messages.ByClass(p.Messages) {
		class, known := messageClasses[m.Class]
		if !known {
			class = tui.InformationMessage
		}
		out = append(out, tui.PlanMessage{
			Class: class, ID: messages.OneLine(m.ID()), Code: messages.OneLine(m.Code), About: messages.OneLine(m.Item),
			Text: messages.Clean(m.Text), Todo: todoWords[p.ContactPreview][m.Class], Since: since[m.ID()], Was: was[m.ID()],
		})
	}
	return out
}

// reviewChanges are what a diff holds as the review lists it, in the order
// diff.md has it: the items added, removed and changed, then the messages.
func reviewChanges(d review.Diff) []tui.PlanChange {
	var out []tui.PlanChange
	item := func(kind string, it review.Item, details []string) {
		out = append(out, tui.PlanChange{Kind: kind, What: messages.OneLine(it.Key), Is: messages.OneLine(string(it.Action)),
			Text: messages.Clean(it.Summary), Details: details})
	}
	for _, it := range d.Added {
		item("added", it, nil)
	}
	for _, it := range d.Removed {
		item("removed", it, nil)
	}
	for _, c := range d.Changed {
		item("changed", c.After, c.Differences())
	}
	message := func(kind string, m messages.Message, details []string) {
		out = append(out, tui.PlanChange{Kind: kind, What: messages.OneLine(m.ID()), Is: m.Class.Label(),
			Text: messages.Clean(m.Text), Details: details, Message: true})
	}
	for _, m := range d.NewMessages {
		message("added", m, nil)
	}
	for _, m := range d.GoneMessages {
		message("removed", m, nil)
	}
	for _, c := range d.ChangedMessages {
		var details []string
		if c.Before.Class != c.After.Class {
			details = append(details, fmt.Sprintf("Class: %s, now %s", c.Before.Class.Label(), c.After.Class.Label()))
		}
		if c.Before.Text != c.After.Text {
			details = append(details, "Was: "+messages.Clean(c.Before.Text))
		}
		message("changed", c.After, details)
	}
	return out
}
