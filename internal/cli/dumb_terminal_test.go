package cli

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// A terminal whose TERM is dumb knows no escape sequences. A command gives
// it plain lines, as it gives the accessible mode, and no color either:
// bold and color are escape sequences too. The accessible mode on a
// terminal that takes them keeps its color.
func TestADumbTerminalGetsNoScreenAndNoColor(t *testing.T) {
	asATerminal(t)
	accessible := false
	r := &runner{hooks: hooks{isTerminal: func(any) bool { return true }, accessible: func() bool { return accessible }}}
	r.global.output = string(OutputText)
	if !r.rich() || !r.color() {
		t.Errorf("a terminal that takes escape sequences: rich %v, color %v", r.rich(), r.color())
	}
	t.Setenv("TERM", "dumb")
	if r.rich() || r.color() || !r.hooks.linesOnly() {
		t.Errorf("a dumb terminal: rich %v, color %v, lines only %v", r.rich(), r.color(), r.hooks.linesOnly())
	}
	t.Setenv("TERM", "xterm-256color")
	accessible = true
	if r.rich() || !r.color() || !r.hooks.linesOnly() {
		t.Errorf("the accessible mode: rich %v, color %v, lines only %v", r.rich(), r.color(), r.hooks.linesOnly())
	}
}

// The menu session takes no full screen and clears nothing on such a
// terminal, and gives the menu no color: the menu asks for a number there.
func TestTheMenuSessionOnADumbTerminalTakesNoScreen(t *testing.T) {
	inTempDir(t)
	asATerminal(t)
	t.Setenv("TERM", "dumb")
	t.Setenv("ACCESSIBLE", "")
	var out, errOut bytes.Buffer
	opts := Options{
		NewKeyProvider: func(context.Context, *Env) (store.KeyProvider, error) { return testkit.NewMemoryKeyProvider(), nil },
		Keychain:       testkit.NewFakeKeychain(),
	}
	m := &scriptedMenu{choices: []string{"plan"}}
	var colors []bool
	menu := func(ctx context.Context, in io.Reader, w io.Writer, color bool, title string, status []tui.Line, items []tui.MenuItem, selected string) (string, error) {
		colors = append(colors, color)
		return m.menu(ctx, in, w, color, title, status, items, selected)
	}
	h := hooks{isTerminal: func(any) bool { return true }, menu: menu, accessible: func() bool { return false }}
	if code := executeWith(context.Background(), nil, strings.NewReader(""), &out, &errOut, opts, stubBodies(), h); code != ExitOK {
		t.Fatalf("exit %d, %s", code, errOut.String())
	}
	if got := out.String() + errOut.String(); strings.ContainsAny(got, "\x1b\r") {
		t.Errorf("the session drew on a terminal that takes no escape sequences:\n%q", got)
	}
	if len(m.shown) != 2 || !slices.Equal(colors, []bool{false, false}) {
		t.Errorf("the menu was shown %d times, with color %v", len(m.shown), colors)
	}
}

// A terminal whose TERM is dumb knows no escape sequences, so it cannot
// show the review's screen. plan review-mappings asks the numbered
// questions there, as it does in accessible mode, saves what the admin
// answers, and writes no escape sequence and no carriage return at all:
// the command gives the review no color either, because bold and color
// are escape sequences too.
func TestTheReviewOnADumbTerminalAsksLineByLine(t *testing.T) {
	m := newMappingSetup(t)
	m.term = "dumb"
	var colors []bool
	real := m.reviewPlan
	m.reviewPlan = func(ctx context.Context, in io.Reader, out io.Writer, color bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		colors = append(colors, color)
		return real(ctx, in, out, color, r)
	}
	// Only the three who need review: skip the first, accept the second
	// candidate of the second, keep the third, and save.
	r := m.reviewWith("1\n2\n2\n\n1\n")
	if r.code != ExitOK {
		t.Fatalf("exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	if out := r.stdout + r.stderr; strings.ContainsAny(out, "\x1b\r") {
		t.Errorf("the review drew on a terminal that takes no escape sequences:\n%q", out)
	}
	for _, s := range []string{
		"Review user mappings: plan v1\n",
		"Which users do you want to go through?\n1. Only the 3 who need review\n2. All 4 users\n3. None: go to the preview\nEnter a number between 1 and 3 (Enter keeps 1): ",
		"Decision\n1. Accept amb1\n2. Accept amb2\n3. Defer: leave unresolved\n4. Skip: leave out of this plan\nEnter a number between 1 and 4 (Enter keeps 3): ",
		"Save these decisions?\n1. Save\n2. Leave without saving\nEnter a number between 1 and 2: ",
	} {
		if !strings.Contains(r.stdout, s) {
			t.Errorf("output misses %q:\n%s", s, r.stdout)
		}
	}
	if !slices.Equal(colors, []bool{false}) {
		t.Errorf("the review was given color %v, want none", colors)
	}
	a, _ := m.receipt("v1")
	want := []review.MappingDecision{decided("P1", "accept", "known-1"), decided("P2", "skip", ""), decided("P3", "accept", "amb2"), decided("P4", "defer", "")}
	if !slices.Equal(a.Decisions, want) {
		t.Errorf("the receipt: %+v", a.Decisions)
	}

	// A terminal that takes them still gets the screen and its colors.
	m.term = ""
	colors = nil
	if r := m.reviewWith("q"); r.code != ExitOK || !strings.Contains(r.stdout, enterFullScreen) || !slices.Equal(colors, []bool{true}) {
		t.Errorf("a terminal with a screen: exit %d, color %v, %s\n%q", r.code, colors, r.stderr, r.stdout)
	}
}
