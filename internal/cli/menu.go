package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

const menuTitle = "JSM Ops Migrator"

var menuItems = []tui.MenuItem{
	{Key: "plan", Label: "Plan", Description: "read PagerDuty and JSM and build a new plan"},
	{Key: "teams", Label: "Teams", Description: "choose the Atlassian team for each PagerDuty team"},
	{Key: "review", Label: "Review", Description: "read the plan, decide its user mappings and accept its warnings"},
	{Key: "apply", Label: "Apply", Description: "write the confirmed plan to JSM Operations"},
	{Key: "resume", Label: "Resume", Description: "continue an apply that was paused or interrupted"},
	{Key: "pause", Label: "Pause", Description: "stop an apply running in another window after its current write"},
	{Key: "login", Label: "Login", Description: "store or change the credentials, site and organization"},
}

// menuCommands are the command lines of the actions that are not a command
// of their own name.
var menuCommands = map[string][]string{"teams": {"plan", "review-teams"}}

// MenuState is what the menu shows about the workspace: the saved site and
// organization, and whether every credential is available. The Run engine
// sets Plan and Run through Options.DescribeWorkspace.
type MenuState struct {
	Exists            bool
	Site, OrgID       string
	CredentialsStored *bool // nil when it cannot be told without a passphrase or the keychain
	Plan              *PlanStatus
	Run               *RunStatus
	Problem           []string // what went wrong, a line each, when the workspace cannot be read
	// Workspace is the folder --workspace named, absolute, and "" without
	// the flag: what a command the operator is told to run next repeats.
	Workspace string
	// stepFormats is Options.StepFormats, for DescribeWorkspace.
	stepFormats, contactStepFormats string
}

// PlanStatus describes the latest plan version.
type PlanStatus struct {
	NeedsMappingApproval, LegacyMappingExport bool
	ContactPreview                            bool
	Version, Changes, Blockers, Warnings      int
	// UndecidedTeams is how many PagerDuty teams the plan leaves out until
	// the operator chooses an Atlassian team for each.
	UndecidedTeams int
	// Accepted is how many of the warnings have a reason in the plan's
	// acceptance file, which the review writes and apply reads, counted as
	// the review shows them: a file apply would refuse accepts none.
	Accepted int
	// Acceptance says what apply would stop at in that file before it asks
	// anything, engine.AcceptanceMissing or engine.AcceptanceRefused, and
	// nothing for a file it takes. Apply needs the file for a plan without
	// a warning too.
	Acceptance string
	Dir        string // its review files
	// UnusableRead means apply would refuse the plan because other steps or
	// read formats made the JSM read it was built from: nothing but a new
	// plan gets past that, so nothing else is the next step.
	UnusableRead bool
}

// RunState is the state of the latest apply.
type RunState string

const (
	RunRunning     RunState = "running"
	RunPaused      RunState = "paused"
	RunInterrupted RunState = "interrupted"
	RunCompleted   RunState = "completed"
)

// RunStatus describes the latest apply.
type RunStatus struct {
	PlanVersion            int
	State                  RunState
	Written, Total, Failed int
	Record                 string // the run record file
}

// runMenu is what jsm-ops-migrator does without a command in a terminal. The
// whole session runs on the terminal's full screen: the menu, then the chosen
// action exactly as if it had been typed with the same global flags, then the
// menu again with that action's result in it, until the operator quits. On
// quit the terminal is left as it was.
func runMenu(ctx context.Context, args []string, r *runner, stdin io.Reader, stdout, stderr io.Writer, opts Options, b bodies, h hooks) int {
	lines := h.linesOnly()
	if !lines {
		restore := tui.FullScreen(stdout)
		defer restore()
		// A forced exit skips deferred calls, so it restores the screen first.
		if force := opts.ForceExit; force != nil {
			opts.ForceExit = func() { restore(); force() }
		}
	}
	var last []tui.Line
	for {
		status, selected := describeMenu(r.menuState(ctx))
		if len(last) > 0 {
			status = append(append(status, tui.Line{}), last...)
		}
		if !lines {
			tui.ClearScreen(stdout)
		}
		// No command runs while the menu waits, so nothing else takes a
		// Ctrl+C then. It quits the menu, as the key does on a screen: where
		// the terminal keeps its line editing, the menu hears of it no other
		// way and would wait on.
		asking, stop := untilInterrupt(ctx, opts.Interrupts)
		choice, err := h.menu(asking, stdin, stdout, r.color(), menuTitle, status, menuItems, selected)
		interrupted := asking.Err() != nil
		stop()
		if err != nil {
			opts.RenderError(stdout, stderr, r.errorLook(), false, err)
			return ExitError
		}
		if choice == tui.QuitKey || interrupted {
			return ExitOK
		}
		drainInterrupts(opts.Interrupts)
		// The command draws on the screen as usual, so it can still prompt
		// and show progress; a copy of its output becomes the menu's result.
		var captured bytes.Buffer
		command := []string{choice}
		if c, ok := menuCommands[choice]; ok {
			command = c
		}
		code, ran := executeOnce(ctx, append(slices.Clone(args), command...), stdin,
			tui.Tee(stdout, &captured), tui.Tee(stderr, &captured), opts, b, h)
		// What the operator asked for on the way out of the action's screen
		// runs before the menu comes back, and is what the menu then shows
		// the result of.
		// It gets the global flags the action ran with, which are the
		// menu's and, after a plan the review asked for, that plan's too.
		for len(ran.next) > 0 {
			choice = ran.next[0]
			captured.Reset()
			code, ran = executeOnce(ctx, append(slices.Clone(ran.globals), ran.next...), stdin,
				tui.Tee(stdout, &captured), tui.Tee(stderr, &captured), opts, b, h)
		}
		last = lastResult(choice, code, ran.unfinished, ran.summary, ran.failure, captured.String())
	}
}

// lastResult is the block the menu shows about the action that just ran: its
// name and how it ended, then the command's summary, or else the error that
// stopped it, as the command printed it, or else the end of what it printed.
// The block is only ever about that one action, so it carries no label that
// says so.
func lastResult(choice string, code int, unfinished bool, summary, failure []string, output string) []tui.Line {
	head := tui.Line{Text: menuLabel(choice) + " finished", Tone: tui.Good}
	switch {
	case unfinished:
		// A run that was paused or is waiting did not fail.
		head = tui.Line{Text: menuLabel(choice) + " stopped", Tone: tui.Caution}
	case code != ExitOK:
		head = tui.Line{Text: menuLabel(choice) + " failed", Tone: tui.Bad}
	}
	switch {
	case summary != nil:
	case unfinished && len(failure) > 0:
		summary = failure
	case code != ExitOK && len(failure) > 0:
		summary = append([]string{"Error: " + failure[0]}, failure[1:]...)
	default:
		summary = tui.LastLines(output, maxResultLines)
	}
	lines := []tui.Line{head}
	for _, line := range summary {
		lines = append(lines, tui.Line{Text: line, Detail: true})
	}
	return lines
}

// maxResultLines keeps the menu on one screen whatever a command without a
// summary printed; what it wrote to stderr is also in its log file.
const maxResultLines = 8

func menuLabel(key string) string {
	for _, it := range menuItems {
		if it.Key == key {
			return it.Label
		}
	}
	return key
}

// untilInterrupt is ctx until the first Ctrl+C on sigs, which cancels it.
// stop ends the watch and returns once nothing reads sigs anymore, so the
// command that starts next gets every Ctrl+C that is meant for it.
func untilInterrupt(ctx context.Context, sigs <-chan os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	if sigs == nil {
		return ctx, cancel
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case _, open := <-sigs:
			if open {
				cancel()
			}
		case <-done:
		}
	}()
	return ctx, func() {
		close(done)
		<-stopped
		cancel()
	}
}

// drainInterrupts drops a Ctrl+C that arrived while no command was running, so
// it cannot stop the next command the moment it starts.
func drainInterrupts(ch <-chan os.Signal) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// menuState reads the workspace without creating or locking anything.
func (r *runner) menuState(ctx context.Context) MenuState {
	dir, err := r.workspaceDir()
	if err != nil {
		return MenuState{Problem: errorLines(err)}
	}
	s := MenuState{Workspace: r.flagWorkspace(), stepFormats: r.opts.StepFormats, contactStepFormats: r.opts.ContactStepFormats}
	ws, err := store.OpenWorkspace(dir, false)
	switch {
	case errors.Is(err, store.ErrWorkspaceNotFound):
		return s
	case err != nil:
		s.Problem = errorLines(err)
		return s
	}
	s.Exists = true
	cfg, err := loadConfig(ws, r.flags)
	if err != nil {
		s.Problem = errorLines(err)
		return s
	}
	// The header shows only what is saved, and so checked, never a --site or
	// environment override for one run.
	saved, err := LoadConfigFile(ws)
	if err != nil {
		s.Problem = errorLines(err)
		return s
	}
	s.Site, s.OrgID = saved.Site, saved.OrgID
	s.CredentialsStored = credentialsStatus(ctx, ws, r.opts.Keychain)
	if r.opts.DescribeWorkspace != nil {
		r.opts.DescribeWorkspace(ctx, ws, cfg, &s)
	}
	return s
}

// describeWorkspace adds the latest plan version and run to the menu's
// status, from what state.db keeps in clear, so it needs neither the data
// key nor the lock: the menu shows where a run in another window stands, in
// a workspace whose key is behind a passphrase too.
func describeWorkspace(ctx context.Context, ws *store.Workspace, _ Config, s *MenuState) {
	st, err := engine.ReadStatus(ctx, ws)
	if err != nil {
		s.Problem = errorLines(err)
		return
	}
	if p := st.Plan; p != nil {
		preview, err := p.ReadOnlyContactPreview(ws)
		if err != nil {
			s.Problem = errorLines(err)
			return
		}
		s.Plan = &PlanStatus{ContactPreview: preview, Version: p.Version, Changes: p.Calls, Blockers: p.Blockers, Warnings: p.Warnings,
			Dir: filepath.Join(ws.ArtifactsDir(), p.Dir), NeedsMappingApproval: p.NeedsMappingApproval, LegacyMappingExport: p.LegacyMappingExport,
			UndecidedTeams: p.UndecidedTeams,
			UnusableRead:   s.stepFormats != "" && p.UnusableRead(s.stepFormats, s.contactStepFormats)}
		s.Plan.Accepted, s.Plan.Acceptance = p.AcceptedWarnings(ws), p.AcceptanceProblem(ws)
	}
	if r := st.Run; r != nil {
		s.Run = &RunStatus{PlanVersion: r.PlanVersion, State: RunState(r.State), Written: r.Written, Total: r.Total,
			Failed: r.Failed, Record: filepath.Join(ws.ArtifactsDir(), r.Record)}
	}
}

// toAccept is how many warnings of the plan have no reason yet.
func (p *PlanStatus) toAccept() int { return max(p.Warnings-p.Accepted, 0) }

// describeMenu turns the state into the lines above the menu and the action
// the cursor starts on: always the next step. A line's tone says what it is:
// something done, something to do next, or something that needs attention.
func describeMenu(s MenuState) (lines []tui.Line, selected string) {
	say := func(tone tui.Tone, text string, details ...string) {
		lines = append(lines, tui.Line{Text: text, Tone: tone})
		for _, d := range details {
			lines = append(lines, tui.Line{Text: d, Detail: true})
		}
	}
	switch {
	case len(s.Problem) > 0:
		say(tui.Bad, s.Problem[0], s.Problem[1:]...)
		return lines, "login"
	case !s.Exists:
		say(tui.Note, "Nothing set up yet: choose Login to start")
		return lines, "login"
	case s.Site == "":
		say(tui.Note, "Not logged in yet: choose Login to start")
		return lines, "login"
	}
	where := s.Site
	if s.OrgID != "" {
		where += ", organization " + s.OrgID
	}
	if s.CredentialsStored != nil && !*s.CredentialsStored {
		// Not "logged in" without the credentials; the cursor on Login says
		// what to do next.
		say(tui.Caution, "Site "+where)
		return lines, "login"
	}
	say(tui.Good, "Logged in to "+where)

	p, run := s.Plan, s.Run
	switch {
	case run != nil && run.State == RunRunning:
		say(tui.Note, fmt.Sprintf("Apply of plan v%d is running in another window: %d of %d written", run.PlanVersion, run.Written, run.Total),
			"Choose Pause to stop it after its current write")
		return lines, "pause"
	case run != nil && (run.State == RunPaused || run.State == RunInterrupted):
		say(tui.Caution, fmt.Sprintf("Apply of plan v%d was %s after %d of %d writes", run.PlanVersion, run.State, run.Written, run.Total),
			"Choose Resume to continue where it stopped")
		return lines, "resume"
	case p == nil:
		say(tui.Note, "Next: choose Plan to read PagerDuty and JSM")
		return lines, "plan"
	case p.ContactPreview && p.Blockers > 0:
		say(tui.Note, fmt.Sprintf("Read-only contact preview v%d", p.Version),
			fmt.Sprintf("Choose Review to read what is missing, then refresh it with '%s'", s.command("plan --contacts")))
		return lines, "review"
	case p.ContactPreview:
		say(tui.Note, fmt.Sprintf("Read-only contact preview v%d", p.Version), "Choose Review to read its contact and notification rule proposals")
		return lines, "review"
	case p.Blockers > 0:
		say(tui.Bad, fmt.Sprintf("Plan v%d has %s to fix first", p.Version, count(p.Blockers, "blocker")),
			"Choose Review to read what to fix, then Plan again")
		return lines, "plan"
	case run != nil && run.State == RunCompleted && run.PlanVersion == p.Version:
		tone := tui.Good
		if run.Failed > 0 {
			tone = tui.Caution
		}
		say(tone, fmt.Sprintf("Plan v%d applied: %d written, %d failed", p.Version, run.Written-run.Failed, run.Failed),
			"See "+displayPath(run.Record))
		return lines, "plan"
	case p.UnusableRead:
		say(tui.Note, fmt.Sprintf("Plan v%d was made by another version of jsm-ops-migrator, and this one cannot apply it", p.Version),
			"Choose Plan to read again and build a new plan")
		return lines, "plan"
	case p.LegacyMappingExport:
		say(tui.Note, "Choose Plan to refresh the review files for this workspace.")
		return lines, "plan"
	case p.UndecidedTeams > 0:
		// Before the user mappings: a choice takes a new plan, whose user
		// mappings are approved anew.
		// What a plan with warnings needs first, and this one has a warning
		// for each team it leaves out.
		without := "Apply"
		if p.NeedsMappingApproval || p.toAccept() > 0 || p.Acceptance != "" {
			without = "Review"
		}
		say(tui.Note, fmt.Sprintf("Plan v%d leaves out %s until you choose an Atlassian team", p.Version, teamsWaiting(p.UndecidedTeams)),
			"Choose Teams to pick one for each: saving builds the plan again",
			"Or choose "+without+" to go on without them")
		return lines, "teams"
	case p.NeedsMappingApproval:
		say(tui.Note, fmt.Sprintf("Plan v%d needs mapping approval", p.Version), "Choose Review to decide the user mappings")
		return lines, "review"
	case p.toAccept() > 0:
		say(tui.Note, fmt.Sprintf("Plan v%d is ready: %s, %s to accept", p.Version, count(p.Changes, "change"), count(p.toAccept(), "warning")),
			"Choose Review to read it and accept "+its(p.toAccept(), "warning")+", then Apply")
		return lines, "review"
	case p.Acceptance != "":
		// Apply would stop at the file before its question. The review
		// writes it anew, which a new plan would need new decisions for.
		say(tui.Caution, fmt.Sprintf("Plan v%d is ready: %s, but %s", p.Version, count(p.Changes, "change"), acceptanceWords[p.Acceptance]),
			"Choose Review to write the file anew, then Apply")
		return lines, "review"
	default:
		say(tui.Note, fmt.Sprintf("Plan v%d is ready: %s", p.Version, count(p.Changes, "change")),
			"Choose Apply to run it, or Review to read it first")
		return lines, "apply"
	}
}

// acceptanceWords say what is wrong with a plan's acceptance file.
var acceptanceWords = map[string]string{
	engine.AcceptanceMissing: "its acceptance file is missing",
	engine.AcceptanceRefused: "apply would refuse its acceptance file",
}

// its is "its warning" or "its warnings".
func its(n int, noun string) string {
	if n == 1 {
		return "its " + noun
	}
	return "its " + noun + "s"
}

// nextStep is the command to run next in a workspace in state s, and the
// hint that says so, in the words the menu has for the same state. It
// names commands, never files: the review shows what the files hold. Both are
// empty where there is nothing to run next: before a login, which the
// commands ask for themselves, while a run is going on in another window,
// and after an apply that finished.
func nextStep(s MenuState) (command, hint string) {
	run := func(args string) string { return "run '" + s.command(args) + "'" }
	if len(s.Problem) > 0 || !s.Exists || s.Site == "" || (s.CredentialsStored != nil && !*s.CredentialsStored) {
		return "", ""
	}
	switch p, r := s.Plan, s.Run; {
	case r != nil && r.State == RunRunning:
		return "", ""
	case r != nil && (r.State == RunPaused || r.State == RunInterrupted):
		return "resume", run("resume") + " to continue where it stopped"
	case p == nil:
		return "plan", run("plan") + " to read PagerDuty and JSM"
	case p.ContactPreview && p.Blockers > 0:
		return "review", run("review") + fmt.Sprintf(" to read what is missing, then refresh the preview with '%s'", s.command("plan --contacts"))
	case p.ContactPreview:
		return "review", run("review") + " to read the contact and notification rule proposals"
	case p.Blockers > 0:
		return "plan", fmt.Sprintf("fix what '%s' shows, then ", s.command("review")) + run("plan") + " again"
	case r != nil && r.State == RunCompleted && r.PlanVersion == p.Version:
		return "", ""
	case p.UnusableRead:
		return "plan", run("plan") + fmt.Sprintf(" to build a new plan: plan v%d was made by another version of jsm-ops-migrator", p.Version)
	case p.LegacyMappingExport:
		return "plan", run("plan") + " to refresh the review files for this workspace"
	case p.UndecidedTeams > 0:
		without := *p
		without.UndecidedTeams = 0
		s.Plan = &without
		_, otherwise := nextStep(s)
		return "review-teams", fmt.Sprintf("%s to choose the Atlassian team for %s. To go on without them, %s",
			run("plan review-teams"), teamsWaiting(p.UndecidedTeams), otherwise)
	case p.NeedsMappingApproval:
		return "review", run("review") + " to decide the user mappings"
	case p.toAccept() > 0:
		// Apply is the step, and asks for the reasons itself: the hint
		// says where they are given before it, and is left out after an
		// apply the operator answered no to.
		return "apply", run("review") + fmt.Sprintf(" to accept the %s of plan v%d, then ", count(p.toAccept(), "warning"), p.Version) + run("apply")
	case p.Acceptance != "":
		return "apply", run("review") + fmt.Sprintf(" to write the acceptance file of plan v%d anew, then ", p.Version) + run("apply")
	default:
		return "apply", run("apply") + fmt.Sprintf(" to apply plan v%d", p.Version)
	}
}

// teamsWaiting names the teams a plan leaves out until the operator chooses.
func teamsWaiting(n int) string {
	if n == 1 {
		return "1 PagerDuty team whose name is taken"
	}
	return fmt.Sprintf("%d PagerDuty teams whose names are taken", n)
}

// hintNext ends a command that a person ran on its own, and that worked,
// with the next step, as the menu would show it. A command that failed says
// what to do in its error, and a script knows its next step. A hint to run
// the same command again would say nothing new, so it is left out: that is
// what an apply gets that the operator answered no to.
func (r *runner) hintNext(ctx context.Context) {
	if r.ran == "" || r.ownNext || !r.interactive() || r.global.output != string(OutputText) {
		return
	}
	s := r.menuState(ctx)
	command, hint := nextStep(s)
	if command == r.ran && s.Plan != nil && s.Plan.UndecidedTeams > 0 {
		// The operator has just left these teams undecided, so what comes
		// next is the step without them.
		without := *s.Plan
		without.UndecidedTeams = 0
		s.Plan = &without
		command, hint = nextStep(s)
	}
	// The operator who just left the review knows it is there, whichever
	// command showed it.
	if hint == "" || command == r.ran || (command == specReview.name && r.reviewed) {
		return
	}
	// The hint is about the plan that was shown last. A review of another
	// version said what to run for the one it showed, and a hint about the
	// other plan under it would read as if it were about that one.
	if r.ran == specReview.name && r.review.Version != 0 && s.Plan != nil && s.Plan.Version != r.review.Version {
		return
	}
	// pause names the command that goes on with a run it found, so a hint to
	// run that command would say it a second time. Where it found no such
	// run its lines name no command, and the hint is all that says what is
	// next.
	if r.ran == specPause.name && namesAll(r.summary, suggested(hint, s.Workspace)) {
		return
	}
	look := tui.NewTheme(r.rich(), r.color())
	_, _ = fmt.Fprintf(r.stdout, "\n%s\n", hintLine(look, hint, s.Workspace, tui.NewScreen(r.stdout, look).Width()))
}

// namesAll reports whether lines name every one of commands, and there is
// one at least.
func namesAll(lines, commands []string) bool {
	text := strings.Join(lines, "\n")
	for _, c := range commands {
		if !strings.Contains(text, c) {
			return false
		}
	}
	return len(commands) > 0
}

// hintLine is hint as a terminal of width columns shows it. A hint that fits
// on one line is that line. One that does not has each command it names on
// a line of its own, which the terminal wraps and the CLI never breaks: the
// operator pastes it. workspace is the folder the commands name, if any.
func hintLine(look tui.Theme, hint, workspace string, width int) string {
	text := "Next: " + hint
	return tui.Marked(look.Mark(tui.Note, tui.MarkNext), text, width, suggested(text, workspace)...)
}

func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// displayPath shows a path as absolute and clean, with the home directory
// shortened to ~.
func displayPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if rel, err := filepath.Rel(home, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.Join("~", rel)
	}
	return path
}
