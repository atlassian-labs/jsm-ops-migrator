package tui

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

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
