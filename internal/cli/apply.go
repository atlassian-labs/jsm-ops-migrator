package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// runApply writes the latest plan version to JSM, once it is confirmed. A
// plan with a blocker exits with ExitBlocked, and a plan.json changed since
// plan wrote it, or an acceptance file that does not accept the plan, with
// ExitValidationFailed. Without a terminal, the operator confirms the plan
// by naming its version or supplying an acceptance file. The pre-flight
// checks run again first, because a credential can expire between plan and
// apply, and one of the checks apply writes with that could not run stops it
// before anything is written.
//
// A run whose items do not all end done exits with ExitPartial: the run
// carried on past each failure, and its record says what is left. So does a
// run that the first Ctrl+C, or pause in another window, stopped before its
// next item; resume finishes it.
func runApply(ctx context.Context, env *Env, f ApplyFlags) error {
	st, err := env.OpenStore(ctx, store.OpenExisting)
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
	v, err := e.Latest(ctx)
	if err != nil {
		return err
	}
	if v == nil {
		return fmt.Errorf("there is no plan to apply yet; run '%s' first", env.command("plan"))
	}
	v, err = confirmedVersion(ctx, e, v, f)
	if err != nil {
		return err
	}
	// Every refusal comes before the confirmation is asked for, so nobody
	// fills in a file for a plan that can never be applied.
	creds, err := env.credentials(st)
	if err != nil {
		return err
	}
	e.Redactor = creds.set.Redactor()
	if err := e.CheckPlan(ctx, v); err != nil {
		return err
	}

	contacts := v.ContactPlan
	report, err := runChecks(ctx, env, creds, planChecks(preflight.All, contacts), true)
	if err != nil {
		return err
	}
	out := applyOutput{Preflight: report}
	if env.Output == OutputText {
		if err := writeChecks(env.Stdout, env, "Pre-flight checks", report.Checks); err != nil {
			return err
		}
	}
	if err := writePreflightError("apply", report); err != nil {
		env.summarize(checksSummary(report.Checks))
		return out.emit(env, err)
	}
	// The API token runs every call, and it is personal, so its account is
	// who confirms.
	if report.Operator == nil || report.Operator.AccountID == "" {
		return out.emit(env, errors.New("the org admin check did not find your account, so the confirmation cannot name it"))
	}
	e.Accounts = migrationAccounts(report, env.Config.OrgID)
	if err := e.CheckAccounts(v); err != nil {
		return out.emit(env, err)
	}
	env.Config.CloudID = report.CloudID
	env.ServicesNotInPlan = report.ServicesNotInPlan
	if e.Steps, err = env.stepsFor(ctx, creds.set, st, PlanFlags{Contacts: contacts}); err != nil {
		return out.emit(env, err)
	}
	if err := e.CheckPlanSteps(ctx, v); err != nil {
		return out.emit(env, err)
	}
	pv := planResult(env.Workspace, engine.PlanResult{Version: v})
	if env.Output == OutputText {
		if err := writePlan(env, pv); err != nil {
			return err
		}
	}

	// A Ctrl+C during the checks or the prompts stops apply before the run
	// exists, so nothing waits for resume; nobody is asked to confirm a plan
	// after asking to stop.
	stopped := func() error {
		return out.emit(env, fmt.Errorf("stopped at Ctrl+C; plan v%d was not applied, and nothing was written", v.Version))
	}
	if interrupted(env) {
		return stopped()
	}
	c := review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: report.Operator.AccountID, ActiveOrgAdmin: report.Operator.ActiveOrgAdmin}
	c.Accepted, err = acceptWarnings(ctx, env, v, f.AcceptFile)
	if errors.Is(err, tui.ErrCanceled) {
		return out.declined(env, v.Version)
	}
	if err != nil {
		return out.emit(env, err)
	}
	switch {
	case env.Interactive:
		yes, err := askToApply(ctx, env, v, c.AccountID)
		if err != nil {
			return out.emit(env, err)
		}
		if !yes {
			return out.declined(env, v.Version)
		}
		c.Via = review.ViaPrompt
	case f.Version != 0:
		c.Via = review.ViaVersion
	case f.AcceptFile != "":
		c.Via = review.ViaFile
	default:
		return out.emit(env, awaitingInput(fmt.Errorf("confirm plan v%d with --version %d or --accept-file PATH when running without a terminal", v.Version, v.Version)))
	}
	c.At = env.Now()
	if interrupted(env) {
		return stopped()
	}

	view := startRunView(env, e)
	view.begin(v.Plan, false)
	res, err := e.Apply(ctx, v, c)
	view.close()
	return finishRun(env, out, res, err)
}

// A version or acceptance file can name the current plan in either history.
func confirmedVersion(ctx context.Context, e *engine.Engine, latest *engine.PlanVersion, f ApplyFlags) (*engine.PlanVersion, error) {
	version := f.Version
	if version == latest.Version || version == 0 && f.AcceptFile == "" {
		return latest, nil
	}
	other, err := e.LatestOfKind(ctx, !latest.ContactPlan)
	if err != nil {
		return nil, err
	}
	if version == 0 {
		if other == nil {
			return latest, nil
		}
		data, err := os.ReadFile(f.AcceptFile)
		if err != nil {
			return nil, fmt.Errorf("reading the acceptance file: %w", err)
		}
		a, err := review.ParseAcceptance(data)
		if err != nil {
			return nil, messages.ValidationFailed(err)
		}
		version = a.PlanVersion
	}
	if version == latest.Version {
		return latest, nil
	}
	if other != nil && version == other.Version {
		return other, nil
	}
	return nil, messages.ValidationFailed(fmt.Errorf("requested plan v%d, but the latest plan is v%d", version, latest.Version))
}

// writeNeeds are the checks apply and resume write on: the API token makes every call,
// and the others identify the accounts the plan was made for and the
// operator the confirmation names. The checks of the plan, the clock, the
// services API and the APIs still being built keep their warnings: a service
// call the API refuses is recorded with its item, and no other call depends
// on them. One warning of the services check stops apply all the same, and
// not from here: the site's answer that its plan has no services. A call for
// services cannot succeed on that answer, and the calls before it would take
// effect first, so apply hands it to the services step
// (Env.ServicesNotInPlan), which refuses a plan that has a call for
// services. resume does not hand it on: no other command ends a run, so
// its run goes on and records the refused call with its item.
var writeNeeds = []preflight.ID{preflight.PagerDutyKey, preflight.Site, preflight.AtlassianToken, preflight.OrgKey, preflight.OrgAdmin}

// writePreflightError also rejects required checks that could not run.
func writePreflightError(command string, report preflight.Report) error {
	return requiredChecksError(command, report, writeNeeds)
}

func requiredChecksError(command string, report preflight.Report, required []preflight.ID) error {
	if err := checksError(report); err != nil {
		return err
	}
	var titles []string
	for _, id := range required {
		if c, ok := report.Find(id); !ok || (c.Status != preflight.OK && c.Status != preflight.Warning) {
			titles = append(titles, id.Title())
		}
	}
	if len(titles) == 0 {
		return nil
	}
	again := "they can"
	if len(titles) == 1 {
		again = "it can"
	}
	return fmt.Errorf("nothing was written, because %s could not run: %s; run %s again once %s",
		count(len(titles), "check"), strings.Join(titles, ", "), command, again)
}

func acceptWarnings(ctx context.Context, env *Env, v *engine.PlanVersion, override string) ([]review.Accepted, error) {
	path := override
	if path == "" {
		path = filepath.Join(env.Workspace.ArtifactsDir(), v.Dir, review.AcceptanceTemplateFile)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && override == "" {
		return nil, messages.ValidationFailed(fmt.Errorf("%s is missing; run plan again or supply --accept-file", displayPath(path)))
	}
	if err != nil {
		return nil, fmt.Errorf("reading the acceptance file: %w", err)
	}
	a, err := review.ParseAcceptance(data)
	if err != nil {
		return nil, messages.ValidationFailed(fmt.Errorf("%s: %w", displayPath(path), err))
	}
	accepted, err := a.Accept(v.Plan, v.Hash)
	if override == "" && errors.Is(err, review.ErrMissingReasons) {
		if !env.Interactive {
			return nil, awaitingInput(fmt.Errorf("fill in the missing warning reasons in %s and run '%s': %w", displayPath(path), env.command(fmt.Sprintf("apply --version %d", v.Version)), err))
		}
		if err := askMissingReasons(ctx, env, v, &a); err != nil {
			return nil, err
		}
		accepted, err = a.Accept(v.Plan, v.Hash)
	}
	if err != nil {
		return nil, messages.ValidationFailed(fmt.Errorf("%s: %w", displayPath(path), err))
	}
	return accepted, nil
}

// The file's plan identity and warning IDs have already been checked. Keep
// reasons entered in the file and ask only about the unfinished entries.
func askMissingReasons(ctx context.Context, env *Env, v *engine.PlanVersion, a *review.Acceptance) error {
	descriptions := make(map[string]string)
	for _, m := range v.Plan.Messages {
		if m.Class == messages.Warning {
			descriptions[m.ID()] = m.Text
		}
	}
	var qs []tui.Question
	var missing []int
	for i, w := range a.Warnings {
		if review.IsReason(w.Reason) {
			continue
		}
		missing = append(missing, i)
		qs = append(qs, tui.Question{
			Title:       messages.Clean(w.ID),
			Description: messages.Clean(descriptions[w.ID]),
			Placeholder: "Your reason for accepting this risk",
			Validate: func(s string) error {
				if !review.IsReason(s) {
					return errors.New("enter a short reason or press Ctrl+C to stop")
				}
				return nil
			},
		})
	}
	record := filepath.Join(store.ArtifactsDir, v.Dir, review.ConfirmationFile)
	heading := fmt.Sprintf("Review %s for plan v%d\n"+
		"Each warning needs a note so reviewers know why you accepted the risk.\n"+
		"If you apply, your notes are saved in your workspace at %s.\n"+
		"Press Ctrl+C to stop if you don't accept a risk.\n"+
		"Enter submits each note. You'll confirm separately before applying the plan.",
		messages.Quantity(len(qs), messages.Warning), v.Version, record)
	answers, err := env.askWarningNotes(ctx, heading, qs)
	if err != nil {
		return err
	}
	for i, index := range missing {
		a.Warnings[index].Reason = answers[i]
	}
	return nil
}

// askToApply is the last question before the first write.
func askToApply(ctx context.Context, env *Env, v *engine.PlanVersion, account string) (bool, error) {
	choice, err := env.Choose(ctx,
		fmt.Sprintf("Apply plan v%d to %s?", v.Version, env.Config.Site),
		fmt.Sprintf("It makes %s with the API token of account %s, which the confirmation records.",
			count(v.Calls, "call"), account),
		[]tui.Option{{Key: "yes", Label: "Yes, apply it"}, {Key: "no", Label: "No, stop here"}}, "no")
	if errors.Is(err, tui.ErrCanceled) {
		return false, nil
	}
	return choice == "yes", err
}

// applyOutput is what apply reports: in JSON, one document at the end.
type applyOutput struct {
	Preflight preflight.Report `json:"preflight"`
	// NotConfirmed means the operator declined or left a prompt before apply.
	NotConfirmed bool       `json:"not_confirmed,omitempty"`
	Run          *runOutput `json:"run,omitempty"`
}

func (o applyOutput) declined(env *Env, version int) error {
	o.NotConfirmed = true
	summary := fmt.Sprintf("Plan v%d was not applied: nothing was written", version)
	env.summarize([]string{summary})
	if env.Output == OutputText {
		if _, err := fmt.Fprintf(env.Stdout, "\n%s.\n", summary); err != nil {
			return err
		}
	}
	return o.emit(env, nil)
}

func (o applyOutput) emit(env *Env, err error) error {
	if env.Output != OutputJSON {
		return err
	}
	if werr := writeJSON(env.Stdout, o); werr != nil {
		return errors.Join(err, werr)
	}
	return err
}

// runOutput is a run as apply reports it. Counts are null when the journal
// could not be read, so nothing is known about the items, and Record is left
// out when the run record could not be written. NotDone are the messages of
// the items that did not end done, cleaned as in the run record.
type runOutput struct {
	ID          string             `json:"id"`
	PlanVersion int                `json:"plan_version"`
	State       review.RunState    `json:"state"`
	Counts      *runCounts         `json:"counts"`
	Record      string             `json:"record,omitempty"`
	NotDone     []messages.Message `json:"not_done,omitempty"`
}

type runCounts struct {
	Total    int `json:"total"`
	Done     int `json:"done"`
	Failed   int `json:"failed"`
	Unknown  int `json:"unknown"`
	Declined int `json:"declined"`
	Pending  int `json:"pending"`
}

func runResult(ws *store.Workspace, res engine.RunResult) *runOutput {
	out := &runOutput{ID: res.Info.ID, PlanVersion: res.Info.PlanVersion, State: res.Info.State}
	if res.RecordWritten {
		out.Record = filepath.Join(ws.ArtifactsDir(), res.Info.Record)
	}
	if res.Record.ID == "" {
		return out
	}
	c := res.Record.Counts()
	out.Counts = &runCounts{Total: res.Info.Total, Done: c.Done, Failed: c.Failed, Unknown: c.Unknown,
		Declined: c.Declined, Pending: res.Info.Total - c.Done - c.Failed - c.Unknown - c.Declined}
	for _, e := range res.Record.Entries {
		if e.State == review.Done {
			continue
		}
		for _, m := range e.Messages {
			m = m.Redacted()
			m.Item = messages.Clean(m.Item)
			out.NotDone = append(out.NotDone, m)
		}
	}
	return out
}

// maxNotDone keeps the terminal readable after a run with many failures;
// run.md lists every one.
const maxNotDone = 20

func writeRun(env *Env, r *runOutput) error {
	t := env.theme()
	// The mark says at a glance what the line says in words: every item
	// done, or something left for the operator.
	tone, mark := tui.Caution, tui.MarkCaution
	if r.Counts != nil && r.State == review.Completed && r.Counts.Done == r.Counts.Total {
		tone, mark = tui.Good, tui.MarkGood
	}
	var b strings.Builder
	b.WriteString("\n" + env.marked(tone, mark, t.Strong(runLine(r)+".")) + "\n")
	if len(r.NotDone) > 0 {
		b.WriteString("\n" + t.Strong("Not done:") + "\n")
		if err := writeMessages(&b, env, r.NotDone[:min(len(r.NotDone), maxNotDone)]); err != nil {
			return err
		}
		if len(r.NotDone) > maxNotDone {
			fmt.Fprintf(&b, "  and %d more\n", len(r.NotDone)-maxNotDone)
		}
	}
	if r.Record == "" {
		b.WriteString("The run record could not be written; state.db keeps every result.\n")
	} else {
		fmt.Fprintf(&b, "Record: %s (with run.json and mapping.csv beside it).\n", t.Paint(tui.Note, displayPath(r.Record)))
	}
	_, err := io.WriteString(env.Stdout, env.wrapped(b.String()))
	return err
}

// runLine says how far the run got: "Run <id> of plan v1: 1 of 2 items done;
// 1 failed".
func runLine(r *runOutput) string {
	if r.Counts == nil {
		return fmt.Sprintf("Run %s of plan v%d: its journal could not be read, so what it did is not known", r.ID, r.PlanVersion)
	}
	line := fmt.Sprintf("Run %s of plan v%d: %d of %d items done", r.ID, r.PlanVersion, r.Counts.Done, r.Counts.Total)
	if rest := notDone(*r.Counts); rest != "" {
		line += "; " + rest
	}
	return line
}

// notDone says how many items are not done, by state: "2 failed, 1 unknown".
func notDone(c runCounts) string {
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{{c.Failed, "failed"}, {c.Unknown, "unknown"}, {c.Declined, "declined"}, {c.Pending, "not taken yet"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	return strings.Join(parts, ", ")
}

func runSummary(r *runOutput) []string {
	if r.Record == "" {
		return []string{runLine(r), "The run record could not be written"}
	}
	return []string{runLine(r), "Record: " + displayPath(r.Record)}
}

func have(n int) string {
	if n == 1 {
		return " has"
	}
	return " have"
}

// runError is the command's error for a run: nil when every item is done,
// and otherwise one that exits with ExitPartial. resume is the command that
// goes on with an unfinished run.
func runError(r *runOutput, resume string) error {
	if r.Counts == nil {
		return messages.PartiallyComplete(fmt.Errorf("the journal of run %s could not be read, so what it did is not known", r.ID))
	}
	stopped := fmt.Errorf("run %s was %s after %d of %d items; run '%s' to finish it",
		r.ID, r.State, r.Counts.Total-r.Counts.Pending, r.Counts.Total, resume)
	switch {
	case r.State != review.Completed && r.Counts.Unknown > 0:
		// The write may have taken effect, so the lookup comes before
		// anything else, whatever stopped the run and whatever still waits.
		return messages.PartiallyComplete(fmt.Errorf("%s an unknown outcome, so run %s is unfinished; "+
			"run '%s' to look them up before anything else",
			count(r.Counts.Unknown, "call")+have(r.Counts.Unknown), r.ID, resume))
	case r.State != review.Completed && r.Counts.Failed > 0:
		// A write failed before the run stopped: the stop does not make
		// that less of an error.
		return messages.PartiallyComplete(stopped)
	case r.State != review.Completed:
		// Paused on request, or waiting for something outside the tool,
		// with no write unresolved: nothing failed, so this is not reported
		// as an error.
		return messages.Unfinished(stopped)
	case r.Counts.Done < r.Counts.Total:
		return messages.PartiallyComplete(fmt.Errorf("%d of %d items are not done (%s); see %s",
			r.Counts.Total-r.Counts.Done, r.Counts.Total, notDone(*r.Counts), displayPath(r.Record)))
	}
	return nil
}
