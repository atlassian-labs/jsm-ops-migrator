package tui

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// asAScreen makes a test that expects a screen see one whatever go test
// itself runs in: an ACCESSIBLE or a TERM of "dumb" there would otherwise
// turn the screen into numbered questions.
func asAScreen(t *testing.T) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("ACCESSIBLE", "")
}

// onADumbTerminal makes a test see a terminal that knows no escape
// sequences, with the accessible mode off.
func onADumbTerminal(t *testing.T) {
	t.Helper()
	t.Setenv("TERM", "dumb")
	t.Setenv("ACCESSIBLE", "")
}

// A terminal gets lines only in the accessible mode and where its TERM says
// it knows no escape sequences. Only the second one loses bold and color.
func TestLinesOnly(t *testing.T) {
	for _, c := range []struct {
		term, accessible string
		dumb, lines      bool
	}{
		{"xterm-256color", "", false, false},
		{"", "", false, false},
		{"dumb", "", true, true},
		{"xterm-256color", "1", false, true},
		{"dumb", "1", true, true},
	} {
		t.Setenv("TERM", c.term)
		t.Setenv("ACCESSIBLE", c.accessible)
		if DumbTerminal() != c.dumb || LinesOnly() != c.lines {
			t.Errorf("TERM %q, ACCESSIBLE %q: dumb %v, lines only %v, want %v, %v",
				c.term, c.accessible, DumbTerminal(), LinesOnly(), c.dumb, c.lines)
		}
	}
}

// A terminal whose TERM is dumb knows no escape sequences: it cannot show
// the alternate screen, a cleared screen or a cursor that moves, so a menu
// drawn on a screen would be unreadable there. The menu asks for a number
// instead, exactly as the accessible mode does, and writes nothing but
// lines.
func TestMenuOnADumbTerminalAsksForANumber(t *testing.T) {
	items := []MenuItem{{Key: "plan", Label: "Plan", Description: "read both systems"}, {Key: "login", Label: "Login", Description: "store the credentials"}}
	status := []Line{{Text: "Logged in", Tone: Good}, {Text: "See plan.md", Detail: true}}
	asked := func(out io.Writer) string {
		// A menu that draws its screen instead never takes the line.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		key, err := Menu(ctx, strings.NewReader("2\n"), out, false, "JSM Ops Migrator", status, items, "plan")
		if err != nil {
			t.Fatal(err)
		}
		return key
	}

	onADumbTerminal(t)
	var out bytes.Buffer
	if key := asked(&out); key != "login" {
		t.Errorf("the menu gave %q, want the second action:\n%q", key, out.String())
	}
	if got := out.String(); strings.ContainsAny(got, "\x1b\r") || !strings.Contains(got, "Logged in\n  See plan.md\n") || !strings.Contains(got, "2. Login") {
		t.Errorf("the menu wrote %q", got)
	}

	t.Setenv("TERM", "xterm-256color")
	t.Setenv("ACCESSIBLE", "1")
	var accessible bytes.Buffer
	if key := asked(&accessible); key != "login" || out.String() != accessible.String() {
		t.Errorf("the accessible mode gave %q and wrote\n%s\na dumb terminal got\n%s", key, accessible.String(), out.String())
	}
}

// The prompts ask line by line on such a terminal by themselves. They get
// what the accessible mode gets there too: the heading of the questions,
// which the plain prompts would not read out, printed first.
func TestPromptsOnADumbTerminalAreThoseOfTheAccessibleMode(t *testing.T) {
	asked := func(t *testing.T) string {
		var out bytes.Buffer
		answers, err := Ask(context.Background(), strings.NewReader("acme.atlassian.net\n\n"), &out, false, "Log in", []Question{
			{Title: "Atlassian site", Description: "For example acme.atlassian.net."},
			{Title: "Organization ID", Value: "org-1"},
		})
		if err != nil || answers[0] != "acme.atlassian.net" || answers[1] != "org-1" {
			t.Fatalf("answers %q, err %v\n%s", answers, err, out.String())
		}
		got, err := Choose(context.Background(), strings.NewReader("2\n"), &out, false, "JSM plan", "No API reports it.",
			[]Option{{Key: "free", Label: "Free"}, {Key: "premium", Label: "Premium"}}, "")
		if err != nil || got != "premium" {
			t.Fatalf("chose %q, err %v\n%s", got, err, out.String())
		}
		return out.String()
	}

	onADumbTerminal(t)
	dumb := asked(t)
	if strings.ContainsAny(dumb, "\x1b\r") || !strings.HasPrefix(dumb, "Log in\n") {
		t.Errorf("the prompts wrote %q", dumb)
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("ACCESSIBLE", "1")
	if accessible := asked(t); dumb != accessible {
		t.Errorf("a dumb terminal got\n%s\nand the accessible mode\n%s", dumb, accessible)
	}
}

// reviewedInLines runs the review on the admin's lines and returns what it
// wrote. A review that draws its screen instead never takes the lines, so
// it is given up on, which fails the test without a hang.
func reviewedInLines(t *testing.T, lines string, out io.Writer) ([]ReviewChoice, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	choices, saved, err := ReviewMappings(ctx, strings.NewReader(lines), out, false, sevenUsers())
	if err != nil {
		t.Fatal(err)
	}
	return choices, saved
}

// A terminal whose TERM is dumb knows no escape sequences: it cannot show
// the alternate screen, a cleared screen or a cursor that moves, so the
// review's screen would be unreadable there. The review asks its numbered
// questions instead, exactly as the accessible mode does, and writes
// nothing but lines.
func TestReviewOnADumbTerminalAsksLineByLine(t *testing.T) {
	// Skip the first user who needs review, keep the second, accept the
	// candidate of the third, and save.
	const lines = "1\n2\n\n1\n1\n"
	want := []ReviewChoice{{Accept, "id-1"}, {Decision: Skip}, {Decision: Defer}, {Decision: Defer}, {Decision: Defer}, {Accept, "id-amb1"}, {Accept, "id-7"}}

	onADumbTerminal(t)
	var out bytes.Buffer
	if choices, saved := reviewedInLines(t, lines, &out); !saved || !slices.Equal(choices, want) {
		t.Fatalf("choices %v, saved %v\n%q", choices, saved, out.String())
	}
	if got := out.String(); strings.ContainsAny(got, "\x1b\r") {
		t.Errorf("the review wrote an escape sequence or a carriage return:\n%q", got)
	}
	for _, s := range []string{
		"Review user mappings: plan v1\n",
		"Which users do you want to go through?\n1. Only the 3 who need review\n2. All 7 users\n3. None: go to the preview\nEnter a number between 1 and 3 (Enter keeps 1): ",
		"Decision\n1. Accept amb1\n2. Defer: leave unresolved\n3. Skip: leave out of this plan\nEnter a number between 1 and 3 (Enter keeps 2): ",
		"Save these decisions?\n1. Save\n2. Leave without saving\nEnter a number between 1 and 2: ",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}

	t.Setenv("TERM", "xterm-256color")
	t.Setenv("ACCESSIBLE", "1")
	var accessible bytes.Buffer
	if choices, saved := reviewedInLines(t, lines, &accessible); !saved || !slices.Equal(choices, want) {
		t.Fatalf("accessible mode: choices %v, saved %v", choices, saved)
	}
	if out.String() != accessible.String() {
		t.Errorf("a dumb terminal got\n%s\nand the accessible mode\n%s", out.String(), accessible.String())
	}
}

// From the menu too: the questions go to the terminal as lines, without a
// cleared screen before or after them, and not into the copy the menu keeps
// for its result.
func TestReviewFromTheMenuOnADumbTerminalAsksLineByLine(t *testing.T) {
	onADumbTerminal(t)
	f, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var copied bytes.Buffer
	// None of the users, then leave without saving.
	if choices, saved := reviewedInLines(t, "3\n2\n", Tee(f, &copied)); saved || choices != nil {
		t.Fatalf("choices %v, saved %v", choices, saved)
	}
	data, _ := os.ReadFile(f.Name())
	if got := string(data); strings.ContainsAny(got, "\x1b\r") || !strings.Contains(got, "Save these decisions?\n1. Save\n2. Leave without saving\n") {
		t.Errorf("the terminal got %q", got)
	}
	if copied.Len() != 0 {
		t.Errorf("the menu's copy got the review: %q", copied.String())
	}
}

// On a dumb terminal Ctrl+C reaches the review as its command's
// cancellation, as it does in accessible mode: the review leaves at the
// question it is on, and the line typed next reaches the menu it was opened
// from.
func TestACanceledReviewOnADumbTerminalLeavesAndTheMenuGetsTheNextLine(t *testing.T) {
	onADumbTerminal(t)
	items := []MenuItem{{Key: "plan", Label: "Plan"}, {Key: "review", Label: "Review"}}
	synctest.Test(t, func(t *testing.T) {
		in, typing := io.Pipe()
		// Ends a read that still waits, so a failure is not a hang.
		defer func() { _ = typing.Close() }()
		var out typedOutput
		canceledReview(t, in, &out)
		if got := out.String(); !strings.HasSuffix(got, "Enter a number between 1 and 3 (Enter keeps 1): \n") || strings.ContainsAny(got, "\x1b\r") {
			t.Errorf("the review must leave at its first question and end that line:\n%q", got)
		}

		got := make(chan string, 1)
		go func() {
			key, err := Menu(t.Context(), in, &out, false, "JSM Ops Migrator", nil, items, "plan")
			if err != nil {
				key = err.Error()
			}
			got <- key
		}()
		go func() { _, _ = io.WriteString(typing, "2\n") }()
		synctest.Wait()
		select {
		case key := <-got:
			if key != "review" {
				t.Errorf("the menu got %q, want the second action:\n%s", key, out.String())
			}
		default:
			t.Fatalf("the menu never got the line typed for it:\n%s", out.String())
		}
	})
}
