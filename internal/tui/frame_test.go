package tui

import (
	"slices"
	"testing"
)

// A terminal too short for a frame keeps the foot and the line under the
// cursor, and the lines of the head leave together: a rule without its
// title says nothing.
func TestAFrameKeepsItsFootAndTheLineUnderTheCursor(t *testing.T) {
	f := frame{top: []string{"title", "rule", "one", "two", "three", ""}, foot: []string{"notice", "keys"}, pin: 4, head: titleHead}
	for height, want := range map[int][]string{
		8: {"title", "rule", "one", "two", "three", "", "notice", "keys"},
		7: {"title", "rule", "one", "two", "three", "notice", "keys"},
		// One line short of the cursor's: the title would stay alone above
		// the rule, so both go.
		6: {"one", "two", "three", "", "notice", "keys"},
		4: {"two", "three", "notice", "keys"},
		3: {"three", "notice", "keys"},
		2: {"notice", "keys"},
		1: {"notice"},
		0: {},
	} {
		if got := f.lines(height); !slices.Equal(got, want) {
			t.Errorf("%d lines: got %q, want %q", height, got, want)
		}
	}
	if got := f.whole(); got != "title\nrule\none\ntwo\nthree\n\nnotice\nkeys" {
		t.Errorf("whole: %q", got)
	}
}

// The keys of a list move its cursor by an entry, by a page and to either
// end, and never off the list. Any other key is left to the screen.
func TestAPagedListMovesByEntryAndByPage(t *testing.T) {
	const rows, n = 5, 12
	for _, c := range []struct {
		from int
		key  string
		to   int
	}{
		{0, "down", 1}, {0, "j", 1}, {3, "up", 2}, {3, "k", 2}, {0, "up", 0}, {11, "down", 11},
		{2, "pgdown", 5}, {2, "space", 5}, {7, "n", 10}, {11, "n", 11},
		{7, "pgup", 0}, {12 - 1, "b", 5}, {2, "b", 0},
		{4, "end", 11}, {4, "home", 0},
	} {
		got, ok := paged{cursor: c.from}.moved(c.key, rows, n)
		if !ok || got.cursor != c.to {
			t.Errorf("%s from %d: cursor %d, moved %v, want %d", c.key, c.from, got.cursor, ok, c.to)
		}
	}
	if at, ok := (paged{cursor: 3}).moved("f", rows, n); ok || at.cursor != 3 {
		t.Errorf("f: cursor %d, moved %v", at.cursor, ok)
	}
	if at, _ := (paged{}).moved("end", rows, 0); at.cursor != 0 {
		t.Errorf("end of an empty list: cursor %d", at.cursor)
	}
	p := paged{cursor: 7}.inView(rows)
	if p.top != 5 || p.pageNote(rows, n) != " • page 2 of 3 (n next, b back)" || p.pageNote(rows, 5) != "" {
		t.Errorf("top %d, note %q, one page %q", p.top, p.pageNote(rows, n), p.pageNote(rows, 5))
	}
}
