package tui

import (
	"strings"
	"testing"
)

// Where the output is not a terminal, the theme adds nothing: a script, a
// log file and a screen reader get exactly the words.
func TestThemeAddsNothingOutsideATerminal(t *testing.T) {
	for _, th := range []Theme{{}, NewTheme(false, true)} {
		if got := th.Paint(Bad, "failed") + th.Strong("Checks") + th.Mark(Good, MarkGood); got != "failedChecks" {
			t.Errorf("%+v: %q", th, got)
		}
		if th.Rich() {
			t.Errorf("%+v is rich", th)
		}
	}
}

// With --no-color a terminal still gets the marks, and no color sequence.
func TestThemeWithoutColorKeepsTheMarks(t *testing.T) {
	th := NewTheme(true, false)
	if got := th.Mark(Caution, MarkCaution) + th.Paint(Caution, " warning") + th.Strong("!"); got != "! warning!" {
		t.Errorf("%q", got)
	}
	colored := NewTheme(true, true)
	for _, s := range []string{colored.Paint(Good, "ok"), colored.Mark(Bad, MarkBad), colored.Strong("Plan")} {
		if !strings.Contains(s, "\x1b[") {
			t.Errorf("no color sequence in %q", s)
		}
	}
	if got := colored.Paint(Plain, "plain") + colored.Paint(Good, ""); got != "plain" {
		t.Errorf("plain text or nothing was painted: %q", got)
	}
}

// Columns are as wide as their widest cell, whatever color the cells have.
// The last one wraps under itself at the terminal's edge, and where the
// terminal leaves it too little room, a cell that does not fit goes under
// its row instead.
func TestColumns(t *testing.T) {
	th := NewTheme(true, true)
	rows := [][]string{
		{th.Mark(Good, MarkGood) + " Site", th.Paint(Good, "ok"), "acme.atlassian.net"},
		{th.Mark(Caution, MarkCaution) + " Org admin", th.Paint(Caution, "warning"), "the account is in the organization, but no API shows whether it is an org admin: make sure it is"},
		{"- Clock", "not checked", ""},
	}
	for width, want := range map[int][]string{
		90: {
			"  ✓ Site       ok           acme.atlassian.net",
			"  ! Org admin  warning      the account is in the organization, but no API shows whether",
			"                            it is an org admin: make sure it is",
			"  - Clock      not checked",
		},
		60: {
			"  ✓ Site       ok           acme.atlassian.net",
			"  ! Org admin  warning",
			"      the account is in the organization, but no API shows",
			"      whether it is an org admin: make sure it is",
			"  - Clock      not checked",
		},
		// No width, or one with no room to wrap in at all, leaves the row whole.
		0: {
			"  ✓ Site       ok           acme.atlassian.net",
			"  ! Org admin  warning      the account is in the organization, but no API shows whether it is an org admin: make sure it is",
			"  - Clock      not checked",
		},
		30: {
			"  ✓ Site       ok           acme.atlassian.net",
			"  ! Org admin  warning      the account is in the organization, but no API shows whether it is an org admin: make sure it is",
			"  - Clock      not checked",
		},
	} {
		got := strings.Split(strings.TrimRight(escapeRe.ReplaceAllString(Columns(rows, "  ", width), ""), "\n"), "\n")
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("width %d: got:\n%s\nwant:\n%s", width, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}

	// Without color and width, the layout is the plain one scripts get.
	plain := Columns([][]string{{"Site", "ok", "acme"}, {"Org admin", "warning", ""}}, "  ", 0)
	if want := "  Site       ok       acme\n  Org admin  warning\n"; plain != want {
		t.Errorf("plain: %q, want %q", plain, want)
	}
	if got := Columns(nil, "  ", 80); got != "" {
		t.Errorf("no rows: %q", got)
	}
}

// A marked line that wraps goes on under its first word, so the marks of the
// lines above and below it stay in a column of their own.
func TestMarked(t *testing.T) {
	line := "Stored in the OS keychain: PagerDuty API key and org API key."
	for width, want := range map[int]string{
		0:  "✓ " + line,
		40: "✓ Stored in the OS keychain: PagerDuty\n  API key and org API key.",
	} {
		if got := Marked(MarkGood, line, width); got != want {
			t.Errorf("width %d: got %q, want %q", width, got, want)
		}
	}
	if got := Marked("", line, 40); got != line {
		t.Errorf("no mark: %q", got)
	}
}

// Prose breaks between words at the terminal's width, and is left alone
// where the width is not known.
func TestWrap(t *testing.T) {
	line := "Review files: ~/jsm-ops-migrator/artifacts/plans/v1 (plan.md lists every call)."
	if got := Wrap(line, 0); got != line {
		t.Errorf("no width: %q", got)
	}
	if got, want := Wrap(line, 60), "Review files: ~/jsm-ops-migrator/artifacts/plans/v1 (plan.md\nlists every call)."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The tool's own name and paths hold hyphens, and a line never breaks after
// one: a name cut in two reads as two words.
func TestWrapKeepsHyphenatedNamesWhole(t *testing.T) {
	line := "See ~/jsm-ops-migrator/artifacts/plans/v1/risk-queue.md, then choose Plan again"
	if got, want := Wrap(line, 60), "See ~/jsm-ops-migrator/artifacts/plans/v1/risk-queue.md,\nthen choose Plan again"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := Wrap("jsm-ops-migrator only reads with it", 20), "jsm-ops-migrator\nonly reads with it"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// A path longer than the line breaks after a slash, not inside a name.
	path := "Record: /private/var/folders/a-long-name/another-long-name/workspace"
	if got, want := Wrap(path, 40), "Record: /private/var/folders/\na-long-name/another-long-name/workspace"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A line that fits is printed as it is. One that has to wrap gives the
// command it names a line of its own, without the quotes and however long
// it is: the terminal wraps it, so a copy of it is one line, where a line
// break of ours would make two commands of it.
func TestALineThatWrapsGivesItsCommandALineOfItsOwn(t *testing.T) {
	command := `jsm-ops-migrator --workspace "/home/sam/acme corp/ws" resume`
	line := "Next: run '" + command + "' to continue where it stopped"
	for _, width := range []int{0, 103, 200} {
		if got, want := Marked("→", line, width, command), "→ "+line; got != want {
			t.Errorf("width %d: got %q, want %q", width, got, want)
		}
	}
	want := "→ Next: run\n    " + command + "\n  to continue where it stopped"
	for _, width := range []int{40, 60, 80, 102} {
		if got := Marked("→", line, width, command); got != want {
			t.Errorf("width %d: got %q, want %q", width, got, want)
		}
	}
	// What is not named as a command is prose, and wraps as before.
	if got := Marked("→", line, 60); strings.Contains(got, command) {
		t.Errorf("the line was not wrapped as prose: %q", got)
	}
	// Without a mark there is no screen, and nothing wraps.
	if got := Marked("", line, 60, command); got != line {
		t.Errorf("without a mark: %q", got)
	}
}

// The words after a command start a line of their own, without the comma
// or the space that joined them to it, and a full stop alone is left out.
// A line can name more than one command.
func TestTheWordsAroundACommandWrapAsProse(t *testing.T) {
	approve := "jsm-ops-migrator plan approve-mappings --version 1 --csv reviewed.csv"
	got := Wrap("Review ~/jsm-ops-migrator/artifacts/plans/v1/mapping.csv, then run '"+approve+"', where reviewed.csv is your reviewed copy.", 50, approve)
	want := "Review\n~/jsm-ops-migrator/artifacts/plans/v1/mapping.csv,\nthen run\n  " + approve + "\nwhere reviewed.csv is your reviewed copy."
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := Wrap("Then run '"+approve+"'.", 40, approve), "Then run\n  "+approve; got != want {
		t.Errorf("a full stop after the command: got %q, want %q", got, want)
	}
	review := "jsm-ops-migrator plan review-mappings"
	got = Marked("→", "Next: run '"+review+"' to review the user mappings here, or fill in a copy of mapping.csv and approve it with '"+approve+"'", 60, review, approve)
	want = "→ Next: run\n    " + review + "\n  to review the user mappings here, or fill in a copy of\n  mapping.csv and approve it with\n    " + approve
	if got != want {
		t.Errorf("two commands: got %q, want %q", got, want)
	}
	// Of the lines of a text, only one that names a command and does not
	// fit is laid out around it.
	text := "Run 20261201 of plan v1: 1 of 2 items done.\nThen run '" + review + "' to go on.\nRecord: ~/jsm-ops-migrator/artifacts/runs/20261201/run.md (with run.json and mapping.csv beside it)."
	want = "Run 20261201 of plan v1: 1 of 2 items done.\nThen run '" + review + "' to go on.\nRecord: ~/jsm-ops-migrator/artifacts/runs/20261201/run.md\n(with run.json and mapping.csv beside it)."
	if got := Wrap(text, 60, review); got != want {
		t.Errorf("a text of several lines: got %q, want %q", got, want)
	}
}

// A command is whole at every width, in a marked line, in a text and in a
// table: on one line where the line has room for it, and on its own where
// lines scroll. No other line is longer than the terminal.
func TestACommandIsNeverBroken(t *testing.T) {
	for _, command := range []string{
		"jsm-ops-migrator apply",
		"jsm-ops-migrator plan approve-mappings --version 1 --csv reviewed.csv",
		`jsm-ops-migrator --workspace "/home/sam/acme corp/ws" resume`,
		`jsm-ops-migrator --workspace '/home/sam/sam'\''s $5' plan approve-mappings --version 1 --csv reviewed.csv`,
	} {
		line := "Next: review ~/jsm-ops-migrator/artifacts/plans/v1/plan.md, then run '" + command + "' to go on, where reviewed.csv is your reviewed copy"
		for width := 20; width <= 200; width++ {
			for name, got := range map[string]string{
				"Marked": Marked("→", line, width, command),
				"Wrap":   Wrap(line, width, command),
			} {
				if !strings.Contains(got, command) {
					t.Fatalf("%s at %d columns broke %s:\n%s", name, width, command, got)
				}
				for _, l := range strings.Split(got, "\n") {
					if len([]rune(l)) > width && strings.TrimSpace(l) != command {
						t.Fatalf("%s at %d columns: a line of prose is longer than the terminal:\n%s", name, width, got)
					}
				}
			}
		}
	}
	// A table cannot give a command a line of its own, so it keeps it whole
	// in its cell while the cell has room for it.
	skip := "jsm-ops-migrator resume --skip-create"
	rows := [][]string{{"warning", "teams/PT1/create_without_receipt",
		"The journal has no successful response for this create attempt. If you verify that no object was made, pass item key \"teams/PT1\" to '" + skip + "' after 10:42."}}
	broken := 0
	for width := 90; width <= 200; width++ {
		if got := Columns(rows, "  ", width, skip); !strings.Contains(got, "'"+skip+"'") {
			t.Fatalf("a table at %d columns broke the command:\n%s", width, got)
		}
		if !strings.Contains(Columns(rows, "  ", width), "'"+skip+"'") {
			broken++
		}
	}
	if broken == 0 {
		t.Error("no width breaks the command where it is not named, so this test shows nothing")
	}
}
