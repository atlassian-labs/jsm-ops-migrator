package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// Whatever is pasted, the line it is typed on shows its end, and drawing
// it does not take longer the more there is of it.
func TestALongPasteIsDrawnAsFastAsAShortOne(t *testing.T) {
	m, _ := planning(t, planSized(elevenItems(), 100, 30), "2/")
	next, _ := m.Update(tea.PasteMsg{Content: strings.Repeat("a long reason ", 5000) + "the end"})
	m = next.(planModel)
	start := time.Now()
	for range 20 {
		_ = m.render()
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("20 frames with 70,000 characters typed took %s", took)
	}
	if got := planScreen(m); !strings.Contains(got, "a long reason the end█\nenter search • esc back") {
		t.Errorf("the end of what was typed is not on screen:\n%s", got)
	}
	// A text of wide letters is cut to its room too.
	if got := typedEnd(strings.Repeat("語", 50), 20); lipgloss.Width(got) > 20 || got != strings.Repeat("語", 10) {
		t.Errorf("wide letters: %q", got)
	}
}

// Nothing that was typed or pasted can move the cursor or turn the text
// around: the control characters of eight bits and the invisible ones that
// set the direction go the way of the others.
func TestTypedTextCannotReachTheTerminalAsControl(t *testing.T) {
	const bad = "a\u009b2Jb\u202ec\x1b[Hd\x7fe\nf"
	if got := oneLine(bad); got != "a 2Jbc [Hd e f" {
		t.Errorf("oneLine: %q", got)
	}
	if got := oneLine("two  spaces\xffhere"); got != "two  spaces\ufffdhere" {
		t.Errorf("spaces and bytes that are no text: %q", got)
	}
	m, _ := planning(t, planSized(elevenItems(), 100, 30), "2/")
	next, _ := m.Update(tea.PasteMsg{Content: bad})
	next, _ = next.Update(tea.KeyPressMsg{Code: 0x9b, Text: "\u009b"})
	if got := next.(planModel).render(); strings.ContainsAny(got, "\u009b\u202e\x7f") || strings.Contains(got, "\x1b[H") {
		t.Errorf("the search on screen: %q", got)
	}
}
