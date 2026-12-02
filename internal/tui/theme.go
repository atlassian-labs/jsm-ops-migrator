package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
)

// Tone is what a word or a mark says about the thing beside it. Every screen
// colors by tone, never by a color of its own, so a warning looks the same in
// the checks, the plan and the run.
type Tone int

const (
	// Plain is text as the terminal shows it.
	Plain Tone = iota
	// Good is something that worked or is done.
	Good
	// Caution is something the operator should look at.
	Caution
	// Bad is something that failed or stops the command.
	Bad
	// Note is something to know that needs nothing done.
	Note
	// Muted is detail that should not draw the eye.
	Muted
)

// The marks that go with a tone. They never stand alone: the word they mark
// is always printed too, so the meaning does not depend on a symbol or its
// color.
const (
	MarkGood    = "✓"
	MarkCaution = "!"
	MarkBad     = "✗"
	MarkMissing = "?"
	MarkSkipped = "-"
	MarkNext    = "→"
)

// The basic terminal colors, not fixed ones: the terminal's own palette
// decides the shade, so they stay readable on a light and on a dark
// background.
var toneColors = map[Tone]color.Color{
	Good:    lipgloss.Green,
	Caution: lipgloss.Yellow,
	Bad:     lipgloss.Red,
	Note:    lipgloss.Cyan,
	Muted:   lipgloss.BrightBlack,
}

// Theme dresses text for a terminal. The zero Theme is for everything that
// is not one, a pipe, a file or a screen reader: it adds nothing, so they
// get exactly the words.
type Theme struct{ rich, color bool }

// NewTheme returns the theme of a command's output. rich says the output is
// a terminal that can take marks and redrawn lines, and color that it may be
// colored too.
func NewTheme(rich, color bool) Theme { return Theme{rich: rich, color: rich && color} }

// Rich reports whether the output takes marks and redrawn lines.
func (t Theme) Rich() bool { return t.rich }

// Paint colors s by tone.
func (t Theme) Paint(tone Tone, s string) string {
	c, ok := toneColors[tone]
	if !t.color || !ok || s == "" {
		return s
	}
	return lipgloss.NewStyle().Foreground(c).Render(s)
}

// Strong makes s stand out, as a heading does.
func (t Theme) Strong(s string) string {
	if !t.color || s == "" {
		return s
	}
	return lipgloss.NewStyle().Bold(true).Render(s)
}

// Mark returns the mark in its tone's color, or nothing when the output
// takes no marks, so a caller can always put it in front of the words.
func (t Theme) Mark(tone Tone, mark string) string {
	if !t.rich {
		return ""
	}
	return t.Paint(tone, mark)
}

// Columns lays rows out as columns two spaces apart, each as wide as its
// widest cell, after indent. The last column takes what is left of width. A
// cell too long for it wraps there, its further lines starting under its
// first; where what is left is too narrow to read in, the cell goes on the
// lines under its row instead, across the whole width. A width of 0 leaves
// every row on one line. Cells may be painted: their width is what the
// terminal shows. commands are held as wrap holds them: a table has no
// line to give one of its own.
func Columns(rows [][]string, indent string, width int, commands ...string) string {
	var widths []int
	for _, row := range rows {
		for i, cell := range row[:max(len(row)-1, 0)] {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], lipgloss.Width(cell))
		}
	}
	var b strings.Builder
	for _, row := range rows {
		if len(row) == 0 {
			b.WriteString("\n")
			continue
		}
		line := indent
		for i, cell := range row[:len(row)-1] {
			line += cell + strings.Repeat(" ", widths[i]-lipgloss.Width(cell)) + "  "
		}
		last := row[len(row)-1]
		// The columns before the last one of this row may be fewer than the
		// widest row's, so the last cell starts where this row's cells end.
		start := lipgloss.Width(line)
		under := indent + "    "
		switch room := width - start; {
		case width <= 0 || lipgloss.Width(last) <= room:
		case room >= minColumnWidth:
			last = wrapUnder(last, room, strings.Repeat(" ", start), commands...)
		case width-len(under) >= minColumnWidth:
			line = strings.TrimRight(line, " ") + "\n" + under
			last = wrapUnder(last, width-len(under), under, commands...)
		}
		b.WriteString(strings.TrimRight(line+last, " ") + "\n")
	}
	return b.String()
}

// wrapUnder wraps s at width, each line after the first starting with margin.
func wrapUnder(s string, width int, margin string, commands ...string) string {
	return strings.ReplaceAll(wrap(s, width, commands...), "\n", "\n"+margin)
}

// heldHyphen and heldSpace stand in for a hyphen and a space that the
// wrapping underneath must not break at.
const heldHyphen, heldSpace = "\u2011", "\ue000"

// wrap breaks s between words at width. The wrapping underneath also breaks
// after a hyphen, which cuts the tool's own name and most paths in two, so
// the hyphens stand in as non-breaking ones while it runs. A word longer
// than the line, as a path can be, has to break somewhere: then every slash
// is a place to, which reads better than a cut in the middle of a name.
//
// A command is not prose: copied with a line break in it, it is two commands
// to the shell that takes it, and the first runs alone. So each of commands,
// where it stands in single quotes in s, is not broken while a line has room
// for it.
func wrap(s string, width int, commands ...string) string {
	for _, c := range commands {
		if quoted := "'" + c + "'"; lipgloss.Width(quoted) <= width {
			s = strings.ReplaceAll(s, quoted, strings.ReplaceAll(quoted, " ", heldSpace))
		}
	}
	breakpoints := ""
	for _, word := range strings.Fields(s) {
		if lipgloss.Width(word) > width {
			breakpoints = "/"
			break
		}
	}
	s = lipgloss.Wrap(strings.ReplaceAll(s, "-", heldHyphen), width, breakpoints)
	return strings.NewReplacer(heldHyphen, "-", heldSpace, " ").Replace(s)
}

// commandIndent sets a command that has a line of its own apart from the
// words around it.
const commandIndent = "  "

// laid wraps s at width as wrapUnder does, for lines that scroll: lines the
// terminal may wrap by itself, which a table and a menu cannot leave to it.
// A line of s that fits stays as it is. One that does not, and names some of
// commands in single quotes, is laid out around them: each command takes a
// line of its own, without the quotes and however long it is, so that the
// terminal wraps it and a copy of it is still one line. The words before
// and after it wrap as prose does.
func laid(s string, width int, margin string, commands []string) string {
	if at, _ := nextCommand(s, commands); at < 0 {
		return wrapUnder(s, width, margin)
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if at, _ := nextCommand(line, commands); at >= 0 && lipgloss.Width(line) > width {
			lines[i] = aroundCommands(line, width, margin, commands)
		} else {
			lines[i] = wrapUnder(line, width, margin, commands...)
		}
	}
	return strings.Join(lines, "\n"+margin)
}

// aroundCommands is line with each of its commands on a line of its own.
// What joined the words after a command to it, a space or a comma, has no
// place at the start of their line, and a full stop alone has none at all.
func aroundCommands(line string, width int, margin string, commands []string) string {
	var out []string
	for {
		at, command := nextCommand(line, commands)
		words := line
		if at >= 0 {
			words = line[:at]
		}
		if len(out) > 0 {
			words = strings.TrimLeft(words, " ,")
		}
		if words = strings.TrimRight(words, " "); strings.Trim(words, ".") != "" {
			out = append(out, wrapUnder(words, width, margin))
		}
		if at < 0 {
			return strings.Join(out, "\n"+margin)
		}
		out = append(out, commandIndent+command)
		line = line[at+len(command)+2:]
	}
}

// nextCommand finds the first of commands that s names in single quotes:
// where its opening quote is, or -1, and the command. Of two that start at
// the same place the longer is the one s names.
func nextCommand(s string, commands []string) (at int, command string) {
	at = -1
	for _, c := range commands {
		i := strings.Index(s, "'"+c+"'")
		if i >= 0 && (at < 0 || i < at || i == at && len(c) > len(command)) {
			at, command = i, c
		}
	}
	return at, command
}

// Marked is line, one line without its line break, with mark before it.
// Where it wraps at width, its further lines start under its first word, not
// under the mark, so the marks of several lines stay a column of their own.
// Without a mark it is line alone. commands are the commands line tells the
// operator to run, which laid keeps whole.
func Marked(mark, line string, width int, commands ...string) string {
	if mark == "" {
		return line
	}
	gap := lipgloss.Width(mark) + 1
	if width > gap {
		line = laid(line, width-gap, strings.Repeat(" ", gap), commands)
	}
	return mark + " " + line
}

// Wrap breaks a line of prose between words at the terminal's width, so a
// path or a name in it is not cut where the terminal happens to end. A width
// of 0 leaves it as it is. commands are the commands s tells the operator to
// run, which laid keeps whole.
func Wrap(s string, width int, commands ...string) string {
	if width <= 0 {
		return s
	}
	return laid(s, width, "", commands)
}

// minColumnWidth is the narrowest a wrapped column may be: below it the text
// would run down the screen a few words a line, with its long names cut in
// two.
const minColumnWidth = 40
