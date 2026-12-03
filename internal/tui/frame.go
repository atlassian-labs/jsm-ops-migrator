package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
)

// fallbackHeight is the height assumed for a terminal that does not tell
// its own, as fallbackWidth is its width.
const fallbackHeight = 24

// screenSize is the room a full screen is laid out for in a terminal that
// reports width and height, 0 where it reports none. The last column and
// the last line stay free: some terminals move on as soon as they are
// written in.
func screenSize(width, height int) (int, int) {
	if width <= 0 {
		width = fallbackWidth
	}
	if height <= 0 {
		height = fallbackHeight
	}
	return width - 1, height - 1
}

// frame is a full screen in two parts. The foot is what the keys of the
// moment answer to: a notice or a question, and the keys themselves. A
// terminal with fewer lines than the screen keeps it, and the top gives
// way: a question whose keys still work must not be the part that is cut.
type frame struct {
	top, foot []string
	// pin is the line of top that the cursor is on, which stays too, or -1.
	pin int
	// head is how many lines the top starts with that say what the screen
	// is: the title and what goes with it. They leave together.
	head int
}

// lines are the frame's lines for a terminal with room for height of them.
// The end of the top goes first, down to the line under the cursor, and
// then its start. A terminal without room for the foot gets the start of
// it, which is the question.
func (f frame) lines(height int) []string {
	foot := f.foot[:min(len(f.foot), max(height, 0))]
	top, room := f.top, max(height-len(foot), 0)
	if len(top) > room {
		start := max(f.pin+1-room, 0)
		if start > 0 && start < f.head {
			// The rule goes with its title.
			start = f.head
		}
		top = top[start:min(start+room, len(top))]
	}
	return append(slices.Clone(top), foot...)
}

// whole is the frame as a terminal with room for all of it shows it.
func (f frame) whole() string {
	return strings.Join(f.lines(len(f.top)+len(f.foot)), "\n")
}

// drawn is the frame as a terminal with room for width columns and height
// lines gets it. One with fewer lines than the frame gets what fits of it,
// the foot first, and one too narrow for a word gets its lines cut: a line
// past the terminal's end would scroll the screen away under the cursor.
func (f frame) drawn(width, height int) string {
	lines := f.lines(height)
	view := strings.Join(lines, "\n")
	for _, l := range lines {
		if lipgloss.Width(l) > width {
			return lipgloss.NewStyle().MaxWidth(width).Render(view)
		}
	}
	return view
}

// footed ends a frame with a free line, the notice and the keys. An empty
// notice keeps its line while there is room, so the keys stay in place when
// one comes: it is a line of the top then. A notice longer than the line
// takes the lines it needs, as the keys do: it can name a command to run,
// which is of no use cut short. Each of commands that the notice names in
// quotes stays on one line while a line has room for it, as wrap has it.
func footed(t Theme, width int, top []string, pin int, notice, keys string, commands ...string) frame {
	f := frame{top: append(top, ""), pin: pin, head: titleHead}
	if notice == "" {
		f.top = append(f.top, "")
	} else {
		f.foot = append(f.foot, strings.Split(paintLines(t, Caution, wrap(notice, width, commands...)), "\n")...)
	}
	f.foot = append(f.foot, wrappedLines(t, Muted, keys, width)...)
	return f
}

// titleHead is how many lines titled takes: the title and its rule.
const titleHead = 2

// titled is a screen's title, with what the screen is about after it, and
// a rule under both.
func titled(t Theme, title, about string, width int) string {
	title = clip(title, width)
	plain := title
	title = t.Strong(title)
	if about != "" {
		about = clip(about, max(width-lipgloss.Width(plain)-3, 1))
		title += t.Paint(Muted, " › ") + about
		plain += " › " + about
	}
	return title + "\n" + t.Paint(Muted, strings.Repeat("─", min(lipgloss.Width(plain), width))) + "\n"
}

// wrappedLines is s as lines of width columns at most, each painted by
// tone.
func wrappedLines(t Theme, tone Tone, s string, width int) []string {
	return strings.Split(paintLines(t, tone, wrap(s, width)), "\n")
}

// paintLines colors each line of s by tone. Painted as one block, the
// shorter lines would be filled out with spaces.
func paintLines(t Theme, tone Tone, s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = t.Paint(tone, l)
	}
	return strings.Join(lines, "\n")
}

// maxPageRows is how many entries a page of a list holds at most: a page
// is read as a whole, and a longer one is not.
const maxPageRows = 20

// minListRows is how many entries a list shows at least. A terminal too
// low for them and the details of the one under the cursor shows less of
// the details.
const minListRows = 3

// listRoom is how many entries a page of a list holds, and how many lines
// the details under it get, in a terminal with room for height lines. fixed
// are the lines of the screen that are neither, but for the keys, which
// take keys lines. The details get the lines they want while the list keeps
// minListRows. A page is as long as the terminal has room for, up to
// maxPageRows, and no longer than the list of all n entries.
func listRoom(height, fixed, keys, wanted, n int) (rows, detail int) {
	free := height - fixed - keys
	detail = max(min(wanted, free-minListRows), 0)
	return max(min(free-detail, maxPageRows, n), 1), detail
}

// paged is where a list that is shown a page at a time stands.
type paged struct {
	// cursor is the entry under the cursor and top the first one on screen,
	// both as positions in the list.
	cursor, top int
}

// moved is p after key in a list of n entries shown rows to a page, and
// whether key is one that moves the cursor. A page key goes to the first
// entry of the page it turns to, and the last page has no next one.
func (p paged) moved(key string, rows, n int) (paged, bool) {
	switch key {
	case "up", "k":
		p.cursor--
	case "down", "j":
		p.cursor++
	case "pgup", "b":
		p.cursor = (p.cursor/rows - 1) * rows
	case "pgdown", "space", "n":
		if next := (p.cursor/rows + 1) * rows; next < n {
			p.cursor = next
		}
	case "home":
		p.cursor = 0
	case "end":
		p.cursor = n - 1
	default:
		return p, false
	}
	return p.within(n), true
}

// within keeps the cursor on an entry of a list of n.
func (p paged) within(n int) paged {
	p.cursor = max(min(p.cursor, n-1), 0)
	return p
}

// inView turns the list to the page the cursor is on.
func (p paged) inView(rows int) paged {
	p.top = max(p.cursor, 0) / rows * rows
	return p
}

// pageNote says which page of a list of n entries is shown and which keys
// turn it. It is empty for a list that fits on one.
func (p paged) pageNote(rows, n int) string {
	pages := (n + rows - 1) / rows
	if pages < 2 {
		return ""
	}
	return fmt.Sprintf(" • page %d of %d (n next, b back)", p.top/rows+1, pages)
}
