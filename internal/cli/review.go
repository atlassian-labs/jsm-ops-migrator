package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
// and apply, every item in the order apply takes them, every message and
// what changed since the version before. It shows what plan.md and the
// other review files hold, so the operator does not have to open them. The
// user mappings of the plan apply would run next are decided and saved
// there too, as plan review-mappings saves them. Opening the review
// changes nothing: not what the workspace holds, and not the schema it
// holds it in.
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
	return (&reviewSession{env: env, st: st, e: e, v: v}).open(ctx)
}

// reviewSession is one plan version open in the review, with what saving
// from the screen needs and what was saved.
type reviewSession struct {
	env *Env
	st  *store.Store
	e   *engine.Engine
	v   *engine.PlanVersion
	// onUsers opens the review on the user mappings: the operator asked
	// for them alone.
	onUsers bool
	// creds are this workspace's credentials, once they were read: the
	// steps are built with them, who approves is checked with them, and a
	// reason is cleaned of them. unreadable says they could not be read.
	creds            resolved
	read, unreadable bool
	// ids are the PagerDuty IDs of the review's users, in its order.
	ids []string
	// receipt is the last approval saved from the screen.
	receipt *engine.MappingApproval
	// notSaved is why the last save of the user mappings recorded nothing,
	// and notAccepted why the last reason was not saved. A save of the same
	// kind that worked clears each: one that worked never makes up for one
	// of the other kind that did not.
	notSaved, notAccepted error
	// reasons are the reasons the plan's warnings are accepted with, by
	// their ID, as the plan's acceptance file held them when the review
	// last read it, and accepted the warnings that got theirs on the
	// screen.
	reasons  map[string]string
	accepted map[string]bool
	// refused is why apply would refuse that file as the review last read
	// it, whatever reasons it is completed with. Such a file accepts no
	// warning, and a reason saved here writes it anew.
	refused string
}

// failure is why a save from the screen did not record what the operator
// decided, or nil. A save the operator called off with Ctrl+C did not
// fail: it was left. One that had recorded the decisions by then is said
// all the same: apply goes by them.
func (s *reviewSession) failure() error {
	for _, err := range []error{s.notSaved, s.notAccepted} {
		if err != nil && (errors.As(err, new(tui.Recorded)) || !errors.Is(err, context.Canceled)) {
			return err
		}
	}
	return nil
}

// open shows the plan until the operator leaves, and then says what was
// saved from the screen. A save that failed is the command's error: what
// the operator decided is not what the workspace holds.
func (s *reviewSession) open(ctx context.Context) error {
	env, v := s.env, s.v
	r, err := s.review(ctx)
	if err != nil {
		return err
	}
	if err := env.ReviewPlan(ctx, r); err != nil {
		return err
	}
	var saved []string
	if s.receipt != nil {
		if err := writeReceipt(env, v, s.receipt); err != nil {
			return err
		}
		saved = append(saved, fmt.Sprintf("Recorded %d mapping decisions for plan v%d", len(s.receipt.Decisions), v.Version))
	}
	if n := len(s.accepted); n > 0 {
		line := fmt.Sprintf("Accepted %s of plan v%d", messages.Quantity(n, messages.Warning), v.Version)
		if _, err := fmt.Fprintln(env.Stdout, env.wrapped(fmt.Sprintf("%s: apply reads the reasons from %s.", line, displayPath(s.acceptancePath())))); err != nil {
			return err
		}
		saved = append(saved, line)
	}
	if failed := s.failure(); failed != nil {
		return failed
	}
	switch {
	case len(saved) > 0:
		// Only now: a summary is what the menu shows in place of an error.
		env.summarize(saved)
	case s.onUsers:
		env.summarize([]string{"Left the review without saving"})
		_, err := fmt.Fprintln(env.Stdout, "Left the review without saving: the decisions are as they were.")
		return err
	default:
		env.summarize([]string{fmt.Sprintf("Reviewed %s", planName(v))})
	}
	// Apply by itself takes the plan shown last. Where that is another
	// one, as after plan --contacts, the plan that was read here has to be
	// named, and the hint after the command would speak of the other.
	// Saving the user mappings makes this plan the one shown last.
	if shown, err := s.e.Latest(ctx); err == nil && shown != nil && shown.Version != v.Version && r.ReadOnly == "" && !r.Preview {
		_, err := fmt.Fprintln(env.Stdout, env.wrapped(fmt.Sprintf("Apply by itself takes %s, which was shown last. To apply %s, run '%s'.",
			planName(shown), planName(v), r.Apply)))
		return err
	}
	return nil
}

// saveUsers records the decisions made on the screen, as approved by the
// account the credentials are of. Who approves is checked here, when
// something is saved, so anyone can read a plan: only an active
// organization admin decides.
func (s *reviewSession) saveUsers(ctx context.Context, choices []tui.ReviewChoice) (string, error) {
	receipt, err := s.record(ctx, choices)
	if s.notSaved = err; err != nil {
		if errors.As(err, new(tui.Recorded)) {
			// The receipt of an earlier save is not of what is recorded now.
			s.receipt = nil
		}
		return "", err
	}
	s.receipt = receipt
	return fmt.Sprintf("Recorded %d mapping decisions for plan v%d, approved by %s.", len(receipt.Decisions), s.v.Version, review.Quote(receipt.ApprovedBy)), nil
}

// acceptancePath is the plan's acceptance file, which apply reads by
// default.
func (s *reviewSession) acceptancePath() string {
	return filepath.Join(s.env.Workspace.ArtifactsDir(), s.v.Dir, review.AcceptanceTemplateFile)
}

// hiddenReason stands for a reason the acceptance file gives where it
// cannot be cleaned of this workspace's credentials, which could not be
// read: the warning shows as accepted, and what the file says is not shown.
const hiddenReason = "(given in the plan's acceptance file, and not shown here: this workspace's credentials could not be read to clean it of them)"

// redactor cleans a text of this workspace's credentials, or is nil where
// they cannot be read. A plan something is decided for has them read
// already: its steps are built with them.
func (s *reviewSession) redactor() *credentials.Redactor {
	if !s.read && !s.unreadable {
		creds, err := s.env.credentials(s.st)
		if s.unreadable = err != nil; !s.unreadable {
			s.creds, s.read = creds, true
		}
	}
	if !s.read {
		return nil
	}
	return s.creds.set.Redactor()
}

// fileReasons reads what the plan's acceptance file holds now: the reasons
// it gives the plan's warnings, by their ID, and why apply would refuse it
// whatever reasons it is completed with, where it would. A reason is
// cleaned as one typed on the screen is, of this workspace's credentials
// too: the file is typed into by hand, and what it holds is shown here and
// written back by the next save. A file apply would refuse accepts no
// warning, as one that is not there holds no reason.
func (s *reviewSession) fileReasons() (map[string]string, string) {
	reasons := map[string]string{}
	data, err := os.ReadFile(s.acceptancePath())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return reasons, ""
	case err != nil:
		return reasons, "the acceptance file cannot be read: " + messages.Clean(err.Error())
	}
	a, err := review.ParseAcceptance(data)
	if err != nil {
		return reasons, messages.Clean(err.Error())
	}
	held, err := a.Reasons(s.v.Plan, s.v.Hash)
	if err != nil {
		return reasons, messages.Clean(err.Error())
	}
	for id, reason := range held {
		clean := hiddenReason
		if r := s.redactor(); r != nil {
			clean = messages.CleanWith(r, reason)
		}
		// What is left of it may be no reason, as for apply.
		if review.IsReason(clean) {
			reasons[id] = clean
		}
	}
	return reasons, ""
}

// shown are the reasons as the screen takes them: by the ID of a message
// as the screen has it.
func (s *reviewSession) shown() map[string]string {
	shown := make(map[string]string, len(s.reasons))
	for id, reason := range s.reasons {
		shown[messages.OneLine(id)] = messages.Clean(reason)
	}
	return shown
}

// accept saves the reason a warning is accepted with in the plan's
// acceptance file, beside the reasons it holds, so apply finds it there and
// does not ask. It returns the reasons the file holds from then on. The
// reason is cleaned first, of the credentials of this workspace too: the
// file is read by whoever reviews the plan.
func (s *reviewSession) accept(ctx context.Context, id, reason string) (map[string]string, error) {
	err := s.saveReason(ctx, id, reason)
	if s.notAccepted = err; err != nil {
		return nil, err
	}
	return s.shown(), nil
}

func (s *reviewSession) saveReason(ctx context.Context, id, reason string) error {
	if !slices.ContainsFunc(s.v.Plan.Messages, func(m messages.Message) bool { return m.Class == messages.Warning && m.ID() == id }) {
		return fmt.Errorf("plan v%d raises no warning %s", s.v.Version, review.Quote(id))
	}
	redactor := s.redactor()
	if redactor == nil {
		return errors.New("this workspace's credentials could not be read to clean the reason of them")
	}
	reason = messages.CleanWith(redactor, reason)
	if !review.IsReason(reason) {
		return errors.New("that is no reason: give one that says why the warning is acceptable")
	}
	// The file is read again: it is the operator's to type into, while
	// the review is open too, and what it holds beside this reason stays.
	reasons, refused := s.fileReasons()
	if refused != "" && s.refused == "" {
		// The review read a file apply takes, and has said nothing else of
		// it: writing it anew would drop what was typed into it since.
		return fmt.Errorf("%s changed since the review read it, and %s. Fix the file or remove it, then accept the warning again",
			displayPath(s.acceptancePath()), refused)
	}
	reasons[id] = reason
	// Ctrl+C calls a save off, and one that was called off writes nothing.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.env.Workspace.WriteArtifact(filepath.Join(s.v.Dir, review.AcceptanceTemplateFile), review.AcceptanceFile(s.v.Plan, s.v.Hash, reasons)); err != nil {
		return fmt.Errorf("saving the reason in %s: %w", displayPath(s.acceptancePath()), err)
	}
	s.reasons, s.refused, s.accepted[id] = reasons, "", true
	return nil
}

func (s *reviewSession) record(ctx context.Context, choices []tui.ReviewChoice) (*engine.MappingApproval, error) {
	if len(choices) != len(s.ids) {
		return nil, fmt.Errorf("the review returned %d decisions for %d users", len(choices), len(s.ids))
	}
	decisions := make([]review.MappingDecision, len(choices))
	for i, c := range choices {
		decisions[i] = review.MappingDecision{PagerDutyID: s.ids[i], Decision: c.Decision, AccountID: c.Account}
	}
	decisions, err := review.CheckMappingDecisions(s.v.Plan, decisions)
	if err != nil {
		return nil, messages.ValidationFailed(err)
	}
	id, err := mappingApprover(ctx, s.env, s.creds, s.e, s.v, s.env.Command)
	if err != nil {
		return nil, err
	}
	receipt, err := s.e.SaveMappingApproval(ctx, s.v, id, decisions)
	if err == nil {
		return receipt, nil
	}
	// The engine records the decisions before it writes their receipt, so
	// a save that failed may have recorded them: apply goes by them then,
	// and so does the review. What is recorded is read whatever became of
	// the save's context: Ctrl+C can be what ended it.
	now, readErr := s.e.MappingApproval(context.WithoutCancel(ctx), s.v)
	if readErr != nil || now == nil || now.ApprovedBy != id || !slices.Equal(now.Decisions, decisions) {
		return nil, err
	}
	return nil, tui.Recorded{Err: fmt.Errorf("recorded %d mapping decisions for plan v%d, and apply goes by them, but the save did not finish and "+
		"their receipt %s may be missing or out of date; save them again to write it: %w",
		len(decisions), s.v.Version, displayPath(filepath.Join(s.env.Workspace.ArtifactsDir(), now.Artifact)), err)}
}

// planName is a plan version as a sentence names it.
func planName(v *engine.PlanVersion) string {
	if v.ContactPreview {
		return fmt.Sprintf("contact preview v%d", v.Version)
	}
	return fmt.Sprintf("plan v%d", v.Version)
}

// review is the plan as the review shows it. Every text shown is made fit
// for a terminal first: the keys, the summaries and the messages hold what
// PagerDuty and the directory hold, not only what this tool wrote.
func (s *reviewSession) review(ctx context.Context) (tui.PlanReview, error) {
	env, e, v := s.env, s.e, s.v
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
	// The user mappings saved for the plan, if any: the users start from
	// them, and apply makes no call for a user they defer or skip.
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
		Changes:   reviewChanges(diff),
		OpenUsers: s.onUsers,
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
	r.ReadOnly = s.undecidable(ctx, saved)
	// Decisions are saved for the plan apply would run next, which is one
	// without a blocker: a new plan gets past a blocker, and its decisions
	// are its own.
	decides := r.ReadOnly == "" && sum.Messages.Blockers == 0
	if decides && sum.Messages.Warnings > 0 {
		r.Accept = s.accept
	}
	// The reasons are read once the credentials are, where they are needed
	// for the plan: a reason is cleaned of them before it is shown.
	s.accepted = map[string]bool{}
	if s.reasons, s.refused = s.fileReasons(); s.refused != "" {
		r.Refused = "As it is, " + s.refused + "."
		if r.Accept != nil {
			r.Refused += " A reason saved here writes the file anew."
		}
	}
	r.Messages = reviewMessages(v.Plan, diff, s.reasons)
	if !v.ContactPreview && v.Plan.HasUserMappings() {
		users, ids := reviewUsers(v.Plan, saved, env.command("plan"))
		s.ids = ids
		r.Users = &tui.Review{
			Title: fmt.Sprintf("Review user mappings: plan v%d", v.Version),
			Users: users,
			Saving: fmt.Sprintf("Saving records these decisions for plan v%d in this workspace only. It invites nobody and grants no access. "+
				"Where the plan has calls for a user you accepted, apply makes them after its own confirmation.", v.Version),
		}
		switch {
		case v.LegacyMappingExport:
			// As plan review-mappings refuses the plan. Apply runs it with
			// the user mappings an earlier version saved, where it did.
			r.UsersReadOnly = "The user mappings of this plan cannot be changed: an earlier version of jsm-ops-migrator made it. " +
				"Plan again to decide them for a new one."
		case decides:
			r.SaveUsers = s.saveUsers
		}
	}
	r.Items = reviewItems(v.Plan, diff, s.ids)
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

// undecidable says why nothing can be decided for the plan, where that is
// so: a contact preview, a version that is not the latest, one that was
// applied, one in a workspace with a run to finish first, one this build's
// steps cannot run, or one whose user mappings nothing can review. Only a
// new plan gets past any of them, and its decisions are its own. A plan
// with a blocker is none of those: its blockers are the first thing the
// review shows. Where something can be decided, the session has what
// saving it needs. saved are the user mappings saved for the plan, or nil.
func (s *reviewSession) undecidable(ctx context.Context, saved *engine.MappingApproval) string {
	said := func(err error) string { return startUpper(credentials.RedactText(err.Error())) + "." }
	if s.v.ContactPreview {
		return "This is a read-only contact preview: it proposes contacts and notification rules, and apply runs none of it."
	}
	err := s.e.CheckPlan(ctx, s.v)
	if code, _ := messages.ExitCodeOf(err); err != nil && code != messages.ExitBlocked {
		return said(err)
	}
	// Apply finds this out once it has built its steps. The formats they
	// read in tell the same before the credentials are asked for.
	if err := s.e.CheckReadFormats(ctx, s.v, s.env.readFormats...); err != nil {
		return said(err)
	}
	if unreviewable(s.v, saved) {
		return "This plan was made by an earlier version of jsm-ops-migrator, and its user mappings cannot be reviewed: " +
			"run plan again to make a new one."
	}
	creds, err := s.env.credentials(s.st)
	if s.unreadable = err != nil; s.unreadable {
		return said(err)
	}
	s.creds, s.read = creds, true
	// The steps are those of the plan's history: a contact plan is run by
	// the contact step, which the steps of the migration do not hold.
	if s.e.Steps, err = s.env.stepsFor(ctx, creds.set, s.st, PlanFlags{Contacts: s.v.ContactPlan}); err != nil {
		return said(err)
	}
	if err := s.e.CheckPlanRead(ctx, s.v); err != nil {
		return said(err)
	}
	return ""
}

// unreviewable reports whether v is a plan whose user mappings nothing can
// review: an earlier version of the tool made it, its mapping.csv has no
// place for the decisions, and none are saved. Neither the review nor a
// command decides them and apply waits for them, so only a new plan gets
// past it, as the menu and the hint after a command say.
func unreviewable(v *engine.PlanVersion, saved *engine.MappingApproval) bool {
	return v.LegacyMappingExport && saved == nil && !v.ContactPreview && v.Plan.HasUserMappings()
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
// plan.json alone holds of it, what it sends and what waits for it, with
// the messages about it, and with which of users, the PagerDuty IDs of the
// review's users in its order, it is decided with.
func reviewItems(p review.Plan, d review.Diff, users []string) []tui.PlanItem {
	// The user an item is decided with: the one it proposes a mapping for,
	// or the one whose accept its call waits for.
	user := map[string]int{}
	for i, id := range users {
		user[id] = i + 1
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
		switch {
		case it.ApprovalFor != "":
			// Apply makes the call only for a user the saved user mappings
			// accept, as the engine's approved plan has it. The screen
			// tells which from what is saved there.
			item.User, item.Waits = user[it.ApprovalFor], it.Action.Calls()
		case it.UserMapping != nil && it.PagerDuty != nil:
			item.User = user[it.PagerDuty.ID]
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
// differs from the version before, and a warning with the reason it is
// accepted with where reasons holds one for its ID.
func reviewMessages(p review.Plan, d review.Diff, reasons map[string]string) []tui.PlanMessage {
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
			Reason: messages.Clean(reasons[m.ID()]),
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
