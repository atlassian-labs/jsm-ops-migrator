package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// Exit codes. messages holds them all, with the functions that give an error
// the codes for Blocked, Awaiting input, Validation failed and Partially
// complete; these are the ones the command layer sets itself.
const (
	ExitOK    = messages.ExitOK
	ExitError = messages.ExitError
	ExitUsage = messages.ExitUsage
	// ExitAwaitingInput means a credential or an answer is missing: the
	// command did what it could without it, and runs fully once it is given.
	ExitAwaitingInput = messages.ExitAwaitingInput
)

// ErrNotImplemented is returned by command bodies that later tasks replace.
var ErrNotImplemented = errors.New("not implemented yet")

func awaitingInput(err error) error { return messages.AwaitingInput(err) }

// Options are the seams cmd/jsm-ops-migrator wires and tests replace.
type Options struct {
	// Keychain is the OS keychain, which holds each workspace's key and
	// credentials. main passes credentials.OSKeychain; nil means there is
	// none, as on a machine without a Secret Service.
	Keychain credentials.Keychain
	// NewKeyProvider overrides how state.db's data key is protected. Without
	// it, a workspace uses the provider recorded in state.db, and a new one
	// uses the keychain when it works and otherwise a passphrase.
	NewKeyProvider func(ctx context.Context, env *Env) (store.KeyProvider, error)
	// NewClients builds the API clients the checks use from the credentials
	// being checked. Nil means preflight.Placeholders.
	NewClients func(env *Env, creds credentials.Set) (preflight.Clients, error)
	// NewSteps builds the steps plan and apply run, with the credentials the
	// pre-flight checks passed. Nil means engine.Placeholders.
	NewSteps func(env *Env, creds credentials.Set) ([]engine.Step, error)
	// StepFormats names the steps NewSteps builds and the format each reads
	// in, as engine.ReadFormats gives them. The menu's status has no
	// credentials to build the steps with, and still has to say when the
	// latest plan was built from a read they cannot use. Empty means the
	// status does not look.
	StepFormats string
	// ContactStepFormats identifies the reader used by the contact executor.
	ContactStepFormats string
	// NewContactPlan builds the contact step from mappings saved by an identity run.
	NewContactPlan func(context.Context, *Env, credentials.Set, *store.Store, PlanFlags) (engine.Step, error)
	// RenderError prints an error that stopped a command. The default writes
	// "Error: " and what each layer of the error says, a line each, to
	// stderr, so stdout carries only what a command renders. look is how
	// stderr is dressed: with a mark and color when it is a terminal.
	RenderError func(stdout, stderr io.Writer, look tui.Theme, jsonOutput bool, err error)
	// Interrupts delivers Ctrl+C. main passes os.Interrupt; nil disables it.
	Interrupts <-chan os.Signal
	// ForceExit ends the process. It runs on the Ctrl+C that comes after the
	// context was canceled, so a command that does not stop can always be
	// left. main passes a function that exits with code 130.
	ForceExit func()
	// DescribeWorkspace adds what the Run engine knows to the menu's status:
	// the latest plan and apply. Nil means the engine's status read, which
	// needs neither the data key nor the lock.
	DescribeWorkspace func(ctx context.Context, ws *store.Workspace, cfg Config, s *MenuState)
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Execute runs the CLI with args (without the program name) and returns the
// process exit code.
func Execute(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, opts Options) int {
	return execute(ctx, args, stdin, stdout, stderr, opts, defaultBodies())
}

// hooks are the seams tests replace: whether a stream is a terminal, the
// interactive menu and prompts, which need one, and whether the accessible
// mode is on.
type hooks struct {
	isTerminal func(any) bool
	menu       func(ctx context.Context, in io.Reader, out io.Writer, color bool, title string, status []tui.Line, items []tui.MenuItem, selected string) (string, error)
	accessible func() bool
	ask        func(ctx context.Context, in io.Reader, out io.Writer, color bool, heading string, qs []tui.Question) ([]string, error)
	choose     func(ctx context.Context, in io.Reader, out io.Writer, color bool, title, description string, options []tui.Option, selected string) (string, error)
	reviewPlan func(ctx context.Context, in io.Reader, out io.Writer, color bool, r tui.PlanReview) (tui.PlanOutcome, error)
	review     func(ctx context.Context, in io.Reader, out io.Writer, color bool, r tui.Review) ([]tui.ReviewChoice, bool, error)
}

// linesOnly is tui.LinesOnly as a command sees it, through the seam tests
// have for the accessible mode: true in that mode and on a terminal that
// knows no escape sequences.
func (h hooks) linesOnly() bool { return h.accessible() || tui.DumbTerminal() }

func defaultHooks() hooks {
	return hooks{isTerminal: isTerminal, menu: tui.Menu, accessible: tui.Accessible, ask: tui.Ask, choose: tui.Choose, reviewPlan: tui.ReviewPlan, review: tui.ReviewMappings}
}

func execute(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, opts Options, b bodies) int {
	return executeWith(ctx, args, stdin, stdout, stderr, opts, b, defaultHooks())
}

func executeWith(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, opts Options, b bodies, h hooks) int {
	if opts.RenderError == nil {
		opts.RenderError = renderError
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Keychain == nil {
		opts.Keychain = noKeychain{}
	}
	if opts.DescribeWorkspace == nil {
		opts.DescribeWorkspace = describeWorkspace
	}
	code, r := executeOnce(ctx, args, stdin, stdout, stderr, opts, b, h)
	// A command can end with what the operator asked for on the way out of
	// its screen, as the review ends with apply. That runs next, exactly as
	// if it had been typed with the same global flags.
	for len(r.next) > 0 && !r.wantMenu {
		code, r = executeOnce(ctx, append(slices.Clone(r.globals), r.next...), stdin, stdout, stderr, opts, b, h)
	}
	if !r.wantMenu {
		if code == ExitOK {
			r.hintNext(ctx)
		}
		return code
	}
	return runMenu(ctx, args, r, stdin, stdout, stderr, opts, b, h)
}

// executeOnce runs one command line. Each run has its own context and Ctrl+C
// handling, so stopping a command started from the menu does not end the
// session.
func executeOnce(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, opts Options, b bodies, h hooks) (int, *runner) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ir := newInterrupter(cancel, opts.ForceExit)
	if opts.Interrupts != nil {
		// The watcher runs until the command returns, not until its context
		// is canceled: the Ctrl+C after the cancel must still reach it.
		done := make(chan struct{})
		defer close(done)
		go ir.watch(done, opts.Interrupts)
	}

	r := &runner{opts: opts, bodies: b, hooks: h, stdin: stdin, stdout: stdout, stderr: stderr, interrupts: ir}
	root := r.newRootCommand()
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)

	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return ExitOK, r
	}
	if !r.started {
		// Anything that fails before a command body starts is a usage error:
		// an unknown command or flag, a bad flag value or an extra argument.
		r.failure = []string{credentials.RedactText(err.Error()), fmt.Sprintf("Run '%s --help' for usage.", cmd.CommandPath())}
		writeError(stderr, r.errorLook(), r.failure)
		return ExitUsage, r
	}
	r.failure, r.unfinished = errorLines(err), messages.IsUnfinished(err)
	if !r.rendered {
		opts.RenderError(stdout, stderr, r.errorLook(), r.global.output == string(OutputJSON), err)
	}
	return exitCode(err), r
}

// renderError prints the error that stopped a command: what each of its
// layers says, on a line of its own. A run that stopped before its end
// without a failure, paused or waiting, is not announced as an error: the
// operator asked for the pause, and the wait is what the run is for.
func renderError(_, stderr io.Writer, look tui.Theme, _ bool, err error) {
	if messages.IsUnfinished(err) {
		writeStop(stderr, look, errorLines(err))
		return
	}
	writeError(stderr, look, errorLines(err))
}

// writeStop prints the lines of a stop that is no failure. On a terminal
// the mark of something left to do comes first, as on the run's own line,
// and the lines after the first start under its words.
func writeStop(w io.Writer, look tui.Theme, lines []string) {
	head, margin := "", ""
	if look.Rich() {
		head, margin = look.Mark(tui.Caution, tui.MarkCaution)+" ", "  "
	}
	_, _ = io.WriteString(w, head+strings.Join(lines, "\n"+margin)+"\n")
}

// writeError prints the lines of an error after "Error:". On a terminal the
// mark of a failure comes first, in its color, and the lines after the
// first start under its words, so the error stands out from what the
// command printed before it.
func writeError(w io.Writer, look tui.Theme, lines []string) {
	head, margin := "Error:", ""
	if look.Rich() {
		head, margin = look.Mark(tui.Bad, tui.MarkBad)+" "+look.Paint(tui.Bad, head), "  "
	}
	_, _ = io.WriteString(w, head+" "+strings.Join(lines, "\n"+margin)+"\n")
}

// errorLines is err as the operator reads it: the words of each layer as a
// line (see messages.Layers), redacted.
func errorLines(err error) []string {
	whole := err.Error()
	// The redactor reads a text by what stands before and after each colon,
	// so it is given the text whole, as the layers built it: a line of it
	// read alone can look like a secret with its label, and a secret's label
	// and value can be two layers. A text that had something to hide stays
	// on one line; the lines of one that had not hold nothing more than it.
	if redacted := credentials.RedactText(whole); redacted != whole {
		return []string{redacted}
	}
	lines := messages.Layers(err)
	if len(lines) == 0 {
		return []string{whole}
	}
	for i, line := range lines {
		lines[i] = startUpper(line)
	}
	return lines
}

// startUpper starts a line with a capital when its first word is a plain
// one. A file name, a flag or a setting keeps its spelling, as plan.json,
// --site and pagerduty_region do.
func startUpper(s string) string {
	n := 0
	for n < len(s) && s[n] >= 'a' && s[n] <= 'z' {
		n++
	}
	if n == 0 || (n < len(s) && !strings.ContainsRune(" ,:;", rune(s[n]))) {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func exitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	if c, ok := messages.ExitCodeOf(err); ok && c != ExitOK {
		return c
	}
	// A failure never exits 0.
	return ExitError
}

// interrupter turns Ctrl+C into the steps apply and resume need: the first
// interrupt closes Env.Interrupted so the command can stop after its current
// write, and the second cancels the context, leaving the write in flight for
// resume to look up. Commands without a write to finish cancel at the first
// interrupt. Any interrupt after the cancel calls forceExit, because the
// handler took over Ctrl+C from the OS and must not leave the operator stuck.
type interrupter struct {
	cancel    context.CancelFunc
	forceExit func()
	mu        sync.Mutex
	count     int
	graceful  bool
	ch        chan struct{}
}

func newInterrupter(cancel context.CancelFunc, forceExit func()) *interrupter {
	return &interrupter{cancel: cancel, forceExit: forceExit, ch: make(chan struct{})}
}

func (i *interrupter) setGraceful(g bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.graceful = g
}

func (i *interrupter) interrupt() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.count++
	cancelAt := 1
	if i.graceful {
		cancelAt = 2
	}
	switch {
	case i.count == 1 && i.graceful:
		close(i.ch)
	case i.count == cancelAt:
		if i.count == 1 {
			close(i.ch)
		}
		i.cancel()
	case i.forceExit != nil:
		i.forceExit()
	}
}

func (i *interrupter) watch(done <-chan struct{}, sigs <-chan os.Signal) {
	for {
		select {
		case <-done:
			return
		case _, ok := <-sigs:
			if !ok {
				return
			}
			i.interrupt()
		}
	}
}

// runner holds one Execute call's state, so in-process tests never share a
// logger, a viper instance or flag values.
type runner struct {
	opts       Options
	bodies     bodies
	hooks      hooks
	stdin      io.Reader
	stdout     io.Writer
	stderr     io.Writer
	interrupts *interrupter
	started    bool
	ran        string // the command that ran, as its commandSpec names it
	ownNext    bool   // that command says its next step itself
	rendered   bool   // the wrapper already printed the command's error
	summary    []string
	failure    []string // the lines of the error that stopped the command
	unfinished bool     // that error is a stop without a failure; see messages.Unfinished

	// reviewed says the command showed the review of a plan, whatever its
	// name: the hint after it need not send the operator there.
	reviewed bool
	// next is the command line the command that ran asked to have run after
	// it, without the global flags, and globals are the global flags it ran
	// with, as a command line gives them.
	next, globals []string

	// wantMenu is set when jsm-ops-migrator runs without a command in a
	// terminal.
	wantMenu bool
	// flags are those of the command that ran, the root's for the menu:
	// what the workspace's status is read with.
	flags *pflag.FlagSet

	global globalFlags
	login  LoginFlags
	plan   PlanFlags
	review ReviewFlags
	apply  ApplyFlags
	pause  PauseFlags
	resume ResumeFlags
}

// commandSpec says how the wrapper prepares the workspace for a command.
type commandSpec struct {
	name     string
	create   bool // create the workspace when it is missing
	lock     bool // take the workspace lock for the whole command
	graceful bool // the first Ctrl+C asks the command to stop, the second cancels
	// absent, when set, is printed instead of an error when the workspace
	// does not exist, and the command succeeds without running.
	absent string
	// ownNext is set for a command that ends by saying what to run next
	// itself, where the workspace's state would name another step.
	ownNext bool
}

var (
	specLogin      = commandSpec{name: "login", create: true, lock: true}
	specLoginClear = commandSpec{name: "login", lock: true, absent: "No credentials are stored in %s."}
	specPlan       = commandSpec{name: "plan", create: true, lock: true}
	specApply      = commandSpec{name: "apply", lock: true, graceful: true}
	specPause      = commandSpec{name: "pause"} // never waits for a running apply's lock
	specResume     = commandSpec{name: "resume", lock: true, graceful: true}
)

// specReviewMappings holds the lock for as long as the admin reviews, so
// the plan under review stays the latest one.
var specReviewMappings = commandSpec{name: "review-mappings", lock: true}

// specReview holds the lock too: what the screen says of the plan, that it
// is the latest and what stands before apply, stays true while it is up.
var specReview = commandSpec{name: "review", lock: true}

// wrap prepares the workspace, logger, config and Env, then runs the body.
func (r *runner) wrap(spec commandSpec, body func(context.Context, *Env) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		r.started, r.ran, r.flags = true, spec.name, cmd.Flags()
		r.ownNext = spec.ownNext
		r.interrupts.setGraceful(spec.graceful)
		// The flags are the root's, set on this command's own copy of the
		// set: what marks one as given is on the flag, not on the set.
		cmd.InheritedFlags().VisitAll(func(f *pflag.Flag) {
			if f.Changed {
				r.globals = append(r.globals, "--"+f.Name+"="+f.Value.String())
			}
		})

		dir, err := r.workspaceDir()
		if err != nil {
			return err
		}
		ws, err := store.OpenWorkspace(dir, spec.create)
		if errors.Is(err, store.ErrWorkspaceNotFound) && spec.absent != "" {
			_, err := fmt.Fprintf(r.stdout, spec.absent+"\n", displayPath(dir))
			return err
		}
		if errors.Is(err, store.ErrWorkspaceNotFound) && !spec.create {
			return fmt.Errorf("%w; run '%s' first", err, r.command("login"))
		}
		if err != nil {
			return err
		}
		if spec.lock {
			if err := ws.Lock(); err != nil {
				return err
			}
			defer func() { _ = ws.Unlock() }()
		}

		// In a terminal the command writes through a screen, which keeps a
		// spinner or a bar on the bottom line and everything else above it.
		// Prompts still draw on the terminal itself.
		var scr *tui.Screen
		stdout, errOut := r.stdout, r.stderr
		if r.rich() {
			scr = tui.NewScreen(r.stdout, tui.NewTheme(true, r.color()))
			stdout, errOut = scr, scr.Above(r.stderr)
		}

		// Everything the command writes to stderr, its logs and its final
		// error included, is also saved in the log file.
		logFile := newLogFile(ws, spec.name, errOut, r.opts.Now())
		defer func() { _ = logFile.Close() }()
		stderr := io.MultiWriter(errOut, logFile)
		logger := newLogger(stderr, parseLevel(r.global.logLevel), r.global.output == string(OutputJSON))
		for _, p := range ws.Tightened() {
			logger.Warn("tightened permissions so only you can read this file", slog.String("path", p))
		}
		renderHere := func(err error) error {
			if err != nil {
				r.opts.RenderError(stdout, stderr, r.errorLook(), r.global.output == string(OutputJSON), err)
				r.rendered = true
			}
			return err
		}

		cfg, err := loadConfig(ws, cmd.Flags())
		if err != nil {
			return renderHere(err)
		}
		// Prompts can contain operator input. Keep them off JSON stdout and out of the workspace log.
		promptOut := r.stdout
		if r.global.output == string(OutputJSON) {
			promptOut = r.stderr
		}
		env := &Env{
			promptOut:        promptOut,
			Command:          spec.name,
			Workspace:        ws,
			Config:           cfg,
			Logger:           logger,
			Interactive:      r.interactive(),
			Output:           OutputFormat(r.global.output),
			Color:            r.color(),
			Stdin:            r.stdin,
			Stdout:           stdout,
			Stderr:           stderr,
			screen:           scr,
			linesOnly:        r.interactive() && r.hooks.linesOnly(),
			Interrupted:      r.interrupts.ch,
			RequestInterrupt: r.interrupts.interrupt,
			Now:              r.opts.Now,
			given:            givenSettings(cmd.Flags()),
			flagged:          flaggedSettings(cmd.Flags()),
			flagWorkspace:    r.flagWorkspace(),
			keychain:         r.opts.Keychain,
			newKeyProvider:   r.opts.NewKeyProvider,
			newClients:       r.opts.NewClients,
			newSteps:         r.opts.NewSteps,
			newContactPlan:   r.opts.NewContactPlan,
			readFormats:      []string{r.opts.StepFormats, r.opts.ContactStepFormats},
			ask:              r.hooks.ask,
			choose:           r.hooks.choose,
			reviewPlan:       r.hooks.reviewPlan,
			review:           r.hooks.review,
			setSummary:       func(lines []string) { r.summary = lines },
			setNext:          func(args []string) { r.next = args },
			setReviewed:      func() { r.reviewed = true },
		}
		return renderHere(body(cmd.Context(), env))
	}
}

// interactive is false with --non-interactive, or when stdin or stdout is not
// a terminal.
func (r *runner) interactive() bool {
	return !r.global.nonInteractive && r.hooks.isTerminal(r.stdin) && r.hooks.isTerminal(r.stdout)
}

// color is false with --no-color, with NO_COLOR set in the environment as
// https://no-color.org asks, with --output json, when stdout is not a
// terminal, or when it is one that knows no escape sequences: bold and
// color are escape sequences too.
func (r *runner) color() bool {
	return !r.global.noColor && os.Getenv("NO_COLOR") == "" && !tui.DumbTerminal() &&
		r.global.output != string(OutputJSON) && r.hooks.isTerminal(r.stdout)
}

// rich is true when the output is for a person at a terminal that can take
// marks, wrapped columns and lines redrawn in place. A script, a pipe, JSON
// output, the accessible mode and a terminal that knows no escape sequences
// get the plain lines, which never change with the terminal.
func (r *runner) rich() bool {
	return r.interactive() && r.global.output == string(OutputText) && !r.hooks.linesOnly()
}

// errorLook is how an error is dressed: as the command's output is, when
// standard error is a terminal too. One sent to a file gets the words alone.
func (r *runner) errorLook() tui.Theme {
	return tui.NewTheme(r.rich() && r.hooks.isTerminal(r.stderr), r.color())
}

// workspaceDir is --workspace, then JSM_OPS_MIGRATOR_WORKSPACE, then
// ~/jsm-ops-migrator: one visible folder per user, so customers never have to
// choose one and the review files are easy to find. SEs who run several
// migrations give each its own --workspace.
func (r *runner) workspaceDir() (string, error) {
	if r.global.workspace != "" {
		return r.global.workspace, nil
	}
	if v := os.Getenv(envPrefix + "_WORKSPACE"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot find your home folder for ~/jsm-ops-migrator (use --workspace): %w", err)
	}
	return filepath.Join(home, DefaultWorkspaceName), nil
}

// DefaultWorkspaceName is the folder in the home directory that holds the
// workspace when none is given.
const DefaultWorkspaceName = "jsm-ops-migrator"
