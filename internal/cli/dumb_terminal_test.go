package cli

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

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
