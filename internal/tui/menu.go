package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
)

// MenuItem is one action in the menu.
type MenuItem struct {
	Key         string // returned when the item is chosen, for example "plan"
	Label       string // shown in the list, for example "Plan"
	Description string
}

// QuitKey is what Menu returns when the operator quits.
const QuitKey = "quit"

// Accessible reports whether the ACCESSIBLE environment variable asks for the
// screen-reader mode: numbered prompts that never redraw or clear the screen.
func Accessible() bool { return os.Getenv("ACCESSIBLE") != "" }

// DumbTerminal reports whether TERM names a terminal that knows no escape
// sequences. It cannot show a screen, a redrawn line, bold or color.
func DumbTerminal() bool { return os.Getenv("TERM") == "dumb" }

// LinesOnly reports whether the terminal gets numbered questions and lines
// that are never redrawn or cleared, not a screen: the accessible mode asks
// for that, and a terminal that knows no escape sequences can show nothing
// else. It is the one place that says so: the commands take their plain
// output from it, and so does everything here that would draw a screen.
func LinesOnly() bool { return Accessible() || DumbTerminal() }

// Line is one line of what the menu says about the workspace, above its
// actions.
type Line struct {
	Text string
	// Tone is what the line says about the workspace. On a screen it gets
	// the tone's mark and color.
	Tone Tone
	// Detail says the line belongs to the one above it, such as where to
	// look or what to choose next.
	Detail bool
}

// Plain is the line as the accessible mode prints it: a detail two spaces
// in, and no mark.
func (l Line) Plain() string {
	if l.Detail {
		return "  " + l.Text
	}
	return l.Text
}

// lineMarks are the marks of a line's tone. A line of another tone has none.
var lineMarks = map[Tone]string{Good: MarkGood, Caution: MarkCaution, Bad: MarkBad, Note: MarkNext}

// statusBlock lays the lines out for a screen: a column for the marks, the
// text beside it, and a detail further in. Each line wraps at width under
// its own start.
func statusBlock(t Theme, lines []Line, width int) string {
	var b strings.Builder
	for _, l := range lines {
		switch mark := lineMarks[l.Tone]; {
		case l.Text == "":
		case l.Detail:
			b.WriteString("    " + wrapUnder(l.Text, width-4, "    "))
		case mark != "":
			b.WriteString(Marked(t.Mark(l.Tone, mark), l.Text, width))
		default:
			b.WriteString("  " + wrapUnder(l.Text, width-2, "  "))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Menu shows a heading, status lines and the actions, and returns the Key of
// the chosen item, or QuitKey when the operator picks Quit or presses q, Esc
// or Ctrl+C. It draws where the cursor is; the caller puts the session on a
// full screen with FullScreen. Where the terminal gets lines only, it asks
// for a number.
func Menu(ctx context.Context, in io.Reader, out io.Writer, color bool, title string, status []Line, items []MenuItem, selected string) (string, error) {
	if LinesOnly() {
		return accessibleMenu(ctx, in, out, color, title, status, items, selected)
	}
	enableVirtualTerminal(screen(out))
	m := menuModel{theme: NewTheme(true, color), title: title, status: status,
		items: append(slices.Clone(items), MenuItem{Key: QuitKey, Label: "Quit"})}
	for i, it := range m.items {
		if it.Key == selected {
			m.cursor = i
		}
	}
	final, err := tea.NewProgram(m, tea.WithInput(in), tea.WithOutput(filtered(out)), tea.WithContext(ctx)).Run()
	switch {
	case errors.Is(err, tea.ErrInterrupted), err != nil && ctx.Err() != nil:
		return QuitKey, nil
	case err != nil:
		return "", err
	}
	if done, ok := final.(menuModel); ok && done.chosen != "" {
		return done.chosen, nil
	}
	return QuitKey, nil
}

// accessibleMenu prints the heading and the status, and then asks for the
// number of an action. Ctrl+C and the end of the input quit, as they quit
// the menu on a screen: neither is an answer, so neither may start the
// action the menu happens to propose. Only an empty line keeps that one.
func accessibleMenu(ctx context.Context, in io.Reader, out io.Writer, color bool, title string, status []Line, items []MenuItem, selected string) (string, error) {
	labels := 0
	for _, it := range items {
		labels = max(labels, len(it.Label))
	}
	options := make([]Option, 0, len(items)+1)
	for _, it := range items {
		options = append(options, Option{Key: it.Key, Label: fmt.Sprintf("%-*s  %s", labels, it.Label, it.Description)})
	}
	options = append(options, Option{Key: QuitKey, Label: "Quit"})

	if _, err := fmt.Fprintln(out, heading(title, color)); err != nil {
		return "", err
	}
	for _, line := range status {
		if _, err := fmt.Fprintln(out, line.Plain()); err != nil {
			return "", err
		}
	}
	choice, err := chooseByNumber(ctx, in, out, color, "Select:", options, selected)
	if errors.Is(err, ErrCanceled) {
		return QuitKey, nil
	}
	return choice, err
}

// menuModel is the menu on a screen. It is a program of its own, not a form:
// it lays the whole menu out again whenever the terminal's size changes, so
// every line wraps under its own start at any width, and the selected action
// is on the screen at any height, also when the terminal only reports its
// real size after the menu is up.
type menuModel struct {
	theme         Theme
	title         string
	status        []Line
	items         []MenuItem // the actions, with Quit last
	cursor        int
	width, height int    // 0 until the terminal reports them
	chosen        string // the Key of the chosen item, once one is
}

func (m menuModel) Init() tea.Cmd { return nil }

func (m menuModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.KeyPressMsg:
		switch msg.String() {
		case "up", "k", "shift+tab":
			m.cursor = max(m.cursor-1, 0)
		case "down", "j", "tab":
			m.cursor = min(m.cursor+1, len(m.items)-1)
		case "home":
			m.cursor = 0
		case "end":
			m.cursor = len(m.items) - 1
		case "enter":
			m.chosen = m.items[m.cursor].Key
			return m, tea.Quit
		case "q", "esc", "ctrl+c":
			m.chosen = QuitKey
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m menuModel) View() tea.View { return tea.NewView(m.render()) }

// minDescriptionWidth is the narrowest column an action's description is
// shown in. A terminal with less room shows the actions' names alone.
const minDescriptionWidth = 20

// render is the menu as drawn. Once an action is chosen it is one line that
// names it, so the action's output starts at the top of the screen; after
// Quit it is nothing.
func (m menuModel) render() string {
	t, width := m.theme, m.width
	if width <= 0 {
		width = fallbackWidth
	}
	// The last column stays free: some terminals move to the next line as
	// soon as it is written in.
	width--
	switch m.chosen {
	case "":
	case QuitKey:
		return ""
	default:
		return t.Strong(m.title) + t.Paint(Muted, " › ") + m.items[m.cursor].Label + "\n\n"
	}

	var b strings.Builder
	b.WriteString(t.Strong(m.title) + "\n" + t.Paint(Muted, strings.Repeat("─", lipgloss.Width(m.title))) + "\n\n")
	b.WriteString(statusBlock(t, m.status, width) + "\n")
	labels := 0
	for _, it := range m.items {
		labels = max(labels, lipgloss.Width(it.Label))
	}
	room := width - 2 - labels - 2
	// The selected action is on the lines from start up to end.
	var start, end int
	for i, it := range m.items {
		cursor, label, tone := "  ", it.Label, Muted
		if i == m.cursor {
			cursor, label, tone = t.Paint(Note, ">")+" ", t.Strong(label), Plain
			start = strings.Count(b.String(), "\n")
		}
		line := cursor + label
		if it.Description != "" && room >= minDescriptionWidth {
			// A description too long for the line goes on under itself,
			// not under the action's name. Each of its lines is painted on
			// its own: painted as a block, the shorter ones would be
			// filled out with spaces.
			line += strings.Repeat(" ", labels-lipgloss.Width(it.Label))
			for n, part := range strings.Split(wrap(it.Description, room), "\n") {
				if n > 0 {
					line += "\n" + strings.Repeat(" ", 2+labels)
				}
				line += "  " + t.Paint(tone, part)
			}
		}
		b.WriteString(line + "\n")
		if i == m.cursor {
			end = strings.Count(b.String(), "\n")
		}
	}
	b.WriteString("\n" + t.Paint(Muted, "↑/↓ move • enter choose • q quit") + "\n")
	return m.fit(b.String(), start, end)
}

// titleLines is how many lines the title takes at the top of the menu:
// itself, its rule and the free line under them.
const titleLines = 3

// fit is what a terminal of the model's height gets of view, which is the
// whole menu with the selected action on its lines from start up to end. A
// terminal with room for all of it gets all of it. Of a longer view
// bubbletea draws the last lines only, and the selected action can be above
// those: Enter would then start an action the operator cannot see. So the
// menu never takes more lines than the terminal has. The line break after
// its last line goes first, then the title: they say the least. Where that
// is not enough, the terminal gets the part of the menu the cursor is in:
// from the status down if the selected action fits there, and otherwise
// moved down just as far as that action needs, with the first line of what
// follows it, which shows that the list goes on. As much of the status as
// there is room for stays above the action.
func (m menuModel) fit(view string, start, end int) string {
	lines := strings.Split(strings.TrimSuffix(view, "\n"), "\n")
	// What follows a view's last line break counts as a line of it.
	if m.height <= 0 || len(lines) < m.height {
		return view
	}
	if len(lines) > m.height {
		lines, start, end = lines[titleLines:], start-titleLines, end-titleLines
	}
	if m.cursor == len(m.items)-1 {
		// Under the last action come the keys.
		end = len(lines) - 1
	}
	top := max(min(start, end-m.height+1), 0)
	return strings.Join(lines[top:min(top+m.height, len(lines))], "\n")
}

// heading is the title with a rule under it, in bold when asked: a terminal
// cannot show a larger font.
func heading(title string, bold bool) string {
	rule := strings.Repeat("─", lipgloss.Width(title))
	if bold {
		title = lipgloss.NewStyle().Bold(true).Render(title)
	}
	return title + "\n" + rule
}

// formTheme is how every prompt and the menu's actions look: the theme's
// tones in the terminal's own colors, so a form matches the output around
// it, or no color at all.
func formTheme(color bool) huh.Theme {
	return huh.ThemeFunc(func(isDark bool) *huh.Styles {
		s := huh.ThemeBase(isDark)
		if !color {
			return s
		}
		paint := func(st lipgloss.Style, tone Tone) lipgloss.Style { return st.Foreground(toneColors[tone]) }
		f := &s.Focused
		f.Base = f.Base.BorderForeground(toneColors[Muted])
		f.Card = f.Base
		f.Title = f.Title.Bold(true)
		f.NoteTitle = f.NoteTitle.Bold(true)
		f.Description = paint(f.Description, Muted)
		f.ErrorIndicator, f.ErrorMessage = paint(f.ErrorIndicator, Bad), paint(f.ErrorMessage, Bad)
		f.SelectSelector = paint(f.SelectSelector, Note)
		f.NextIndicator, f.PrevIndicator = paint(f.NextIndicator, Note), paint(f.PrevIndicator, Note)
		f.TextInput.Prompt = paint(f.TextInput.Prompt, Note)
		f.TextInput.Placeholder = paint(f.TextInput.Placeholder, Muted)

		s.Blurred = s.Focused
		s.Blurred.Base = s.Blurred.Base.BorderStyle(lipgloss.HiddenBorder())
		s.Blurred.Card = s.Blurred.Base
		s.Blurred.Title = s.Blurred.Title.Bold(false)
		s.Blurred.TextInput.Prompt = paint(s.Blurred.TextInput.Prompt, Muted)
		s.Group.Title, s.Group.Description = s.Focused.Title, s.Focused.Description
		return s
	})
}

// terminalFile is what bubbletea looks for to treat its output as a terminal:
// with it, bubbletea switches the terminal to raw mode and reads its size.
type terminalFile interface {
	io.ReadWriteCloser
	Fd() uintptr
}

// filteredTerminal keeps the terminal's file for bubbletea and passes every
// write through the filter.
type filteredTerminal struct {
	terminalFile
	filter *keyboardProtocolFilter
}

func (t *filteredTerminal) Write(p []byte) (int, error) { return t.filter.Write(p) }

// filtered wraps out in the keyboard-protocol filter, keeping it recognizable
// as a terminal when it is one; otherwise bubbletea would draw nothing.
func filtered(out io.Writer) io.Writer {
	f := &keyboardProtocolFilter{w: out}
	if tf, ok := out.(terminalFile); ok {
		return &filteredTerminal{terminalFile: tf, filter: f}
	}
	return f
}

// keyboardProtocolFilter drops the sequences that switch the terminal's
// enhanced keyboard reporting on and off: Kitty's push (CSI > n u), pop
// (CSI < n u) and query (CSI ? u), and xterm's modifyOtherKeys (CSI > 4 ; n m).
// It also drops mode queries (CSI ? n $ p). bubbletea always sends them, and
// terminals that do not know them, such as the one in IntelliJ, print a stray
// '<' or '$'. Without an answer, bubbletea assumes the optional modes are off,
// and the menu needs only plain keys.
type keyboardProtocolFilter struct {
	w       io.Writer
	pending []byte // an escape sequence split across writes
}

func (f *keyboardProtocolFilter) Write(p []byte) (int, error) {
	data := append(f.pending, p...)
	f.pending = nil
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if data[i] != 0x1b {
			out = append(out, data[i])
			continue
		}
		n, complete := keyboardSequenceLen(data[i:])
		if !complete {
			f.pending = append([]byte(nil), data[i:]...)
			break
		}
		if n > 0 {
			i += n - 1
			continue
		}
		out = append(out, data[i])
	}
	if _, err := f.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

// keyboardSequenceLen returns the length of a keyboard-protocol sequence at
// the start of b, 0 if b starts with any other escape, and complete=false if
// b ends before it can tell.
func keyboardSequenceLen(b []byte) (n int, complete bool) {
	if len(b) < 3 {
		return 0, len(b) >= 2 && b[1] != '['
	}
	if b[1] != '[' || (b[2] != '>' && b[2] != '<' && b[2] != '?') {
		return 0, true
	}
	for j := 3; j < len(b); j++ {
		c := b[j]
		switch {
		case c >= '0' && c <= '9', c == ';':
			continue
		case c == 'u':
			return j + 1, true
		case c == '$' && b[2] == '?':
			if j+1 == len(b) {
				return 0, false
			}
			if b[j+1] == 'p' {
				return j + 2, true
			}
			return 0, true
		case c == 'm' && b[2] == '>' && strings.HasPrefix(string(b[3:j]), "4"):
			return j + 1, true
		default:
			return 0, true
		}
	}
	return 0, false
}
