package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// sized is the review of r in a terminal of that size.
func sized(r Review, width, height int) reviewModel {
	var m tea.Model = newReviewModel(NewTheme(true, false), r)
	m, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return m.(reviewModel)
}

// A question is asked where its answer is read: the one before unsaved
// decisions are dropped stays on the screen with its keys in a terminal
// too short for the list above it, down to one with a line for each.
func TestTheLeaveQuestionStaysOnAShortTerminal(t *testing.T) {
	const question, keys = "Leave without saving? 1 change is not saved.", "y leave without saving • n keep reviewing"
	for _, height := range []int{24, 16, 12, 11, 10, 9, 8, 6, 4, 3} {
		m, _ := reviewing(t, sized(sevenUsers(), 80, height), "→q")
		got := reviewScreen(m)
		if m.mode != leaveMode || !strings.HasSuffix(got, question+"\n"+keys) {
			t.Errorf("80x%d: the question or its keys are not the last lines:\n%s", height, got)
		}
		if n := len(strings.Split(got, "\n")); n > height-1 {
			t.Errorf("80x%d: %d lines", height, n)
		}
		// The user whose decision would be lost stays as long as there is a
		// line for it.
		if height >= 4 && !strings.Contains(got, "> operator@example.com") {
			t.Errorf("80x%d: the user under the cursor is not on screen:\n%s", height, got)
		}
		if kept, ended := reviewing(t, m, "n"); ended || kept.mode != listMode || said(kept, 0) != "defer" {
			t.Errorf("80x%d, n: ended %v, mode %d, %s", height, ended, kept.mode, said(kept, 0))
		}
		if left, ended := reviewing(t, m, "y"); !ended || left.saved {
			t.Errorf("80x%d, y: ended %v, saved %v", height, ended, left.saved)
		}
	}
	// A question and keys that take two lines each at this width stay whole
	// too.
	m, _ := reviewing(t, sized(sevenUsers(), 40, 10), "→q")
	if got := reviewScreen(m); !strings.HasSuffix(got, "> operator@example.com     ‹ defer ›  *\nLeave without saving? 1 change is not\nsaved.\ny leave without saving • n keep\nreviewing") {
		t.Errorf("40x10:\n%s", got)
	}
	// A terminal with one line to draw on has the question, not its keys.
	m, _ = reviewing(t, sized(sevenUsers(), 80, 2), "→q")
	if got := reviewScreen(m); got != question {
		t.Errorf("80x2: %q", got)
	}
}

// What a key could not do and what the keys are stay on a short terminal
// in every part of the review, and so does the line under the cursor while
// there is a line left for it.
func TestTheNoticeAndTheKeysStayOnAShortTerminal(t *testing.T) {
	const listKeys = "↑/↓ user • ←/→ decision • enter candidates • f filter • p save • q leave"
	for _, height := range []int{10, 8, 5, 4, 3} {
		m := sized(sevenUsers(), 80, height)
		got := reviewScreen(m)
		if !strings.HasSuffix(got, listKeys) || !strings.Contains(got, "> operator@example.com") {
			t.Errorf("80x%d, the list:\n%s", height, got)
		}
		// Enter on a user with one account at most says so.
		m, _ = reviewing(t, m, "⏎")
		if got := reviewScreen(m); !strings.HasSuffix(got, "This email matched one account at most: ← and → change the decision.\n"+listKeys) ||
			strings.Contains(got, "> operator@example.com") != (height >= 4) {
			t.Errorf("80x%d, the list with a notice:\n%s", height, got)
		}

		// The second candidate cannot be chosen, and Enter says so.
		m, _ = reviewing(t, sized(sevenUsers(), 80, height), strings.Repeat("↓", 5)+"⏎↓⏎")
		got = reviewScreen(m)
		if m.mode != candidatesMode || !strings.HasSuffix(got, "This account cannot be chosen.\n↑/↓ move • enter choose • esc back") ||
			strings.Contains(got, "> amb2") != (height >= 4) {
			t.Errorf("80x%d, the candidates:\n%s", height, got)
		}

		m, _ = reviewing(t, sized(sevenUsers(), 80, height), "p")
		if got := reviewScreen(m); m.mode != previewMode || !strings.HasSuffix(got, "enter save • esc back to the list") {
			t.Errorf("80x%d, the preview:\n%s", height, got)
		}
		for _, keys := range []string{"", "⏎", strings.Repeat("↓", 5) + "⏎↓⏎", "p", "→q"} {
			m, _ := reviewing(t, sized(sevenUsers(), 80, height), keys)
			if n := len(strings.Split(reviewScreen(m), "\n")); n > height-1 {
				t.Errorf("80x%d after %q: %d lines", height, keys, n)
			}
		}
	}
	// A list with a line too many at its start loses the title with its
	// rule, not one of the two.
	if got := reviewScreen(sized(sevenUsers(), 80, 8)); !strings.HasPrefix(got, "7 users: 2 accept, 5 defer, 0 skip • not saved\n") {
		t.Errorf("80x8: the list must start at its counts:\n%s", got)
	}
}
