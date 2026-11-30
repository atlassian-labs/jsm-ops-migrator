package cli

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// On a screen a run never stands still: the first step's bar is there before
// its first item has a result, and between the last item of a step and the
// first of the next a spinner turns. What stays on the screen is a line per
// step and the messages of the items that did not end done.
func TestARunNeverStandsStillOnAScreen(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	var out bytes.Buffer
	scr := tui.NewScreen(&out, tui.NewTheme(true, false))
	env := &Env{Interactive: true, Output: OutputText, Stdout: scr, screen: scr, Logger: slog.New(slog.DiscardHandler)}
	e := &engine.Engine{}
	v := startRunView(env, e)
	v.begin(review.Plan{Items: []review.Item{{Key: "users/U1"}, {Key: "teams/T1"}, {Key: "teams/T2"}}}, false)
	take := func(key, step string, taken, total, notDone int, state review.EntryState, msgs ...messages.Message) {
		e.Progress(engine.Progress{Step: step, Taken: taken, Total: total, NotDone: notDone,
			Entry: review.Entry{Key: key, State: state, Messages: msgs}})
	}
	take("users/U1", "users", 1, 1, 0, review.Done)
	take("teams/T1", "teams", 1, 2, 1, review.Failed, messages.Message{Class: messages.Warning, Item: "teams/T1", Code: "call_failed", Text: "The create call failed."})
	take("teams/T2", "teams", 2, 2, 1, review.Done)
	v.close()
	v.close()

	const next = "Starting the next step"
	got := tui.LastLines(out.String(), 10)
	want := []string{
		"✓ users                     " + strings.Repeat("█", 36) + " 100%  1/1",
		"  warning  teams/T1/call_failed  The create call failed.",
		"! teams                     " + strings.Repeat("█", 22) + " 100%  2/2  1 needs attention",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("screen:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	empty, spinner, teams := strings.Index(out.String(), "   0%  0/1"), strings.Index(out.String(), next), strings.Index(out.String(), " teams ")
	if empty < 0 || spinner < empty || teams < spinner {
		t.Errorf("no empty bar at the start, or no spinner between the steps:\n%q", out.String())
	}
	// No spinner after the last item: the run's result follows at once.
	if rest := out.String()[strings.LastIndex(out.String(), " teams "):]; strings.Contains(rest, next) {
		t.Errorf("a spinner after the last item:\n%q", rest)
	}
}

// A resumed run starts with a spinner, which gives way to the bar of the
// first item it takes. Where there is no screen, nothing is drawn before
// that item.
func TestAResumedRunStartsWithASpinner(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	plan := review.Plan{Items: []review.Item{{Key: "teams/T1"}, {Key: "teams/T2"}}}
	var out bytes.Buffer
	scr := tui.NewScreen(&out, tui.NewTheme(true, false))
	e := &engine.Engine{}
	v := startRunView(&Env{Interactive: true, Output: OutputText, Stdout: scr, screen: scr, Logger: slog.New(slog.DiscardHandler)}, e)
	v.begin(plan, true)
	e.Progress(engine.Progress{Step: "teams", Taken: 2, Total: 2, Entry: review.Entry{Key: "teams/T2", State: review.Done}})
	v.close()
	const waiting = "Picking up where the run stopped"
	if got := tui.LastLines(out.String(), 10); !strings.Contains(out.String(), waiting) || len(got) != 1 || !strings.HasPrefix(got[0], "✓ teams ") {
		t.Errorf("screen %q of %q", got, out.String())
	}

	var plain bytes.Buffer
	e = &engine.Engine{}
	v = startRunView(&Env{Output: OutputText, Stdout: &plain, Logger: slog.New(slog.DiscardHandler)}, e)
	v.begin(plan, true)
	v.begin(plan, false)
	v.close()
	if plain.Len() != 0 {
		t.Errorf("drawn without a screen: %q", plain.String())
	}
}

// A terminal whose TERM is dumb takes no escape sequences, so apply and
// resume show a run there in plain lines, a step once its last item is
// taken, and redraw nothing.
func TestARunOnADumbTerminalIsPlainLines(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	s, step := planned(t)
	s.terminal, s.term = true, "dumb"
	s.answers = [][]string{{"Casey left the company"}}
	s.choices = []string{"yes"}
	step.during = func(_ context.Context, key string) error {
		if key == "teams/PT1" {
			s.env.RequestInterrupt()
		}
		return nil
	}
	apply := s.run("apply", "--jsm-plan", "premium")
	step.during = nil
	resume := s.run("resume", "--jsm-plan", "premium")
	if apply.code != messages.ExitPartial || resume.code != ExitOK {
		t.Fatalf("apply: exit %d, stderr %q; resume: exit %d, stderr %q", apply.code, apply.stderr, resume.code, resume.stderr)
	}
	for name, r := range map[string]result{"apply": apply, "resume": resume} {
		if out := r.stdout + r.stderr; strings.ContainsAny(out, "\x1b\r█░") {
			t.Errorf("%s drew on a terminal that takes no escape sequences:\n%q", name, out)
		}
	}
	if !strings.Contains(apply.stdout, stopNotice+"\n") {
		t.Errorf("apply: no stop notice:\n%s", apply.stdout)
	}
	if !strings.Contains(resume.stdout, "\nteams: 2/2\n") {
		t.Errorf("resume: no line for the step it finished:\n%s", resume.stdout)
	}
}

// twoTeams is a teamStep that reads two teams from PagerDuty.
type twoTeams struct{ *teamStep }

func (s twoTeams) Read(ctx context.Context, side review.Side, w *discover.Writer) error {
	if side == review.PagerDuty {
		for _, id := range []string{"PT1", "PT2"} {
			if err := w.Put("team", id, map[string]string{"name": id}); err != nil {
				return err
			}
		}
	}
	return s.teamStep.Read(ctx, side, w)
}

// A read says which step is reading and how many objects it has: beside the
// spinner in a terminal, and where nothing is drawn as a log line for each
// step once it has read its part.
func TestAReadSaysWhichStepIsReading(t *testing.T) {
	at := discover.Progress{Side: review.PagerDuty, Step: "users", Index: 2, Steps: 3}
	if got, want := readingLabel(at), "Reading PagerDuty: users (2 of 3)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	at.Objects = 240
	if got, want := readingLabel(at), "Reading PagerDuty: users (2 of 3), 240 read"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	at.Index, at.Steps = 1, 1
	if got, want := readingLabel(at), "Reading PagerDuty: users, 240 read"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	s := newLoginSetup(t)
	s.steps = []engine.Step{twoTeams{&teamStep{}}}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	if r := s.run("login", "--site", "acme", "--org-id", "org-1"); r.code != ExitOK {
		t.Fatalf("login: exit %d, %s", r.code, r.stderr)
	}
	r := s.run("plan", "--jsm-plan", "premium", "--log-level", "info")
	if r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	for _, want := range []string{`msg="step read" side=pagerduty step=teams objects=2`, `msg="step read" side=jsm step=teams objects=0`} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("%q missing from %q", want, r.stderr)
		}
	}
}
