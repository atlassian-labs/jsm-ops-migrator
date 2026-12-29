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
	// warning, and a reason saved here writes it anew. missing says the
	// file was not there, which apply stops at too, and restored that the
	// review wrote it anew without a reason to save.
	refused           string
	missing, restored bool
	// summary is what the command that opened the review has for the menu
	// already, as plan has its counts. What was saved here comes after it.
	// A command that has one ends as it would without the review: a save
	// that failed there is said, and is not that command's error.
	summary []string
	// form is what the form for a new plan started from: what this run
	// would plan with, from config.yaml, the environment and the flags.
	form tui.PlanOptions
	// choices are the operator's choices about services that a plan made
	// from the form is given, which the form has no field for: the ones
	// the plan on screen recorded, with a flag of this run before them.
	// They are nil for a version that recorded none, and the new plan then
	// takes them as any plan does.
	choices *engine.ServiceChoices
	// built says the steps of a migration were built with the settings of
	// this run, so every choice among them is one the services step can
	// read.
	built bool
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
// saved from the screen. A save that failed is the command's error where
// the review is all the command is for and the operator just left: what
// was decided is not what the workspace holds. Where the operator left for
// apply or a new plan, or the command is plan itself, it is said, and what
// was asked for goes on.
func (s *reviewSession) open(ctx context.Context) error {
	env, v := s.env, s.v
	r, err := s.review(ctx)
	if err != nil {
		return err
	}
	out, err := env.ReviewPlan(ctx, r)
	if err != nil {
		return err
	}
	saved := slices.Clone(s.summary)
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
	if s.restored {
		line := fmt.Sprintf("Wrote the acceptance file of plan v%d anew", v.Version)
		if _, err := fmt.Fprintln(env.Stdout, env.wrapped(fmt.Sprintf("%s: %s.", line, displayPath(s.acceptancePath())))); err != nil {
			return err
		}
		saved = append(saved, line)
	}
	if failed := s.failure(); failed != nil {
		if s.summary == nil && out.Next == "" {
			return failed
		}
		// A save that recorded the decisions and did not finish says so
		// itself: they are saved, and its error is what is left to do.
		line := strings.Join(errorLines(failed), ". ")
		if !errors.As(failed, new(tui.Recorded)) {
			line = "Not saved in the review: " + line
		}
		if _, err := fmt.Fprintln(env.Stderr, env.marked(tui.Caution, tui.MarkCaution, line)); err != nil {
			return err
		}
		saved = append(saved, line)
	}
	switch {
	case len(saved) > 0:
		// Only now: a summary is what the menu shows in place of an error.
		env.summarize(saved)
	case s.onUsers && out.Next == "":
		env.summarize([]string{"Left the review without saving"})
		if _, err := fmt.Fprintln(env.Stdout, "Left the review without saving: the decisions are as they were."); err != nil {
			return err
		}
	default:
		env.summarize([]string{fmt.Sprintf("Reviewed %s", planName(v))})
	}
	// Apply by itself takes the plan shown last. Where that is another
	// one, as after plan --contacts, and the operator just left, the plan
	// that was read here has to be named: the hint after the command would
	// speak of the other. Saving the user mappings makes this plan the one
	// shown last.
	if shown, err := s.e.Latest(ctx); out.Next == "" && err == nil && shown != nil && shown.Version != v.Version && r.ReadOnly == "" && !r.Preview {
		_, err := fmt.Fprintln(env.Stdout, env.wrapped(fmt.Sprintf("Apply by itself takes %s, which was shown last. To apply %s, run '%s'.",
			planName(shown), planName(v), env.command(fmt.Sprintf("apply --version %d", v.Version)))))
		return err
	}
	// What the operator asked for on the way out runs once this command
	// has ended and given the workspace back. Apply is told the version
	// that was reviewed: it may not be the one apply would take by itself,
	// as after a contact plan. It asks its own question before the first
	// call, and a new plan ends in its own review.
	switch out.Next {
	case tui.NextApply:
		env.runNext("apply", fmt.Sprintf("--version=%d", v.Version))
	case tui.NextPlan:
		return s.planAgain(ctx, out.Plan)
	}
	return nil
}

// stakeholderIDs are IDs separated by commas as the form gives them back,
// so a list that was not touched there reads the same afterwards.
func stakeholderIDs(list string) string {
	var ids []string
	for _, id := range strings.Split(messages.OneLine(list), ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return strings.Join(ids, ",")
}

// planOptions are what the form for a new plan starts from, and what the
// operator should know about them that the form cannot change. They are
// what the plan on screen was made with, as its version records it: a new
// plan asked for from here repeats that plan, whatever the workspace is set
// to now and whichever flags the plan was given. Only a flag of this run
// comes before the record. A version made before plans recorded it has no
// such record: the form then starts from the settings of this run, and
// says so.
//
// The choices about services are repeated by the same rule, and kept in the
// session: the form has no field for them, and the plan made from it is
// given them all the same. A version that recorded its settings without
// them, as a contact plan does and a build from before they were recorded
// did, leaves them to the new plan. What the form says of them goes by
// what config.yaml holds by now, so a file that cannot be read is an
// error: a form without that note would pass for the form of a workspace
// that sets nothing else.
func (s *reviewSession) planOptions() (tui.PlanOptions, string, error) {
	var notes []string
	var o tui.PlanOptions
	s.choices = nil
	if made := s.v.MadeWith; made != nil {
		if c := s.scheduleChoices(); c != nil {
			switch c.Mode {
			case "stage":
				notes = append(notes, "The repeated plan will stage eligible schedules disabled on apply.")
			case "verify":
				notes = append(notes, "The repeated plan will verify staged schedule timelines on apply.")
			case "activate":
				notes = append(notes, "The repeated plan will enable eligible staged schedules after verifying their live timelines on apply.")
			}
		}
		o = tui.PlanOptions{Provisioning: made.UserProvisioning, Stakeholders: stakeholderIDs(made.IncludeStakeholders), Only: made.Only, Kind: made.Kind}
		// A flag of this run is what the operator says now, for this run:
		// the form starts from it, and the plan made from the form runs
		// with it. The environment and config.yaml say nothing of the plan
		// on screen.
		if s.env.flagged["user_provisioning"] {
			o.Provisioning = s.env.Config.UserProvisioning
		}
		if s.env.flagged["include_stakeholders"] {
			o.Stakeholders = stakeholderIDs(s.env.Config.IncludeStakeholders)
		}
		if made.Services != nil {
			workspace, err := workspaceChoices(s.env.Workspace)
			if err != nil {
				return o, "", err
			}
			var elsewhere []string
			s.choices, elsewhere = repeatedChoices(*made.Services, serviceChoices(s.env.Config), workspace, s.env.flagged)
			if len(elsewhere) > 0 {
				verb, values := "is", "another value"
				if len(elsewhere) > 1 {
					verb, values = "are", "other values"
				}
				notes = append(notes, fmt.Sprintf("%s %s set in config.yaml or the environment to %s than %s was made with: "+
					"the plan made here repeats what %s was made with, and '%s' uses what is set there.",
					joinWords(elsewhere), verb, values, planName(s.v), planName(s.v), s.env.command("plan")))
			}
		}
	} else {
		o = tui.PlanOptions{Provisioning: s.env.Config.UserProvisioning, Stakeholders: stakeholderIDs(s.env.Config.IncludeStakeholders)}
		note := fmt.Sprintf("%s did not record what it was made with, so the form starts from this workspace's settings as they are now: "+
			"check them before you plan.", capitalize(planName(s.v)))
		if s.v.ContactPlan {
			// One of three commands made it: plan --contacts, or one of
			// the two that plan the notification rules. The plan does not
			// say which, so the form starts on none of them: planning the
			// contacts by itself would put another plan in this one's
			// place.
			o.Kind, o.Repeat = tui.KindUnknown, tui.KindUnknown
			note += " What to plan is yours to choose: it did not record that either."
		}
		notes = append(notes, note)
	}
	// A plan of the notification rules is asked for with plan's own flags.
	// The form repeats one, and nothing else makes one from here.
	if o.Kind == tui.KindRules || o.Kind == tui.KindActivateRules {
		o.Repeat = o.Kind
	}
	var set []string
	for _, key := range []string{"user_provisioning", "include_stakeholders"} {
		if name := envPrefix + "_" + strings.ToUpper(key); os.Getenv(name) != "" {
			set = append(set, name)
		}
	}
	if len(set) > 0 {
		verb := "is"
		if len(set) > 1 {
			verb = "are"
		}
		notes = append(notes, fmt.Sprintf("%s %s set in the environment, which wins over config.yaml: the plan made here uses what the form says, "+
			"and commands typed later use the environment.", joinWords(set), verb))
	}
	return o, strings.Join(notes, "\n"), nil
}

// unreadChoices are the keys of the choices the form names without their
// entries: the ones a flag of this run sets, where the steps of a migration
// cannot be built with the settings of this run. The services step refuses
// an entry it cannot read, among them a name that looks like it holds a
// phone number or a credential, and its error does not repeat what it
// refused. The form must not either. Such a flag still comes before the
// record: the plan made from the form stops at it and says why, as a plan
// that is typed with it does. A recorded choice needs no check: the plan
// that recorded it built its steps with it.
func (s *reviewSession) unreadChoices(ctx context.Context) map[string]bool {
	if s.choices == nil {
		return nil
	}
	flagged := map[string]bool{}
	for _, c := range choiceSettings(s.choices) {
		if s.env.flagged[c.key] {
			flagged[c.key] = true
		}
	}
	if len(flagged) == 0 || s.settingsRead(ctx) {
		return nil
	}
	return flagged
}

// settingsRead reports whether the steps of a migration can be built with
// the settings of this run. A review of a plan that nothing can be decided
// for has not built them, so they are built here, for this answer alone.
// Without the credentials they cannot be built, and the settings then
// count as not read: nothing has checked them.
func (s *reviewSession) settingsRead(ctx context.Context) bool {
	if s.built {
		return true
	}
	if s.redactor() == nil {
		return false
	}
	_, err := s.env.stepsFor(ctx, s.creds.set, s.st, PlanFlags{})
	return err == nil
}

// accountRoles is the account roles policy a new plan made from here runs
// with. The form has no field for it, so it is the one the plan on screen
// was made with, unless a flag of this run says otherwise.
func (s *reviewSession) accountRoles() string {
	if made := s.v.MadeWith; made != nil && !s.env.flagged["account_roles"] {
		return made.AccountRoles
	}
	return s.env.Config.AccountRoles
}

// A migration plan that recorded no schedule mode was made when schedules
// were only reviewed unless asked for. Its repeat must write no more than
// it did, so it is given that mode and not the default of today. A contact
// plan has no schedules step and leaves the mode to the new plan.
func (s *reviewSession) scheduleChoices() *engine.ScheduleChoices {
	made := s.v.MadeWith
	if made != nil && made.Schedules == nil && made.Kind != "" {
		return nil
	}
	c := engine.ScheduleChoices{Mode: "review"}
	if made != nil && made.Schedules != nil {
		c = *made.Schedules
	}
	if s.env.flagged["schedules"] {
		c.Mode = s.env.Config.Schedules
	}
	if s.env.flagged["widen_schedule_windows"] {
		c.Widen = s.env.Config.WidenScheduleWindows
	}
	if s.env.flagged["schedule_owners"] {
		c.Owners = s.env.Config.ScheduleOwners
	}
	return &c
}

func (s *reviewSession) escalationChoices() *engine.EscalationChoices {
	if s.v.MadeWith == nil || s.v.MadeWith.Escalations == nil {
		return nil
	}
	c := *s.v.MadeWith.Escalations
	if s.env.flagged["escalation_owner_team"] {
		c.OwnerTeam = s.env.Config.EscalationOwnerTeam
	}
	return &c
}

// planAgain has plan run once the review has ended, with the settings the
// operator chose. Who grants access and the stakeholders are settings of
// the workspace: apply needs the same policy as the plan it runs, so one
// the operator changed in the form is saved in config.yaml, as the answer
// to the JSM plan is. One that was left as it was is not: it can be this
// run's flag or the environment's, which config.yaml never takes over. The
// plan is given both as flags either way, which win over an environment
// that says otherwise. So are the choices about services the plan on
// screen recorded, the empty ones too: an empty flag is what keeps a
// choice the workspace sets by now out of a plan that repeats one made
// without it. None of them is saved: the form does not change them.
// Nothing is saved for a plan that cannot be made: a run that is
// unfinished comes first, and resume goes by the settings its plan was
// made with.
func (s *reviewSession) planAgain(ctx context.Context, o tui.PlanOptions) error {
	env := s.env
	switch o.Provisioning {
	case "", "non-scim", "scim":
	default:
		return fmt.Errorf("user-provisioning must be non-scim or scim, not %s", review.Quote(o.Provisioning))
	}
	if !slices.Contains(onlyValues, o.Only) {
		return fmt.Errorf("plan reads pagerduty, jsm or both, not %s", review.Quote(o.Only))
	}
	args := []string{"plan", "--user-provisioning=" + o.Provisioning, "--include-stakeholders=" + o.Stakeholders, "--account-roles=" + s.accountRoles()}
	if s.choices != nil {
		args = append(args, choiceFlags(s.choices)...)
	}
	if c := s.scheduleChoices(); c != nil {
		args = append(args, "--schedules="+c.Mode, "--schedule-owners="+c.Owners, "--widen-schedule-windows="+c.Widen)
	}
	if o.Enable != "" && o.Kind != "" {
		// Here and not left to plan, which refuses it too: by then the
		// form's other settings are saved for a plan that is never made.
		return fmt.Errorf("schedules are enabled in a plan of the migration, not in a %s plan", review.Quote(o.Kind))
	}
	if o.Enable != "" {
		// Only what the form offered: the operator decided by what the
		// plan on screen says of each of these schedules.
		offered := s.scheduleEnables()
		for _, id := range strings.Split(o.Enable, ",") {
			if !slices.ContainsFunc(offered, func(e tui.ScheduleEnable) bool { return e.ID == id }) {
				return fmt.Errorf("%s offers no staged schedule %s to enable", planName(s.v), review.Quote(id))
			}
		}
		// Left out when nothing is chosen. The flag is plan's own, so the
		// one given to the command that opened this review is not carried
		// here, and a repeated activate plan refuses even an empty list.
		args = append(args, "--activate-schedules="+o.Enable)
	}
	if c := s.escalationChoices(); c != nil {
		args = append(args, "--escalation-owner-team="+c.OwnerTeam)
	}
	if o.Only != "" {
		args = append(args, "--only="+o.Only)
	}
	switch o.Kind {
	case "":
	case tui.KindContacts:
		args = append(args, "--contacts")
	case tui.KindRules, tui.KindActivateRules:
		// Only as the plan on screen was made, or may have been: the form
		// starts no plan of the notification rules from another kind of
		// plan.
		if o.Kind != s.form.Repeat && s.form.Repeat != tui.KindUnknown {
			return fmt.Errorf("a plan of the notification rules is asked for with '%s'", env.command("plan --"+o.Kind))
		}
		args = append(args, "--"+o.Kind)
	case tui.KindUnknown:
		return errors.New("choose what to plan: the plan on screen did not record which kind of plan it is")
	default:
		return fmt.Errorf("plan makes no %s plan", review.Quote(o.Kind))
	}
	if r, err := s.e.Unfinished(ctx); err != nil {
		return err
	} else if r != nil {
		return s.e.UnfinishedError(r)
	}
	saved, err := LoadConfigFile(env.Workspace)
	if err != nil {
		return err
	}
	before := saved
	if o.Provisioning != s.form.Provisioning {
		saved.UserProvisioning = o.Provisioning
	}
	if o.Stakeholders != s.form.Stakeholders {
		saved.IncludeStakeholders = o.Stakeholders
	}
	if saved != before {
		if err := SaveConfig(env.Workspace, saved); err != nil {
			return err
		}
	}
	env.runNext(args...)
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
// it gives the plan's warnings, by their ID, why apply would refuse it
// whatever reasons it is completed with, where it would, and whether it is
// missing. A reason is cleaned as one typed on the screen is, of this
// workspace's credentials too: the file is typed into by hand, and what it
// holds is shown here and written back by the next save. A file apply
// would refuse accepts no warning, as one that is not there holds no
// reason.
func (s *reviewSession) fileReasons() (reasons map[string]string, refused string, missing bool) {
	reasons = map[string]string{}
	data, err := os.ReadFile(s.acceptancePath())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return reasons, "", true
	case err != nil:
		return reasons, "the acceptance file cannot be read: " + messages.Clean(err.Error()), false
	}
	a, err := review.ParseAcceptance(data)
	if err != nil {
		return reasons, messages.Clean(err.Error()), false
	}
	held, err := a.Reasons(s.v.Plan, s.v.Hash)
	if err != nil {
		return reasons, messages.Clean(err.Error()), false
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
	return reasons, "", false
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
	reasons, refused, _ := s.fileReasons()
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
	s.reasons, s.refused, s.missing, s.accepted[id] = reasons, "", false, true
	return nil
}

// restore writes the plan's acceptance file anew where apply would stop at
// the one there, or at its absence, before it asks anything: with every
// warning of the plan, and no reason, as the file held none that counts.
// Apply needs the file for a plan without a warning too, and a new plan
// would be a new version, with decisions of its own to make. It returns
// the reasons the file holds then, as accept does.
func (s *reviewSession) restore(ctx context.Context) (map[string]string, error) {
	err := s.writeAnew(ctx)
	if s.notAccepted = err; err != nil {
		return nil, err
	}
	return s.shown(), nil
}

func (s *reviewSession) writeAnew(ctx context.Context) error {
	reasons, refused, missing := s.fileReasons()
	if refused == "" && !missing {
		// Someone mended it since the review read it: it stays as it is.
		s.reasons, s.refused, s.missing = reasons, "", false
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.env.Workspace.WriteArtifact(filepath.Join(s.v.Dir, review.AcceptanceTemplateFile), review.AcceptanceFile(s.v.Plan, s.v.Hash, reasons)); err != nil {
		return fmt.Errorf("writing %s: %w", displayPath(s.acceptancePath()), err)
	}
	s.reasons, s.refused, s.missing, s.restored = reasons, "", false, true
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
	if r.Options, r.OptionsNote, err = s.planOptions(); err != nil {
		return tui.PlanReview{}, err
	}
	s.form, r.ServiceChoices = r.Options, shownChoices(s.choices, s.unreadChoices(ctx))
	r.Enables = s.scheduleEnables()
	// Plan refuses while a run is unfinished, so no new plan is offered
	// then: the form would save its settings for a plan that is not made.
	if unfinished, err := s.e.Unfinished(ctx); err != nil {
		return tui.PlanReview{}, err
	} else if unfinished != nil {
		r.NoPlan = startUpper(credentials.RedactText(s.e.UnfinishedError(unfinished).Error())) + "."
	}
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
	s.reasons, s.refused, s.missing = s.fileReasons()
	switch {
	case s.refused != "":
		r.Refused = "As it is, " + s.refused + "."
	case s.missing && decides:
		// Apply stops at a file that is not there, for a plan without a
		// warning too. A plan nothing is decided for needs none.
		r.Refused, r.Missing = "As it is, the acceptance file is missing.", true
	}
	if r.Refused != "" && r.Accept != nil {
		r.Refused += " A reason saved here writes the file anew."
	}
	if r.Refused != "" && decides {
		r.Restore = s.restore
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
	s.built = !s.v.ContactPlan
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
		for _, line := range it.Details {
			item.SummaryDetails = append(item.SummaryDetails, messages.Clean(line))
		}
		switch {
		case it.JSM == nil:
		case it.Action == review.Map:
			say("Links to JSM %s", messages.OneLine(it.JSM.String()))
		case it.Action == review.Delete:
			say("Removes JSM %s", messages.OneLine(it.JSM.String()))
		default:
			say("Changes JSM %s", messages.OneLine(it.JSM.String()))
		}
		if len(it.Payload) > 0 {
			switch {
			case it.Action == review.Delete:
				say("Deletes by ID after checking the original configuration and remaining references.")
			case it.Action == review.Update && it.JSM != nil && it.JSM.Type == "routing_rule":
				say("Updates only the notification target of the existing default rule.")
			case it.Action == review.Update && it.JSM != nil && it.JSM.Type == "notification_rule":
				// Even older plans store the proposal name. Apply reads the current
				// JSM name after checking the reviewed rule's fingerprint.
				say("Sends: the current JSM rule name with the reviewed update.")
			case it.PagerDuty != nil && it.PagerDuty.Type == "notification_rule":
				say("Stored rule plan: %s", messages.OneLine(string(it.Payload)))
			default:
				say("Sends: %s", messages.OneLine(string(it.Payload)))
			}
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
		for _, line := range it.Details {
			details = append(details, messages.Clean(line))
		}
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
