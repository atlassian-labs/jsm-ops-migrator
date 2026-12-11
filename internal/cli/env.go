package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/mattn/go-isatty"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// OutputFormat is the --output value.
type OutputFormat string

const (
	OutputText OutputFormat = "text"
	OutputJSON OutputFormat = "json"
)

// Env is what a command body gets: the opened and, for most commands, locked
// workspace, the resolved config, a redacting logger and the terminal facts.
type Env struct {
	Command   string
	Workspace *store.Workspace
	Config    Config
	Logger    *slog.Logger

	// Interactive is false with --non-interactive, or when stdin or stdout is
	// not a terminal.
	Interactive bool
	Output      OutputFormat
	// Color is false with --no-color, with --output json, or when stdout is
	// not a terminal.
	Color bool

	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	// Interrupted is closed at the first Ctrl+C. apply and resume stop after
	// their current write; the second Ctrl+C cancels the context.
	Interrupted <-chan struct{}
	// RequestInterrupt does what a Ctrl+C signal does. A terminal UI in raw
	// mode, which receives Ctrl+C as a key, calls it.
	RequestInterrupt func()
	// Now is the clock.
	Now func() time.Time
	// ServicesNotInPlan is the site's answer to this command's pre-flight
	// check that its plan has no services. apply notes it before it builds
	// the steps, so the services step can refuse a call without asking the
	// site itself. resume does not: its run has started and has to end. It
	// is no setting: nobody states it, and it is never saved.
	ServicesNotInPlan bool

	// given are the settings set for this run with a flag or an environment
	// variable.
	given map[string]bool
	// flagged are those of them that a flag of this run sets.
	flagged map[string]bool
	// flagWorkspace is the folder --workspace named, absolute, and "" without
	// the flag: what a command the operator is told to run next repeats.
	flagWorkspace string

	keychain       credentials.Keychain
	newKeyProvider func(context.Context, *Env) (store.KeyProvider, error)
	newClients     func(*Env, credentials.Set) (preflight.Clients, error)
	newSteps       func(*Env, credentials.Set) ([]engine.Step, error)
	newContactPlan func(context.Context, *Env, credentials.Set, *store.Store, PlanFlags) (engine.Step, error)
	// readFormats are the formats this build's steps read in, the
	// migration's and the contacts': what tells, without building a step,
	// whether they can run a plan made from an earlier read.
	readFormats []string
	promptOut   io.Writer
	// screen is Stdout when the command draws for a person at a terminal,
	// and nil everywhere else.
	screen *tui.Screen
	// linesOnly is true on a terminal that gets numbered questions and no
	// screen. It keeps its line editing, so Ctrl+C is never a key there.
	linesOnly  bool
	ask        func(ctx context.Context, in io.Reader, out io.Writer, color bool, heading string, qs []tui.Question) ([]string, error)
	choose     func(ctx context.Context, in io.Reader, out io.Writer, color bool, title, description string, options []tui.Option, selected string) (string, error)
	reviewPlan func(ctx context.Context, in io.Reader, out io.Writer, color bool, r tui.PlanReview) (tui.PlanOutcome, error)
	review     func(ctx context.Context, in io.Reader, out io.Writer, color bool, r tui.Review) ([]tui.ReviewChoice, bool, error)
	setSummary func([]string)
	setNext    func([]string)
	// setReviewed tells the runner the command showed the review.
	setReviewed func()

	keyOnce      sync.Once
	key          store.KeyProvider
	keyErr       error
	passPrompted bool // the passphrase came from a prompt, so a wrong one can be asked again
}

// maxPassphraseTries is how often an interactive command asks again after a
// wrong passphrase.
const maxPassphraseTries = 3

// OpenStore opens state.db with the workspace's key provider. The provider is
// built once per command, so a passphrase is asked for only once.
func (e *Env) OpenStore(ctx context.Context, mode store.OpenMode) (*store.Store, error) {
	e.keyOnce.Do(func() {
		if e.newKeyProvider != nil {
			e.key, e.keyErr = e.newKeyProvider(ctx, e)
			return
		}
		e.key, e.keyErr = e.defaultKeyProvider(ctx)
	})
	if e.keyErr != nil {
		return nil, e.keyErr
	}
	for try := 1; ; try++ {
		st, err := store.Open(ctx, e.Workspace, e.key, mode)
		// The passphrase provider forgets a wrong passphrase, so opening
		// again asks for it again.
		if errors.Is(err, credentials.ErrWrongPassphrase) && e.passphrasePrompted() && try < maxPassphraseTries {
			_, _ = io.WriteString(e.Stderr, "The passphrase is wrong. Try again.\n")
			continue
		}
		return st, err
	}
}

// Ask shows questions in the terminal. Callers check Interactive first.
func (e *Env) Ask(ctx context.Context, heading string, qs []tui.Question) ([]string, error) {
	if !e.Interactive || e.ask == nil {
		return nil, errors.New("cannot ask: not running in a terminal")
	}
	return e.ask(ctx, e.Stdin, e.promptOut, e.Color, heading, qs)
}

// A line-only terminal delivers Ctrl+C as an interrupt. Apply and resume
// keep their main context alive at the first one to finish in-flight writes,
// but a question waiting for input can stop immediately.
func (e *Env) promptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	asking, cancel := context.WithCancel(ctx)
	if e.linesOnly && e.Interrupted != nil {
		go func() {
			select {
			case <-e.Interrupted:
				cancel()
			case <-asking.Done():
			}
		}()
	}
	return asking, cancel
}

func (e *Env) askWarningNotes(ctx context.Context, heading string, qs []tui.Question) ([]string, error) {
	if !e.linesOnly {
		return e.Ask(ctx, heading, qs)
	}
	ctx, cancel := e.promptContext(ctx)
	defer cancel()
	return tui.ReadWarningNotes(ctx, e.Stdin, e.promptOut, heading, qs)
}

// Choose asks for one of the options in the terminal. Callers check
// Interactive first.
func (e *Env) Choose(ctx context.Context, title, description string, options []tui.Option, selected string) (string, error) {
	if !e.Interactive || e.choose == nil {
		return "", errors.New("cannot ask: not running in a terminal")
	}
	ctx, cancel := e.promptContext(ctx)
	defer cancel()
	return e.choose(ctx, e.Stdin, e.promptOut, e.Color, title, description, options, selected)
}

// ReviewPlan shows a plan version in the terminal until the operator
// leaves, and returns what the operator asked for on the way out. Callers
// check Interactive first. What the command writes while
// the screen is up, as a save from it can, waits until it is gone: a line
// written in the middle of a full screen would stay there.
func (e *Env) ReviewPlan(ctx context.Context, r tui.PlanReview) (tui.PlanOutcome, error) {
	if !e.Interactive || e.reviewPlan == nil {
		return tui.PlanOutcome{}, errors.New("cannot review: not running in a terminal")
	}
	if !e.linesOnly {
		defer e.screen.Cover()()
	}
	if e.setReviewed != nil {
		e.setReviewed()
	}
	return e.reviewPlan(ctx, e.Stdin, e.promptOut, e.Color, r)
}

// Review opens a list of decisions in the terminal, which is how the teams
// of a plan are chosen, and returns the choices the operator saved, or false
// when the operator left without saving. Callers check Interactive first.
// It covers the screen as ReviewPlan does.
func (e *Env) Review(ctx context.Context, r tui.Review) ([]tui.ReviewChoice, bool, error) {
	if !e.Interactive || e.review == nil {
		return nil, false, errors.New("cannot review: not running in a terminal")
	}
	if !e.linesOnly {
		defer e.screen.Cover()()
	}
	return e.review(ctx, e.Stdin, e.promptOut, e.Color, r)
}

// runNext has a command run once this one has ended, as if the operator
// had typed it with the same global flags: what was asked for on the way
// out of a screen. args are the command and its own flags.
func (e *Env) runNext(args ...string) {
	if e.setNext != nil {
		e.setNext(args)
	}
}

// Clients builds the API clients for the given credentials.
func (e *Env) Clients(creds credentials.Set) (preflight.Clients, error) {
	if e.newClients == nil {
		return preflight.Placeholders(), nil
	}
	return e.newClients(e, creds)
}

// Steps builds the steps plan and apply run.
func (e *Env) Steps(creds credentials.Set) ([]engine.Step, error) {
	if e.newSteps == nil {
		return engine.Placeholders(), nil
	}
	if err := e.normalizeAPIConfig(); err != nil {
		return nil, err
	}
	return e.newSteps(e, creds)
}

// Step clients use the normalized site and PagerDuty region.
func (e *Env) normalizeAPIConfig() error {
	site, err := normalizeSite(e.Config.Site)
	if err != nil {
		return err
	}
	region, err := pagerDutyRegion(e.Config.PagerDutyRegion)
	if err != nil {
		return err
	}
	e.Config.Site, e.Config.PagerDutyRegion = site, region
	return nil
}

func (e *Env) stepsFor(ctx context.Context, creds credentials.Set, st *store.Store, f PlanFlags) ([]engine.Step, error) {
	if f.contactDomainFlag() == "" {
		return e.Steps(creds)
	}
	if e.newContactPlan == nil {
		return nil, errors.New("contact planning is unavailable in this build")
	}
	if err := e.normalizeAPIConfig(); err != nil {
		return nil, err
	}
	step, err := e.newContactPlan(ctx, e, creds, st, f)
	if err != nil {
		return nil, err
	}
	return []engine.Step{step}, nil
}

// isTerminal checks the file behind a stream. A stream without one, such as a
// test buffer, is not a terminal; the menu's capturing tee keeps the file of
// the terminal it writes to.
func isTerminal(x any) bool {
	f, ok := x.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

// theme is how the command's text is dressed: with marks and color on a
// screen, and as plain words everywhere else.
func (e *Env) theme() tui.Theme { return e.screen.Theme() }

// width is how many columns the terminal has, or 0 when the output is not
// one or it does not say, which leaves every line unwrapped.
func (e *Env) width() int { return e.screen.Width() }

// wrapped is s with its lines broken between words at the width of the
// screen, and s as it is everywhere else. A command s tells the operator to
// run is not broken.
func (e *Env) wrapped(s string) string { return tui.Wrap(s, e.width(), e.suggested(s)...) }

// marked is line with its mark before it on a screen, wrapped at the
// screen's width as wrapped wraps, and line alone everywhere else.
func (e *Env) marked(tone tui.Tone, mark, line string) string {
	return tui.Marked(e.theme().Mark(tone, mark), line, e.width(), e.suggested(line)...)
}

// activity shows, on a screen, that work without a count to follow is under
// way. Everywhere else it shows nothing, and the result that follows is all
// the output there is.
func (e *Env) activity(label string) *tui.Activity { return e.screen.Activity(label) }

// summarize gives the menu a short result to show instead of the command's
// output, which was written for a terminal of its own. A command calls it
// once it has nothing left that could fail.
func (e *Env) summarize(lines []string) {
	if e.setSummary != nil {
		e.setSummary(lines)
	}
}
