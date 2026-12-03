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
	{Key: "review", Label: "Review", Description: "go through the plan's user mappings and approve them"},
	{Key: "apply", Label: "Apply", Description: "write the confirmed plan to JSM Operations"},
	{Key: "resume", Label: "Resume", Description: "continue an apply that was paused or interrupted"},
	{Key: "pause", Label: "Pause", Description: "stop an apply running in another window after its current write"},
	{Key: "login", Label: "Login", Description: "store or change the credentials, site and organization"},
}

// menuCommands are the command lines of the actions that are not a command
// of their own name.
var menuCommands = map[string][]string{"review": {"plan", "review-mappings"}}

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
	Dir                                       string // its review files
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
			UnusableRead: s.stepFormats != "" && p.UnusableRead(s.stepFormats, s.contactStepFormats)}
	}
	if r := st.Run; r != nil {
		s.Run = &RunStatus{PlanVersion: r.PlanVersion, State: RunState(r.State), Written: r.Written, Total: r.Total,
			Failed: r.Failed, Record: filepath.Join(ws.ArtifactsDir(), r.Record)}
	}
}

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
	case p.ContactPreview:
		say(tui.Note, fmt.Sprintf("Read-only contact preview v%d", p.Version), previewHint(s, p))
		return lines, "plan"
	case p.Blockers > 0:
		say(tui.Bad, fmt.Sprintf("Plan v%d has %s to fix first", p.Version, count(p.Blockers, "blocker")),
			"See "+displayPath(filepath.Join(p.Dir, "risk-queue.md"))+", then choose Plan again")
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
	case p.NeedsMappingApproval:
		say(tui.Note, fmt.Sprintf("Plan v%d needs mapping approval", p.Version),
			"Choose Review to go through the user mappings here",
			fmt.Sprintf("Or edit %s, quit the menu and run '%s'",
				displayPath(filepath.Join(p.Dir, "mapping.csv")), s.command("plan approve-mappings")))
		return lines, "review"
	default:
		say(tui.Note, fmt.Sprintf("Plan v%d is ready: %s, %s to accept", p.Version, count(p.Changes, "change"), count(p.Warnings, "warning")),
			"Review "+displayPath(filepath.Join(p.Dir, "plan.md"))+", then choose Apply")
		return lines, "apply"
	}
}

func previewHint(s MenuState, p *PlanStatus) string {
	if p.Blockers > 0 {
		return fmt.Sprintf("Review %s and refresh the preview with '%s'", displayPath(filepath.Join(p.Dir, "risk-queue.md")), s.command("plan --contacts"))
	}
	return "Review " + displayPath(filepath.Join(p.Dir, "plan.md")) + " for contact and notification rule proposals"
}

// nextStep is the command to run next in a workspace in state s, and the
// hint that says so, in the words the menu has for the same state. Both are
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
	case p.ContactPreview:
		return "contacts", previewHint(s, p)
	case p.Blockers > 0:
		return "plan", "fix what " + displayPath(filepath.Join(p.Dir, "risk-queue.md")) + " lists, then " + run("plan") + " again"
	case r != nil && r.State == RunCompleted && r.PlanVersion == p.Version:
		return "", ""
	case p.UnusableRead:
		return "plan", run("plan") + fmt.Sprintf(" to build a new plan: plan v%d was made by another version of jsm-ops-migrator", p.Version)
	case p.LegacyMappingExport:
		return "plan", run("plan") + " to refresh the review files for this workspace"
	case p.NeedsMappingApproval:
		return "review-mappings", fmt.Sprintf("%s to review the user mappings here, or edit %s and run '%s'",
			run("plan review-mappings"), displayPath(filepath.Join(p.Dir, "mapping.csv")), s.command("plan approve-mappings"))
	default:
		return "apply", "review " + displayPath(filepath.Join(p.Dir, "plan.md")) + ", then " + run("apply")
	}
}

// hintNext ends a command that a person ran on its own, and that worked,
// with the next step, as the menu would show it. A command that failed says
// what to do in its error, and a script knows its next step. A hint to run
// the same command again would say nothing new, so it is left out: that is
// what an apply gets that the operator answered no to.
func (r *runner) hintNext(ctx context.Context) {
	if r.ran == "" || !r.interactive() || r.global.output != string(OutputText) {
		return
	}
	s := r.menuState(ctx)
	command, hint := nextStep(s)
	if hint == "" || command == r.ran {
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
