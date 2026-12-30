package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// runPlan runs the pre-flight checks, reads each side whose checks found
// every credential, and builds a new plan version from both reads. In a
// terminal it then opens the review of that plan. A missing
// credential exits with ExitAwaitingInput after the other side has been read
// and saved, so the next plan needs only the missing side; with --only, the
// other side's latest read is used again. A plan with a blocker exits with
// ExitBlocked once its review files are written, so the operator sees every
// problem in one run.
func runPlan(ctx context.Context, env *Env, f PlanFlags) error {
	if f.ReviewDefaults && (!env.Interactive || env.Output != OutputText || f.Only != "" || f.contactDomainFlag() != "") {
		return messages.ValidationFailed(errors.New("--review-defaults requires a full migration plan in an interactive terminal with text output"))
	}
	st, err := env.OpenStore(ctx, store.OpenCreate)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	e := env.newEngine(st)
	if r, err := e.Unfinished(ctx); err != nil {
		return err
	} else if r != nil {
		return e.UnfinishedError(r)
	}
	creds, err := env.credentials(st)
	if err != nil {
		return err
	}

	checks := preflight.All
	switch f.Only {
	case "pagerduty":
		checks = preflight.PagerDutySide
	case "jsm":
		checks = preflight.JSMSide
	}
	domainFlag := f.contactDomainFlag()
	e.ContactPlan = domainFlag != ""
	if e.ContactPlan {
		checks = planChecks(checks, true)
	}
	// The stated plan decides what the contacts and the services steps
	// plan, whichever side is read. A contact plan cannot be made without
	// it. The services step can: with none stated it plans from what the
	// JSM read holds. So a stated plan is checked here too, which puts it
	// in the form the steps compare, and a missing one is not asked for.
	if f.Only == "pagerduty" && (e.ContactPlan || strings.TrimSpace(env.Config.JSMPlan) != "") {
		checks = append(slices.Clone(checks), preflight.JSMPlan)
	}
	report, err := runChecks(ctx, env, creds, checks, slices.Contains(checks, preflight.JSMPlan))
	if err != nil {
		return err
	}
	out := planOutput{Preflight: report}
	if env.Output == OutputText {
		if err := writeChecks(env.Stdout, env, "Pre-flight checks", report.Checks); err != nil {
			return err
		}
	}
	summary := checksSummary(report.Checks)
	if len(report.With(preflight.Failed)) > 0 {
		env.summarize(summary)
		return out.emit(env, checksError(report))
	}
	if report.CloudID != "" {
		env.Config.CloudID = report.CloudID
	}
	e.Steps, err = env.stepsFor(ctx, creds.set, st, f)
	if err != nil {
		return out.emit(env, err)
	}

	e.Accounts = migrationAccounts(report, env.Config.OrgID)
	reads := map[review.Side]*discover.Snapshot{}
	for _, side := range []review.Side{review.PagerDuty, review.JSM} {
		if (f.Only != "" && f.Only != string(side)) || sideMissing(report, side) || !e.Accounts[side].Valid(side) {
			continue
		}
		// A read of a large account takes minutes, with nothing to count
		// down to: the pages of a list do not say how many follow. So the
		// spinner says which step is reading and how much it has so far.
		act := env.activity("Reading " + side.Label())
		e.Reading = func(p discover.Progress) {
			if p.Done {
				env.Logger.Info("step read", slog.String("side", string(p.Side)), slog.String("step", p.Step), slog.Int("objects", p.Objects))
				return
			}
			act.Say(readingLabel(p))
		}
		s, err := e.Read(ctx, side)
		act.Done()
		if err != nil {
			return out.emit(env, fmt.Errorf("reading %s: %w", side.Label(), err))
		}
		reads[side] = s
		out.Reads = append(out.Reads, readResult(s, false))
	}
	// A side that could not be read for a missing credential is saved for
	// the next plan: the operator gives the credential and plans again.
	if err := checksError(report); err != nil {
		if err := out.writeReads(env); err != nil {
			return err
		}
		env.summarize(append(summary, out.readLines()...))
		return out.emit(env, err)
	}
	for _, side := range []review.Side{review.PagerDuty, review.JSM} {
		if reads[side] != nil {
			continue
		}
		if f.Only == "" || f.Only == string(side) {
			return out.emit(env, fmt.Errorf("could not verify the %s migration account; check the pre-flight report", side.Label()))
		}
		s, err := e.LatestRead(ctx, side)
		if err != nil {
			return out.emit(env, err)
		}
		if s == nil {
			if e.ContactPlan {
				return out.emit(env, fmt.Errorf("no compatible %s contact read; run '%s' with both sides first", side.Label(), env.command("plan "+domainFlag)))
			}
			return out.emit(env, fmt.Errorf("there is no %s read for --only %s to build on yet, as only one made by this build's steps "+
				"can be; run '%s' without --only first", side.Label(), f.Only, env.command("plan")))
		}
		reads[side] = s
		out.Reads = append(out.Reads, readResult(s, true))
	}
	if err := out.writeReads(env); err != nil {
		return err
	}

	// Kept with the version: a new plan asked for from its review repeats
	// these settings of this one, and not what the workspace is set to by
	// then. The choices about services are among them although the form
	// has no field for them: a service excluded with a flag would
	// otherwise be planned again by an untouched form. The choices about
	// teams are not: that plan takes them as any plan does.
	e.Settings = &engine.PlanSettings{
		UserProvisioning: env.Config.UserProvisioning, IncludeStakeholders: stakeholderIDs(env.Config.IncludeStakeholders),
		AccountRoles: env.Config.AccountRoles,
		Only:         f.Only, Kind: strings.TrimPrefix(domainFlag, "--"),
	}
	// Only a plan of the migration keeps them: building its steps reads
	// them, and fails at a setting the steps cannot take as a choice. No
	// step of a contact plan reads them, so such a plan would keep, and
	// its review would show, a setting that nothing checked.
	if !e.ContactPlan {
		e.Settings.Services = serviceChoices(env.Config)
		e.Settings.Schedules = &engine.ScheduleChoices{Mode: env.Config.Schedules, Owners: env.Config.ScheduleOwners, Widen: env.Config.WidenScheduleWindows}
		e.Settings.Escalations = &engine.EscalationChoices{OwnerTeam: env.Config.EscalationOwnerTeam}
	}
	if f.ReviewDefaults {
		e.ChooseDefault = env.chooseDefault
	}
	var act *tui.Activity
	if !f.ReviewDefaults {
		act = env.activity("Building the plan")
	}
	res, err := e.Plan(ctx, reads[review.PagerDuty], reads[review.JSM])
	if act != nil {
		act.Done()
	}
	if err != nil {
		return out.emit(env, err)
	}
	out.Plan = planResult(env.Workspace, res)
	if res.Unchanged {
		applied, err := e.RunOf(ctx, res.Version.Version)
		if err != nil {
			return out.emit(env, err)
		}
		if applied != nil {
			out.Plan.AppliedBy = applied.ID
		}
	}
	// In a terminal the plan ends in its review, where it is read and
	// decided. Everywhere else its files are the way, the CSV among them.
	reviewed := env.Interactive && env.Output == OutputText
	if env.Output == OutputText {
		if err := writePlan(env, out.Plan); err != nil {
			return err
		}
		if !reviewed && res.Version.Plan.HasUserMappings() && res.Version.Blockers == 0 {
			path := displayPath(filepath.Join(out.Plan.Dir, review.MappingFile))
			if _, err := fmt.Fprintf(env.Stdout, "Edit %s and enter one choice in review_decision for every user row. Then run '%s'.\n", path, env.command("plan approve-mappings")); err != nil {
				return err
			}
		}
	}
	env.summarize(planSummary(out.Plan))
	if reviewed {
		// How the plan ends does not depend on what is done there: one with
		// a blocker is still blocked once the operator has read why, and a
		// save that failed there is said, not made the plan's error.
		if err := (&reviewSession{env: env, st: st, e: e, v: res.Version, summary: planSummary(out.Plan)}).open(ctx); err != nil {
			return out.emit(env, err)
		}
	}
	if res.Version.Blockers > 0 {
		return out.emit(env, e.Blocked(res.Version))
	}
	return out.emit(env, nil)
}

// readingLabel is what the spinner of a read says: the side, the step that
// is reading, where it comes among the steps when there are several, and how
// many objects it has read.
func readingLabel(p discover.Progress) string {
	label := "Reading " + p.Side.Label() + ": " + p.Step
	if p.Steps > 1 {
		label += fmt.Sprintf(" (%d of %d)", p.Index, p.Steps)
	}
	if p.Objects > 0 {
		label += fmt.Sprintf(", %d read", p.Objects)
	}
	return label
}

// sideChecks are the checks only one side needs; the secret storage check
// is in both.
var sideChecks = map[review.Side][]preflight.ID{
	review.PagerDuty: {preflight.PagerDutyKey},
	review.JSM: {preflight.Site, preflight.AtlassianToken, preflight.OrgKey, preflight.OrgAdmin, preflight.JSMPlan,
		preflight.Clock, preflight.Services, preflight.UserNotifications, preflight.GlobalEscalations},
}

// sideMissing reports whether a check of side is missing a credential or an
// answer, so the side cannot be read.
func sideMissing(report preflight.Report, side review.Side) bool {
	for _, id := range sideChecks[side] {
		if c, ok := report.Find(id); ok && c.Status == preflight.Missing {
			return true
		}
	}
	return false
}

func migrationAccounts(report preflight.Report, orgID string) map[review.Side]review.MigrationAccount {
	if check, _ := report.Find(preflight.OrgKey); check.Status != preflight.OK {
		orgID = ""
	}
	return map[review.Side]review.MigrationAccount{
		review.PagerDuty: {ID: report.PagerDutyAccount},
		review.JSM:       {ID: report.CloudID, OrgID: orgID},
	}
}

// resolved are the credentials a command runs with, and where each came
// from.
type resolved struct {
	set     credentials.Set
	sources map[credentials.Kind]string
	where   string
}

func (e *Env) credentials(st *store.Store) (resolved, error) {
	vault := e.vault(st)
	set, sources, err := resolveCredentials(vault)
	if err != nil {
		return resolved{}, err
	}
	return resolved{set: set, sources: sources, where: vault.Where()}, nil
}

func planChecks(checks []preflight.ID, contacts bool) []preflight.ID {
	if !contacts {
		return checks
	}
	// Contact runs exercise admin-on-behalf access for each mapped account.
	// They run no services step, so the check of its API has nothing to
	// say about them and its two reads are not made. Nor do they run an
	// escalations step, so the site is not asked for its global escalations.
	return slices.DeleteFunc(slices.Clone(checks), func(id preflight.ID) bool {
		return id == preflight.UserNotifications || id == preflight.Services || id == preflight.GlobalEscalations
	})
}

// Credentials can expire between planning and applying.
func runChecks(ctx context.Context, env *Env, creds resolved, checks []preflight.ID, needsJSMPlan bool) (preflight.Report, error) {
	jsmPlan := ""
	var err error
	if needsJSMPlan {
		if jsmPlan, err = statedJSMPlan(ctx, env); err != nil {
			return preflight.Report{}, err
		}
		env.Config.JSMPlan = jsmPlan
	}
	site, err := normalizeSite(env.Config.Site)
	if err != nil {
		return preflight.Report{}, fmt.Errorf("site %q: %w", env.Config.Site, err)
	}
	// The API clients choose the Atlassian API host by the site's name.
	env.Config.Site = site
	cloudID, err := cloudIDFor(env, site)
	if err != nil {
		return preflight.Report{}, err
	}
	if env.Config.PagerDutyRegion, err = pagerDutyRegion(env.Config.PagerDutyRegion); err != nil {
		return preflight.Report{}, err
	}
	clients, err := env.Clients(creds.set)
	if err != nil {
		return preflight.Report{}, err
	}
	act := env.activity("Running the pre-flight checks")
	defer act.Done()
	return preflight.Run(ctx, clients, preflight.Input{
		Credentials:   creds.set,
		Sources:       creds.sources,
		SecretStorage: creds.where,
		Site:          site,
		CloudID:       cloudID,
		OrgID:         env.Config.OrgID,
		JSMPlan:       jsmPlan,
		Checks:        checks,
		Now:           env.Now,
	})
}

// planOutput is what plan reports: in JSON, one document at the end.
type planOutput struct {
	Preflight preflight.Report `json:"preflight"`
	Reads     []readOutput     `json:"reads,omitempty"`
	Plan      *planVersion     `json:"plan,omitempty"`
}

type readOutput struct {
	Side     review.Side `json:"side"`
	At       time.Time   `json:"at"`
	Complete bool        `json:"complete"`
	// Reused means the read is from an earlier plan: plan --only read the
	// other side again.
	Reused bool `json:"reused,omitempty"`
}

func readResult(s *discover.Snapshot, reused bool) readOutput {
	return readOutput{Side: s.Side(), At: s.At(), Complete: s.Complete(), Reused: reused}
}

// planVersion is a plan version as plan and apply report it. Its messages
// are cleaned, as in the review files.
type planVersion struct {
	ContactPreview bool `json:"contact_preview,omitempty"`
	Version        int  `json:"version"`
	Unchanged      bool `json:"unchanged"`
	// AppliedBy is the run that applied an unchanged version: nothing has
	// changed since, so there is nothing new to apply.
	AppliedBy string             `json:"applied_by,omitempty"`
	Dir       string             `json:"dir"`
	Hash      string             `json:"hash"`
	Summary   review.Summary     `json:"summary"`
	Messages  []messages.Message `json:"messages"`
}

func planResult(ws *store.Workspace, res engine.PlanResult) *planVersion {
	v := res.Version
	msgs := make([]messages.Message, len(v.Plan.Messages))
	for i, m := range messages.ByClass(v.Plan.Messages) {
		msgs[i] = m.Redacted()
		msgs[i].Item = messages.Clean(m.Item)
	}
	return &planVersion{
		ContactPreview: v.ContactPreview, Version: v.Version, Unchanged: res.Unchanged, Dir: filepath.Join(ws.ArtifactsDir(), v.Dir), Hash: v.Hash,
		Summary: review.Summarize(v.Plan), Messages: msgs,
	}
}

// emit ends the command: in JSON, it writes the one document, then returns
// err either way.
func (o planOutput) emit(env *Env, err error) error {
	if env.Output != OutputJSON {
		return err
	}
	if werr := writeJSON(env.Stdout, o); werr != nil {
		return errors.Join(err, werr)
	}
	return err
}

func (o planOutput) readLines() []string {
	lines := make([]string, len(o.Reads))
	for i, r := range o.Reads {
		state := "complete"
		if !r.Complete {
			state = "incomplete"
		}
		if r.Reused {
			lines[i] = fmt.Sprintf("Using the %s read of %s: %s", r.Side.Label(), r.At.Format(time.RFC3339), state)
		} else {
			lines[i] = fmt.Sprintf("Read %s: %s", r.Side.Label(), state)
		}
	}
	return lines
}

func (o planOutput) writeReads(env *Env) error {
	if env.Output != OutputText || len(o.Reads) == 0 {
		return nil
	}
	lines := o.readLines()
	for i, r := range o.Reads {
		tone, mark := tui.Good, tui.MarkGood
		if !r.Complete {
			tone, mark = tui.Caution, tui.MarkCaution
		}
		lines[i] = env.marked(tone, mark, lines[i])
	}
	_, err := io.WriteString(env.Stdout, "\n"+strings.Join(lines, "\n")+"\n")
	return err
}

// writePlan prints the plan: its counts per step, what needs the operator,
// and where its review files are. Every blocker is listed, because nothing
// can go on until each one is fixed. On a screen the steps line up, and the
// counts of what needs the operator have the color of their class.
func writePlan(env *Env, v *planVersion) error {
	t := env.theme()
	var b strings.Builder
	var head string
	switch {
	case v.ContactPreview && v.Unchanged:
		head = fmt.Sprintf("Contact preview v%d is unchanged.", v.Version)
	case v.ContactPreview:
		head = fmt.Sprintf("Contact preview v%d is ready for review.", v.Version)
	case v.AppliedBy != "":
		head = fmt.Sprintf("Plan v%d is unchanged since run %s applied it: there is nothing new to apply.", v.Version, v.AppliedBy)
	case v.Unchanged:
		head = fmt.Sprintf("Plan v%d is unchanged, so no new version was written.", v.Version)
	default:
		head = fmt.Sprintf("Plan v%d: %s.", v.Version, count(v.Summary.Calls, "call"))
	}
	b.WriteString("\n" + t.Strong(head) + "\n")
	var steps [][]string
	for _, s := range v.Summary.Steps {
		var parts []string
		for _, a := range review.Actions {
			if n := s.Of(a); n > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", n, a))
			}
		}
		if t.Rich() {
			steps = append(steps, []string{s.Step, strings.Join(parts, ", ")})
			continue
		}
		fmt.Fprintf(&b, "  %s: %s\n", s.Step, strings.Join(parts, ", "))
	}
	b.WriteString(env.columns(steps, "  "))
	fmt.Fprintf(&b, "Messages: %s.\n", messageCounts(t, v.Summary.Messages))
	if v.ContactPreview {
		fmt.Fprintf(&b, "Read-only preview of contact and notification rule proposals: '%s' shows them, and so does %s.\n",
			env.command("review"), displayPath(filepath.Join(v.Dir, review.PlanMarkdownFile)))
	} else {
		fmt.Fprintf(&b, "Review files: %s (plan.md lists every call, risk-queue.md every message).\n", t.Paint(tui.Note, displayPath(v.Dir)))
	}
	var blockers []messages.Message
	for _, m := range v.Messages {
		if m.Class == messages.Blocker {
			blockers = append(blockers, m)
		}
	}
	if len(blockers) > 0 {
		heading := "To fix before apply can run:"
		if v.ContactPreview {
			heading = "To complete the preview:"
		}
		b.WriteString("\n" + t.Strong(heading) + "\n")
		if err := writeMessages(&b, env, blockers); err != nil {
			return err
		}
	}
	_, err := io.WriteString(env.Stdout, env.wrapped(b.String()))
	return err
}

// messageCounts is c as Counts.String gives it, "0 blockers, 2 warnings, …",
// with each count that is not zero in the color of its class: what needs the
// operator stands out, and a plan that needs nothing stays quiet.
func messageCounts(t tui.Theme, c messages.Counts) string {
	parts := make([]string, len(messages.Classes))
	for i, class := range messages.Classes {
		parts[i] = messages.Quantity(c.Of(class), class)
		if c.Of(class) > 0 {
			parts[i] = t.Paint(classTones[class], parts[i])
		}
	}
	return strings.Join(parts, ", ")
}

func planSummary(v *planVersion) []string {
	if v.ContactPreview {
		return []string{fmt.Sprintf("Read-only contact preview v%d", v.Version), "Review files: " + displayPath(v.Dir)}
	}
	first := fmt.Sprintf("Plan v%d: %s; %s", v.Version, count(v.Summary.Calls, "call"), v.Summary.Messages)
	if v.Unchanged {
		first = fmt.Sprintf("Plan v%d is unchanged: %s; %s", v.Version, count(v.Summary.Calls, "call"), v.Summary.Messages)
	}
	return []string{first, "Review files: " + displayPath(v.Dir)}
}

// cloudIDFor is the cloudId the site's answer is compared with: one given for
// this run with --cloud-id or the environment, or else the saved one, but only
// for the saved site. The saved cloudId belongs to that site, so checking
// another site against it would report a move that never happened.
func cloudIDFor(env *Env, site string) (string, error) {
	saved, err := LoadConfigFile(env.Workspace)
	if err != nil {
		return "", err
	}
	if env.Config.CloudID != saved.CloudID {
		return env.Config.CloudID, nil
	}
	if savedSite, err := normalizeSite(saved.Site); err == nil && savedSite == site {
		return saved.CloudID, nil
	}
	return "", nil
}

// statedJSMPlan is the plan from --jsm-plan, the environment or config.yaml.
// An interactive operator who has not stated one is asked, and the answer is
// saved for the next runs.
func statedJSMPlan(ctx context.Context, env *Env) (string, error) {
	plan := strings.ToLower(strings.TrimSpace(env.Config.JSMPlan))
	if plan != "" || !env.Interactive {
		return plan, nil
	}
	options := make([]tui.Option, len(preflight.JSMPlans))
	for i, p := range preflight.JSMPlans {
		options[i] = tui.Option{Key: p, Label: capitalize(p)}
	}
	plan, err := env.Choose(ctx, "Which JSM plan does the site have?",
		"No API reports it, so jsm-ops-migrator asks. The answer is saved in config.yaml.", options, "")
	if err != nil {
		return "", err
	}
	cfg, err := LoadConfigFile(env.Workspace)
	if err != nil {
		return "", err
	}
	cfg.JSMPlan = plan
	return plan, SaveConfig(env.Workspace, cfg)
}

// checksError is the command's error for the report: a failed check is an
// error, and a missing credential or answer exits with ExitAwaitingInput.
func checksError(report preflight.Report) error {
	failedChecks, missingChecks := report.With(preflight.Failed), report.With(preflight.Missing)
	switch {
	case len(failedChecks) > 0:
		msg := fmt.Sprintf("%s failed: %s", count(len(failedChecks), "check"), checkTitles(failedChecks))
		if len(missingChecks) > 0 {
			msg += "; missing: " + checkTitles(missingChecks)
		}
		return errors.New(msg)
	case len(missingChecks) > 0:
		return awaitingInput(fmt.Errorf("missing: %s", checkTitles(missingChecks)))
	}
	return nil
}

func checkTitles(checks []preflight.Check) string {
	titles := make([]string, len(checks))
	for i, c := range checks {
		titles[i] = c.Title
	}
	return strings.Join(titles, ", ")
}

func (e *Env) newEngine(st *store.Store) *engine.Engine {
	return &engine.Engine{Store: st, Workspace: e.Workspace, Now: e.Now, Command: e.command}
}
