package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
)

// typedOutput is what a prompt wrote, read while the prompt still runs.
type typedOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *typedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *typedOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// The menu's actions in these tests, with Apply the one it proposes.
var twoActions = []MenuItem{{Key: "plan", Label: "Plan", Description: "build a plan"}, {Key: "apply", Label: "Apply", Description: "write it"}}

// The answers of a question that proposes the second.
var yesOrNo = []Option{{Key: "yes", Label: "Yes, apply it"}, {Key: "no", Label: "No, stop here"}}

// linesOnlyTerminals are the two terminals that get numbered questions.
var linesOnlyTerminals = map[string][2]string{
	"a dumb terminal":     {"dumb", ""},
	"the accessible mode": {"xterm-256color", "1"},
}

// onEachLinesOnlyTerminal runs test on a dumb terminal and in the accessible
// mode: the numbered questions are the same code on both.
func onEachLinesOnlyTerminal(t *testing.T, test func(t *testing.T)) {
	t.Helper()
	for name, env := range linesOnlyTerminals {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TERM", env[0])
			t.Setenv("ACCESSIBLE", env[1])
			test(t)
		})
	}
}

// answered is what a question returned.
type answered struct {
	key string
	err error
}

// canceledQuestion asks on an input whose line never comes, cancels the
// question once it waits and returns its answer. It fails the test when the
// question still waits then. It runs in a synctest bubble.
func canceledQuestion(t *testing.T, ask func(ctx context.Context) (string, error)) answered {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan answered, 1)
	go func() {
		key, err := ask(ctx)
		done <- answered{key, err}
	}()
	synctest.Wait()
	cancel()
	synctest.Wait()
	select {
	case a := <-done:
		return a
	default:
		t.Fatal("the question still waits for an answer after it was canceled")
		return answered{}
	}
}

// Where the terminal gets lines only it keeps its line editing, so Ctrl+C
// reaches the numbered menu as a cancellation while it waits for a line.
// The menu quits then, as it does at the key on a screen, and ends the line
// the terminal echoed the key on.
func TestTheNumberedMenuQuitsWhenItIsCanceled(t *testing.T) {
	onEachLinesOnlyTerminal(t, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			in, typing := io.Pipe()
			// Ends a read that still waits, so a failure is not a hang.
			defer func() { _ = typing.Close() }()
			var out typedOutput
			a := canceledQuestion(t, func(ctx context.Context) (string, error) {
				return Menu(ctx, in, &out, false, "JSM Ops Migrator", nil, twoActions, "apply")
			})
			if a.err != nil || a.key != QuitKey {
				t.Errorf("a canceled menu gave %q, %v, want Quit", a.key, a.err)
			}
			if got := out.String(); !strings.HasSuffix(got, "Enter a number between 1 and 3 (Enter keeps 2): \n") {
				t.Errorf("the menu must leave at its question and end that line:\n%s", got)
			}
		})
	})
}

// The end of the input is not an answer either: the menu quits, and never
// gives the action it proposes, which nobody chose.
func TestTheNumberedMenuQuitsAtTheEndOfItsInput(t *testing.T) {
	onEachLinesOnlyTerminal(t, func(t *testing.T) {
		var out bytes.Buffer
		key, err := Menu(context.Background(), strings.NewReader(""), &out, false, "JSM Ops Migrator", nil, twoActions, "apply")
		if err != nil || key != QuitKey {
			t.Errorf("at the end of its input the menu gave %q, %v, want Quit:\n%s", key, err, out.String())
		}
	})
}

// Only an empty line keeps the action the menu proposes, and the question
// says which one that is. A number chooses, and anything else is asked
// again.
func TestTheNumberedMenuKeepsItsProposalOnEnterAlone(t *testing.T) {
	onEachLinesOnlyTerminal(t, func(t *testing.T) {
		for typed, want := range map[string]string{
			"\n":          "apply",
			"1\n":         "plan",
			"3\n":         QuitKey,
			"7\nplan\n\n": "apply",
		} {
			var out bytes.Buffer
			key, err := Menu(context.Background(), strings.NewReader(typed), &out, false, "JSM Ops Migrator", nil, twoActions, "apply")
			if err != nil || key != want {
				t.Errorf("typed %q: the menu gave %q, %v, want %q:\n%s", typed, key, err, want, out.String())
			}
			got := out.String()
			if !strings.Contains(got, "Select:\n1. Plan   build a plan\n2. Apply  write it\n3. Quit\nEnter a number between 1 and 3 (Enter keeps 2): ") {
				t.Errorf("typed %q: the menu asked\n%s", typed, got)
			}
			if again := strings.Count(got, "That is not a number between 1 and 3.\n"); again != strings.Count(typed, "\n")-1 {
				t.Errorf("typed %q: asked again %d times:\n%s", typed, again, got)
			}
		}
	})
}

// A question with numbered answers follows the same rule as the menu:
// Ctrl+C and the end of the input leave it without an answer, and only an
// empty line keeps the answer it proposes. The confirmation of an apply is
// such a question, and proposes "no".
func TestANumberedQuestionIsLeftWithoutAnAnswer(t *testing.T) {
	onEachLinesOnlyTerminal(t, func(t *testing.T) {
		ask := func(ctx context.Context, in io.Reader, out io.Writer) (string, error) {
			return Choose(ctx, in, out, false, "Apply plan v1 to acme.atlassian.net?", "It makes 2 calls.", yesOrNo, "no")
		}
		var out bytes.Buffer
		if key, err := ask(context.Background(), strings.NewReader(""), &out); !errors.Is(err, ErrCanceled) || key != "" {
			t.Errorf("at the end of its input the question gave %q, %v, want ErrCanceled:\n%s", key, err, out.String())
		}
		if key, err := ask(t.Context(), iotest.ErrReader(io.ErrClosedPipe), &out); !errors.Is(err, io.ErrClosedPipe) || key != "" {
			t.Errorf("a failed read gave %q, %v, want the input error", key, err)
		}
		synctest.Test(t, func(t *testing.T) {
			in, typing := io.Pipe()
			defer func() { _ = typing.Close() }()
			var out typedOutput
			a := canceledQuestion(t, func(ctx context.Context) (string, error) { return ask(ctx, in, &out) })
			if !errors.Is(a.err, ErrCanceled) || a.key != "" {
				t.Errorf("a canceled question gave %q, %v, want ErrCanceled", a.key, a.err)
			}
			if got := out.String(); !strings.HasSuffix(got, "Enter a number between 1 and 2 (Enter keeps 2): \n") {
				t.Errorf("the question must end the line it was left on:\n%s", got)
			}
		})
		for typed, want := range map[string]string{"\n": "no", "1\n": "yes", "2\n": "no", "yes\n1\n": "yes"} {
			out.Reset()
			if key, err := ask(context.Background(), strings.NewReader(typed), &out); err != nil || key != want {
				t.Errorf("typed %q: the question gave %q, %v, want %q:\n%s", typed, key, err, want, out.String())
			}
		}
	})
}

// A question that proposes nothing starts on its first answer on a screen,
// where Enter takes it. The numbered question keeps that, and says so.
func TestANumberedQuestionWithoutAProposalKeepsItsFirstAnswer(t *testing.T) {
	onADumbTerminal(t)
	plans := []Option{{Key: "free", Label: "Free"}, {Key: "premium", Label: "Premium"}}
	var out bytes.Buffer
	key, err := Choose(context.Background(), strings.NewReader("\n"), &out, false, "Which JSM plan does the site have?", "", plans, "")
	if err != nil || key != "free" || !strings.Contains(out.String(), "Enter a number between 1 and 2 (Enter keeps 1): ") {
		t.Errorf("the question gave %q, %v:\n%s", key, err, out.String())
	}
}

// The read a canceled question left behind takes the next line that is
// typed. That line is for the question that asks next on the same input,
// and must reach it: the menu, after a command whose question was left.
func TestALineTypedAfterACanceledQuestionReachesTheNextOne(t *testing.T) {
	onEachLinesOnlyTerminal(t, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			in, typing := io.Pipe()
			defer func() { _ = typing.Close() }()
			var out typedOutput
			a := canceledQuestion(t, func(ctx context.Context) (string, error) {
				return Choose(ctx, in, &out, false, "Apply plan v1 to acme.atlassian.net?", "", yesOrNo, "no")
			})
			if !errors.Is(a.err, ErrCanceled) {
				t.Fatalf("a canceled question gave %q, %v", a.key, a.err)
			}

			got := make(chan answered, 1)
			go func() {
				key, err := Menu(t.Context(), in, &out, false, "JSM Ops Migrator", nil, twoActions, "apply")
				got <- answered{key, err}
			}()
			go func() { _, _ = io.WriteString(typing, "1\n") }()
			synctest.Wait()
			select {
			case next := <-got:
				if next.err != nil || next.key != "plan" {
					t.Errorf("the menu got %q, %v, want the first action:\n%s", next.key, next.err, out.String())
				}
			default:
				t.Fatalf("the menu never got the line typed for it:\n%s", out.String())
			}
		})
	})
}

// reviewResult is what ReviewMappings returned.
type reviewResult struct {
	choices []ReviewChoice
	saved   bool
	err     error
}

// canceledReview opens the accessible review on in, waits until its first
// question waits for an answer, cancels the command and returns once the
// review has left. It fails the test when the review still waits.
func canceledReview(t *testing.T, in io.Reader, out io.Writer) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan reviewResult, 1)
	go func() {
		choices, saved, err := ReviewMappings(ctx, in, out, false, sevenUsers())
		done <- reviewResult{choices, saved, err}
	}()
	synctest.Wait()
	cancel()
	synctest.Wait()
	select {
	case r := <-done:
		if r.err != nil || r.saved || r.choices != nil {
			t.Fatalf("a canceled review: choices %v, saved %v, err %v", r.choices, r.saved, r.err)
		}
	default:
		t.Fatal("the review still waits for an answer after its command was canceled")
	}
}

// In accessible mode the terminal keeps its line editing, so Ctrl+C reaches
// the review as its command's cancellation while a question waits for a
// line. The review leaves then, as the screen does, and the command gives
// the workspace back. The terminal echoed the key on the question's line,
// so the review ends that line.
func TestAccessibleReviewLeavesWhenItsCommandIsCanceled(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	synctest.Test(t, func(t *testing.T) {
		in, typing := io.Pipe()
		// Ends a read that still waits, so a failure is not a hang.
		defer func() { _ = typing.Close() }()
		var out typedOutput
		canceledReview(t, in, &out)
		if got := out.String(); !strings.HasSuffix(got, "Enter a number between 1 and 3 (Enter keeps 1): \n") {
			t.Errorf("the review must leave at its first question and end that line:\n%s", got)
		}
	})
}

// A command that was canceled before the review opened saves nothing,
// whatever was typed ahead: none of the users, then save.
func TestAccessibleReviewOfACanceledCommandSavesNothing(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	if choices, saved, err := ReviewMappings(ctx, strings.NewReader("3\n1\n"), &out, false, sevenUsers()); err != nil || saved || choices != nil {
		t.Errorf("choices %v, saved %v, err %v\n%s", choices, saved, err, out.String())
	}
}

// The read a canceled review left behind takes the next line that is typed.
// That line is for the prompt that asks next, and must reach it: the menu
// the review was opened from, or the review opened again.
func TestALineTypedAfterACanceledReviewReachesTheNextPrompt(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	items := []MenuItem{{Key: "plan", Label: "Plan"}, {Key: "review", Label: "Review"}}
	for name, next := range map[string]struct {
		typed []string
		ask   func(ctx context.Context, in io.Reader, out io.Writer) string
		want  string
	}{
		"the menu": {
			typed: []string{"2\n"},
			ask: func(ctx context.Context, in io.Reader, out io.Writer) string {
				key, err := Menu(ctx, in, out, false, "JSM Ops Migrator", nil, items, "plan")
				if err != nil {
					return err.Error()
				}
				return key
			},
			want: "review",
		},
		// None of the users, then save.
		"the review again": {
			typed: []string{"3\n", "1\n"},
			ask: func(ctx context.Context, in io.Reader, out io.Writer) string {
				_, saved, err := ReviewMappings(ctx, in, out, false, sevenUsers())
				if err != nil {
					return err.Error()
				}
				if saved {
					return "saved"
				}
				return "left"
			},
			want: "saved",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				in, typing := io.Pipe()
				defer func() { _ = typing.Close() }()
				var out typedOutput
				canceledReview(t, in, &out)

				got := make(chan string, 1)
				go func() { got <- next.ask(t.Context(), in, &out) }()
				go func() {
					for _, line := range next.typed {
						_, _ = io.WriteString(typing, line)
					}
				}()
				synctest.Wait()
				select {
				case answer := <-got:
					if answer != next.want {
						t.Errorf("the next prompt got %q, want %q:\n%s", answer, next.want, out.String())
					}
				default:
					t.Fatalf("the next prompt never got the line typed for it:\n%s", out.String())
				}
			})
		})
	}
}
