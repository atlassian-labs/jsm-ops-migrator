package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// linesOnlyHooks are the real menu and questions on a terminal that gets
// lines only: a dumb one, or the accessible mode.
func linesOnlyHooks(t *testing.T, term, accessible string) hooks {
	t.Helper()
	t.Setenv("TERM", term)
	t.Setenv("ACCESSIBLE", accessible)
	t.Setenv("NO_COLOR", "")
	return hooks{isTerminal: func(any) bool { return true }, menu: tui.Menu, accessible: tui.Accessible, ask: tui.Ask, choose: tui.Choose}
}

// waitFor returns once out holds text, and fails the test when it does not
// within a few seconds.
func waitFor(t *testing.T, out *lockedBuffer, text string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if strings.Contains(out.String(), text) {
			return
		}
	}
	t.Fatalf("never wrote %q:\n%s", text, out.String())
}

// menuQuestion is the question of the numbered menu when it proposes Apply,
// and quitLine the line that chooses Quit there.
func menuQuestion() (question, quitLine string) {
	apply := 0
	for i, it := range menuItems {
		if it.Key == "apply" {
			apply = i + 1
		}
	}
	quit := len(menuItems) + 1
	return fmt.Sprintf("Enter a number between 1 and %d (Enter keeps %d): ", quit, apply), fmt.Sprintf("%d\n", quit)
}

// readyToApply makes the workspace of the test one whose menu proposes
// Apply, and returns the options that say so.
func readyToApply(t *testing.T) Options {
	t.Helper()
	dir := filepath.Join(inTempDir(t), "migration")
	t.Setenv("JSM_OPS_MIGRATOR_WORKSPACE", dir)
	withCredentialsInEnv(t)
	ws, err := store.OpenWorkspace(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(ws, Config{Site: "acme.atlassian.net", CloudID: "cloud-1"}); err != nil {
		t.Fatal(err)
	}
	return Options{
		NewKeyProvider: func(context.Context, *Env) (store.KeyProvider, error) { return testkit.NewMemoryKeyProvider(), nil },
		Keychain:       testkit.NewFakeKeychain(),
		DescribeWorkspace: func(_ context.Context, _ *store.Workspace, _ Config, s *MenuState) {
			s.Plan = &PlanStatus{Version: 1, Changes: 2, Dir: filepath.Join(dir, "artifacts", "plans", "v1")}
		},
	}
}

// Where the terminal gets lines only, Ctrl+C at the numbered menu comes as
// a signal, and no command is running to take it. The session ends, as it
// does at the key on a screen, and starts nothing.
func TestCtrlCAtTheNumberedMenuEndsTheSession(t *testing.T) {
	for name, env := range map[string][2]string{"a dumb terminal": {"dumb", ""}, "the accessible mode": {"xterm-256color", "1"}} {
		t.Run(name, func(t *testing.T) {
			h := linesOnlyHooks(t, env[0], env[1])
			opts := readyToApply(t)
			sigs := make(chan os.Signal, 2)
			opts.Interrupts = sigs
			var forced, ran atomic.Bool
			opts.ForceExit = func() { forced.Store(true) }
			b := stubBodies()
			b.apply = func(context.Context, *Env, ApplyFlags) error { ran.Store(true); return nil }

			in, typing := io.Pipe()
			// A session that still waits ends once its input does and its
			// context is done, so a failure is not a hang.
			ctx, cancel := context.WithCancel(context.Background())
			defer func() { cancel(); _ = typing.Close() }()
			var out, errOut lockedBuffer
			done := make(chan int, 1)
			go func() { done <- executeWith(ctx, nil, in, &out, &errOut, opts, b, h) }()

			waitFor(t, &out, "Select:")
			waitFor(t, &out, "Enter a number between 1 and ")
			sigs <- os.Interrupt
			select {
			case code := <-done:
				if code != ExitOK || ran.Load() || forced.Load() {
					t.Errorf("exit %d, apply ran %v, forced exit %v:\n%s%s", code, ran.Load(), forced.Load(), out.String(), errOut.String())
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("the menu still waits after Ctrl+C:\n%s", out.String())
			}
		})
	}
}

// The end of the input at the numbered menu is not a choice: the session
// ends without starting the action the menu proposes.
func TestTheEndOfInputAtTheNumberedMenuStartsNothing(t *testing.T) {
	h := linesOnlyHooks(t, "dumb", "")
	opts := readyToApply(t)
	var applied atomic.Int32
	// A session that takes the end of the input for Apply would run it
	// again and again: the first run ends it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := stubBodies()
	b.apply = func(context.Context, *Env, ApplyFlags) error { applied.Add(1); cancel(); return nil }
	var out, errOut lockedBuffer
	code := executeWith(ctx, nil, strings.NewReader(""), &out, &errOut, opts, b, h)
	if code != ExitOK || applied.Load() != 0 {
		t.Errorf("exit %d, apply ran %d times:\n%s%s", code, applied.Load(), out.String(), errOut.String())
	}
	question, _ := menuQuestion()
	if got := out.String(); strings.Count(got, question) != 1 {
		t.Errorf("the menu must ask once, proposing Apply, with %q:\n%s", question, got)
	}
}

// An empty line at the numbered menu is the operator's Enter, and keeps
// the action the menu proposes.
func TestEnterAtTheNumberedMenuKeepsTheProposedAction(t *testing.T) {
	h := linesOnlyHooks(t, "dumb", "")
	opts := readyToApply(t)
	var applied atomic.Int32
	b := stubBodies()
	b.apply = func(context.Context, *Env, ApplyFlags) error { applied.Add(1); return nil }
	in, typing := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); _ = typing.Close() }()
	var out, errOut lockedBuffer
	done := make(chan int, 1)
	go func() { done <- executeWith(ctx, nil, in, &out, &errOut, opts, b, h) }()
	// A terminal hands over one line at a time: Enter, then Quit's number.
	question, quitLine := menuQuestion()
	waitFor(t, &out, question)
	_, _ = io.WriteString(typing, "\n")
	waitFor(t, &out, "Apply finished")
	_, _ = io.WriteString(typing, quitLine)
	select {
	case code := <-done:
		if code != ExitOK || applied.Load() != 1 {
			t.Errorf("exit %d, apply ran %d times:\n%s%s", code, applied.Load(), out.String(), errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the session did not end:\n%s", out.String())
	}
}

// A question of a command is left at the first Ctrl+C there, as the key
// leaves it on a screen. Apply stops only its writes at the first one, so
// without this its confirmation would wait on for an answer.
func TestCtrlCAtAnApplyPromptDeclinesThePlan(t *testing.T) {
	for _, prompt := range []string{"warning", "confirmation"} {
		t.Run(prompt, func(t *testing.T) {
			s, step := planned(t)
			h := linesOnlyHooks(t, "dumb", "")
			opts := s.options()
			sigs := make(chan os.Signal, 1)
			opts.Interrupts = sigs
			args := []string{"apply", "--jsm-plan", "premium"}
			var out, errOut lockedBuffer
			screen := &out
			waiting := "Your reason for accepting this risk: "
			if prompt == "confirmation" {
				args = append(args, "--accept-file", s.acceptanceFile("Reviewed"), "--output", "json")
				screen = &errOut
				waiting = "Enter a number between 1 and 2"
			}
			in, typing := io.Pipe()
			defer func() { _ = typing.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			done := make(chan int, 1)
			go func() { done <- executeWith(ctx, args, in, &out, &errOut, opts, defaultBodies(), h) }()

			waitFor(t, screen, waiting)
			sigs <- os.Interrupt
			select {
			case code := <-done:
				if code != ExitOK || len(step.calls) != 0 {
					t.Fatalf("exit %d, writes %v, stderr %q", code, step.calls, errOut.String())
				}
			case <-ctx.Done():
				t.Fatal("apply did not exit after Ctrl+C")
			}
			if prompt == "warning" {
				if !strings.Contains(out.String(), "Plan v1 was not applied: nothing was written.") ||
					strings.Contains(out.String(), "Apply plan v1 to") {
					t.Errorf("unexpected output after canceling the warning:\n%s", out.String())
				}
			} else {
				var result applyOutput
				if err := decodeOne(out.String(), &result); err != nil || !result.NotConfirmed || result.Run != nil {
					t.Errorf("expected a declined plan in JSON, got %s (error %v)", out.String(), err)
				}
			}
			if _, err := os.Stat(s.artifact("plans", "v1", review.ConfirmationFile)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("expected no confirmation file, got %v", err)
			}
		})
	}
}
