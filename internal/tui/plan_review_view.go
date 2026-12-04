package tui

import (
	"fmt"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
)

// planHead is how many lines every screen of the plan review starts with:
// the title, its rule, the sections and a free line.
const planHead = titleHead + 2

// size is the room the screen is laid out for.
func (m planModel) size() (width, height int) { return screenSize(m.width, m.height) }

// render is the screen as drawn, cut to what the terminal has room for.
// Once the review is over it is nothing, as the menu is.
func (m planModel) render() string {
	if m.done {
		return ""
	}
	width, height := m.size()
	return m.frame().drawn(width, height)
}

// frame is the section on screen, as laid out for the terminal's size.
func (m planModel) frame() frame {
	switch {
	case m.full:
		return m.renderFull()
	case m.section == itemsSection:
		return m.renderItems()
	case m.section == messagesSection:
		return m.renderMessages()
	case m.section == changesSection:
		return m.renderChanges()
	}
	return m.renderOverview()
}

// sectionName is a section as the line of sections names it, with how many
// entries it has where it is a list.
func (m planModel) sectionName(s planSection) string {
	switch s {
	case itemsSection:
		return fmt.Sprintf("Items %d", len(m.plan.Items))
	case messagesSection:
		return fmt.Sprintf("Messages %d", len(m.plan.Messages))
	case changesSection:
		if m.plan.Since == 0 {
			return "Changes"
		}
		return fmt.Sprintf("Changes %d", len(m.plan.Changes))
	}
	return "Overview"
}

// tabs is the line of sections, each after the key that opens it, with the
// one on screen marked as the selector of a decision is. A terminal too
// narrow for every name keeps the keys, and the name of the one on screen.
func (m planModel) tabs(width int) string {
	t := m.theme
	line := ""
	for _, short := range []bool{false, true} {
		var b strings.Builder
		for i, s := range m.sections() {
			label := strconv.Itoa(i + 1)
			if !short || s == m.section {
				label += " " + m.sectionName(s)
			}
			if s == m.section {
				b.WriteString(t.Paint(Note, "‹") + " " + t.Strong(label) + " " + t.Paint(Note, "›"))
			} else {
				b.WriteString("  " + label + "  ")
			}
		}
		if line = strings.TrimRight(b.String(), " "); lipgloss.Width(line) <= width {
			break
		}
	}
	return line
}

// sectionKeys names the keys that open a section, as the last line of every
// screen has them.
func (m planModel) sectionKeys() string {
	return fmt.Sprintf("1-%d section", len(m.sections()))
}

// framed is a section's lines as a screen: under the title and the
// sections, and above the notice and the keys. pin is the line of lines
// the cursor is on, or -1.
func (m planModel) framed(lines []string, pin int, notice, keys string) frame {
	width, _ := m.size()
	head := strings.Split(strings.TrimSuffix(titled(m.theme, m.plan.Title, "", width), "\n"), "\n")
	head = append(head, m.tabs(width), "")
	if pin >= 0 {
		pin += len(head)
	}
	f := footed(m.theme, width, append(head, lines...), pin, notice, keys, m.plan.Apply)
	f.head = planHead
	return f
}

// messageCounts is how many messages of each class the plan has, in words,
// the most urgent first.
func (m planModel) messageCounts() string {
	parts := make([]string, len(messageClasses))
	for c := range messageClasses {
		parts[c] = MessageClass(c).quantity(m.count(MessageClass(c)))
	}
	return strings.Join(parts, ", ")
}

// renderOverview is the front page: when the plan was made and from what,
// what stands between it and apply, what it holds, and what differs from
// the version before.
func (m planModel) renderOverview() frame {
	t, p := m.theme, m.plan
	width, _ := m.size()
	lines := strings.Split(wrap(p.Made, width), "\n")
	if p.ReadOnly != "" {
		lines = append(lines, wrappedLines(t, Caution, p.ReadOnly, width)...)
	}
	heading := "Before apply"
	if p.Preview {
		heading = "Before the preview is complete"
	}
	lines = append(lines, "", t.Strong(heading))
	pin := -1
	for i, c := range m.checks() {
		cursor, text := "  ", strings.Split(wrap(c.text, width-4), "\n")
		if i == m.check {
			cursor, pin = t.Paint(Note, ">")+" ", len(lines)
			for n := range text {
				text[n] = t.Strong(text[n])
			}
		}
		lines = append(lines, cursor+checkMark(t, c.tone)+" "+text[0])
		for _, more := range text[1:] {
			lines = append(lines, "    "+more)
		}
	}
	lines = append(lines, "", t.Strong("What the plan holds"))
	for _, l := range countsLines(p.Counts, width-2) {
		lines = append(lines, "  "+l)
	}
	lines = append(lines, strings.Split("  "+wrapUnder("Messages: "+m.messageCounts(), width-2, "  "), "\n")...)
	if p.Since > 0 {
		lines = append(lines, "", t.Strong(fmt.Sprintf("Since v%d", p.Since)))
		lines = append(lines, strings.Split("  "+wrapUnder(p.Changed, width-2, "  "), "\n")...)
	}
	return m.framed(lines, pin, m.notice, "↑/↓ move • enter open • "+m.sectionKeys()+" • q leave")
}

// checkMark is the mark of a line that says what stands between the plan
// and apply: done, to do, in the way, or not its turn yet.
func checkMark(t Theme, tone Tone) string {
	mark, ok := lineMarks[tone]
	if !ok {
		mark = MarkSkipped
	}
	if !t.Rich() {
		return mark
	}
	return t.Mark(tone, mark)
}

// countsLines are the plan's counts by step and action: as a table under
// the actions' names, or, in a terminal too narrow for it, in words, each
// step with the counts that are not zero.
func countsLines(rows [][]string, width int) []string {
	if len(rows) < 2 {
		return []string{"No items"}
	}
	table := countsTable(rows)
	fits := true
	for _, l := range table {
		fits = fits && lipgloss.Width(l) <= width
	}
	if fits || width <= 0 {
		return table
	}
	var lines []string
	for _, row := range rows[1:] {
		var parts []string
		for i, cell := range row {
			if i > 0 && i < len(rows[0]) && cell != "0" {
				parts = append(parts, cell+" "+rows[0][i])
			}
		}
		lines = append(lines, strings.Split(wrapUnder(row[0]+": "+strings.Join(parts, ", "), width, "  "), "\n")...)
	}
	return lines
}

// countsTable lays counts out under their names: the first column, which
// names what is counted, to the left, and every count to the right, under
// the end of its name.
func countsTable(rows [][]string) []string {
	var widths []int
	for _, row := range rows {
		for i, cell := range row {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], lipgloss.Width(cell))
		}
	}
	lines := make([]string, len(rows))
	for n, row := range rows {
		cells := make([]string, len(row))
		for i, cell := range row {
			gap := strings.Repeat(" ", widths[i]-lipgloss.Width(cell))
			if i == 0 {
				cells[i] = cell + gap
			} else {
				cells[i] = gap + cell
			}
		}
		lines[n] = strings.TrimRight(strings.Join(cells, "  "), " ")
	}
	return lines
}

const (
	// actionWidth is the room of an item's action: the longest is six
	// letters.
	actionWidth = 6
	// sinceWidth is the room of how an entry differs from the version
	// before, under the name of its column: "Since v12".
	sinceWidth = 9
	// kindWidth is the room of what happened to an entry since the version
	// before: "removed" and "changed" are the longest.
	kindWidth = 7
	// maxKeyWidth is the widest the column of the item keys gets: a longer
	// key is cut in the list and whole in the details.
	maxKeyWidth = 40
	// minSummaryWidth is the narrowest the column of what an entry does or
	// says is shown in. A terminal with less room shows the details alone.
	minSummaryWidth = 20
	// maxDetail is how many lines the details of an entry get where they
	// need them, however low the terminal. A taller one gives them up to
	// half of what the list and they share. What still does not fit is
	// shown in full on a screen of its own.
	maxDetail = 8
	// maxMeasured is the longest list whose entries are all laid out to
	// find how many lines their details need: that is done whenever the
	// terminal changes its size, and a plan can have tens of thousands of
	// items.
	maxMeasured = 1000
	// planListChrome are the lines of a list that are neither entries nor
	// details: the head, the counts, what is shown, a free line, the
	// columns' names, a free line above and under the details, and the
	// notice.
	planListChrome = planHead + 7
)

// listOf is the list of a section, and total how many entries it has
// before it is narrowed.
func (m planModel) listOf(s planSection) (list planList, total int) {
	switch s {
	case messagesSection:
		return m.messages, len(m.plan.Messages)
	case changesSection:
		return m.changes, len(m.plan.Changes)
	}
	return m.items, len(m.plan.Items)
}

// listKeys are the keys of a section's list, as its last line names them.
func (m planModel) listKeys(s planSection) string {
	end := " • " + m.sectionKeys() + " • q leave"
	switch {
	case s == messagesSection:
		return "↑/↓ message • enter its item • d in full • f filter" + end
	case s == changesSection:
		return "↑/↓ change • enter open it • d in full" + end
	case m.searching:
		return "enter search • esc back"
	}
	return "↑/↓ item • d in full • f filter • / search" + end
}

// fullKeys are the keys of an entry shown in full.
const fullKeys = "↑/↓ line • n next page • b page back • esc back to the list"

// room is how many entries a page of a section's list holds and how many
// lines the details under it get. It does not change while a filter
// narrows the list, so the details keep their place.
func (m planModel) room(s planSection) (rows, detail int) {
	width, height := m.size()
	list, total := m.listOf(s)
	keys := strings.Count(wrap(m.listKeys(s), width), "\n") + 1
	most := max(maxDetail, (height-planListChrome-keys)/2)
	return listRoom(height, planListChrome, keys, min(list.detail, most), total)
}

// fullRoom is how many lines of an entry shown in full a screen holds:
// what the head, the line that says where it stands, the free lines, the
// notice and the keys leave.
func (m planModel) fullRoom() int {
	width, height := m.size()
	keys := strings.Count(wrap(fullKeys, width), "\n") + 1
	return max(height-planHead-4-keys, 1)
}

func (m planModel) rows(s planSection) int {
	rows, _ := m.room(s)
	return rows
}

// measured is the model with the lines the details of each list need at
// the screen's width.
func (m planModel) measured() planModel {
	width, _ := m.size()
	m.items.detail = tallest(len(m.plan.Items), func(i int) int { return len(m.itemDetail(m.plan.Items[i], width, false)) })
	m.messages.detail = tallest(len(m.plan.Messages), func(i int) int { return len(m.messageDetail(m.plan.Messages[i], width)) })
	m.changes.detail = tallest(len(m.plan.Changes), func(i int) int { return len(m.changeDetail(m.plan.Changes[i], width)) })
	return m
}

// tallest is how many lines the details of an entry take at most. A list
// too long to lay every entry out for it gets maxDetail.
func tallest(n int, lines func(int) int) int {
	if n > maxMeasured {
		return maxDetail
	}
	most := 0
	for i := range n {
		most = max(most, lines(i))
	}
	return most
}

// listView is a list as its section lays it out: what stands above the
// entries, each entry on its line, and the entry under the cursor in full.
type listView struct {
	section planSection
	// counts says what the list holds, showing how it is narrowed, and
	// names are the names of its columns.
	counts, showing, names string
	// empty is what the list says when it shows no entry.
	empty  string
	line   func(i int, under bool) string
	detail func(i int) []string
}

// listLines are the lines of a list between the head and the foot, and
// the line the cursor is on, or -1.
func (m planModel) listLines(v listView) (lines []string, pin int) {
	t := m.theme
	width, _ := m.size()
	list, _ := m.listOf(v.section)
	rows, detail := m.room(v.section)
	showing := v.showing + list.pageNote(rows, len(list.shown))
	lines = []string{clip(v.counts, width), t.Paint(Muted, clip(showing, width)), "", t.Paint(Muted, clip(strings.TrimRight(v.names, " "), width))}
	pin = -1
	for n := list.top; n < list.top+rows; n++ {
		switch {
		case n < len(list.shown):
			if n == list.cursor {
				pin = len(lines)
			}
			lines = append(lines, v.line(list.shown[n], n == list.cursor))
		case n == 0:
			lines = append(lines, "  "+v.empty)
		default:
			lines = append(lines, "")
		}
	}
	var about []string
	if i, ok := list.current(); ok {
		about = fitted(t, v.detail(i), detail)
	}
	lines = append(lines, "")
	for n := range detail {
		if n < len(about) {
			lines = append(lines, about[n])
		} else {
			lines = append(lines, "")
		}
	}
	return lines, pin
}

// itemColumns is how wide the columns of the list of items are: the items'
// numbers, their keys, and what they do, which is 0 on a terminal with no
// room for it, and whether how they differ from the version before has a
// column.
func (m planModel) itemColumns(width int) (number, key, summary int, since bool) {
	number = len(strconv.Itoa(len(m.plan.Items)))
	key = max(min(m.keyWidth, maxKeyWidth), lipgloss.Width("Item"))
	since = m.plan.Since > 0
	fixed := 2 + number + 2 + 2 + actionWidth
	if since && width-fixed-key-2-sinceWidth < 0 {
		since = false
	}
	if since {
		fixed += 2 + sinceWidth
	}
	if summary = width - fixed - key - 2; summary < minSummaryWidth {
		summary = 0
	}
	return number, max(min(key, width-fixed), 1), summary, since
}

// actionTones are the tones of an action in the list: what makes no call
// draws the eye less, and what is left to the operator more.
var actionTones = map[string]Tone{"skip": Muted, "manual": Caution}

func (m planModel) renderItems() frame {
	t, p := m.theme, m.plan
	width, _ := m.size()
	v := listView{section: itemsSection, counts: plural(len(p.Items), "item"), showing: "Showing all items", empty: "No item to show."}
	if len(p.Items) > 0 {
		v.counts += fmt.Sprintf(" in the order apply takes them • %d make a call", m.calls)
		if m.leftOut > 0 {
			v.counts += fmt.Sprintf(", %d left out by the user mappings", m.leftOut)
		}
	}
	switch m.items.only {
	case callingItems:
		v.showing = "Showing only the items that make a call"
	case differingItems:
		v.showing = fmt.Sprintf("Showing only the items new or changed since v%d", p.Since)
	}
	if m.query != "" {
		v.showing += fmt.Sprintf(", matching %q", m.query)
	}
	number, keyWidth, summary, since := m.itemColumns(width)
	v.names = "  " + strings.Repeat(" ", number-1) + "#  " + pad("Item", keyWidth) + "  " + pad("Action", actionWidth)
	if summary > 0 {
		v.names += "  " + pad("What it does", summary)
	}
	if since {
		v.names += fmt.Sprintf("  Since v%d", p.Since)
	}
	v.line = func(i int, under bool) string {
		it := p.Items[i]
		cursor, key := "  ", pad(clip(it.Key, keyWidth), keyWidth)
		if under {
			cursor, key = t.Paint(Note, ">")+" ", t.Strong(key)
		}
		n := strconv.Itoa(i + 1)
		tone := actionTones[it.Action]
		if it.LeftOut != "" {
			// What apply does not do draws the eye as little as a skip.
			tone = Muted
		}
		line := cursor + strings.Repeat(" ", number-len(n)) + t.Paint(Muted, n) + "  " + key + "  " + t.Paint(tone, pad(it.Action, actionWidth))
		if summary > 0 {
			line += "  " + pad(clip(it.Summary, summary), summary)
		}
		if since {
			line += "  " + t.Paint(Note, it.Since)
		}
		return strings.TrimRight(line, " ")
	}
	v.detail = func(i int) []string { return m.itemDetail(p.Items[i], width, false) }
	lines, pin := m.listLines(v)
	if !m.searching {
		return m.framed(lines, pin, m.notice, m.listKeys(itemsSection))
	}
	// The search is typed where a notice would be, above the keys that end
	// it, so both stay on a terminal too short for the list.
	f := m.framed(lines, pin, "", m.listKeys(itemsSection))
	f.top = f.top[:len(f.top)-1]
	f.foot = append([]string{typedLine(t, "Search the items: ", m.typed, width)}, f.foot...)
	return f
}

// itemDetail is the item under the cursor: its key, which the list may
// have had to cut, what it does, and what else the plan knows of it. In
// full, it names everything where its details name the first of a long
// list.
func (m planModel) itemDetail(it PlanItem, width int, full bool) []string {
	head := it.Key + " • " + it.Action
	if it.LeftOut != "" {
		head += " • left out"
	}
	if it.Since != "" {
		head += fmt.Sprintf(" • %s since v%d", it.Since, m.plan.Since)
	}
	lines := strings.Split(m.theme.Strong(wrap(head, width)), "\n")
	lines = append(lines, strings.Split(wrap(it.Summary, width), "\n")...)
	details := it.Details
	if full && it.Full != nil {
		details = it.Full
	}
	for _, d := range details {
		lines = append(lines, strings.Split(wrap(d, width), "\n")...)
	}
	return lines
}

// fullLines are the lines of the entry under the cursor of the section on
// screen with nothing left out.
func (m planModel) fullLines(width int) []string {
	list, _ := m.listOf(m.section)
	i, ok := list.current()
	switch {
	case !ok:
		return nil
	case m.section == messagesSection:
		return m.messageDetail(m.plan.Messages[i], width)
	case m.section == changesSection:
		return m.changeDetail(m.plan.Changes[i], width)
	}
	return m.itemDetail(m.plan.Items[i], width, true)
}

// renderFull is the entry under the cursor on a screen of its own, with
// nothing left out: the details under a list have room for a few lines,
// and what an item sends or waits for can take many. It is turned a line
// or a page at a time.
func (m planModel) renderFull() frame {
	width, _ := m.size()
	lines, room := m.fullLines(width), m.fullRoom()
	top := max(min(m.scroll, len(lines)-room), 0)
	shown := lines[top:min(top+room, len(lines))]
	where := fmt.Sprintf("All of it: lines %d to %d of %d", top+1, top+len(shown), len(lines))
	if len(shown) == len(lines) {
		where = "All of it"
	}
	return m.framed(append([]string{m.theme.Paint(Muted, where), ""}, shown...), -1, m.notice, fullKeys)
}

// widest is the width of the widest of n texts, from least up to most.
func widest(n int, text func(int) string, least, most int) int {
	width := least
	for i := range n {
		width = max(width, lipgloss.Width(text(i)))
	}
	return min(width, most)
}

// wholePlan is what a message about no item is about.
const wholePlan = "the plan"

func (m planModel) renderMessages() frame {
	t, p := m.theme, m.plan
	width, _ := m.size()
	v := listView{section: messagesSection, counts: plural(len(p.Messages), "message") + ": " + m.messageCounts(),
		showing: "Showing all messages", empty: "The plan raises no message."}
	if only := m.messages.only; only != everyEntry {
		v.showing = "Showing only the " + messageClasses[only-1].many
	}
	about := func(msg PlanMessage) string {
		if msg.About == "" {
			return wholePlan
		}
		return msg.About
	}
	class := widest(len(p.Messages), func(i int) string { return messageClasses[p.Messages[i].Class].one }, lipgloss.Width("Class"), width)
	code := widest(len(p.Messages), func(i int) string { return p.Messages[i].Code }, lipgloss.Width("Message"), maxKeyWidth)
	aboutWidth := widest(len(p.Messages), func(i int) string { return about(p.Messages[i]) }, lipgloss.Width("About"), maxKeyWidth)
	// A terminal with no room for every column gives up what the message
	// says first, which the details have whole, then how it differs from
	// the version before, then what it is about.
	room := width - 2 - class - 2 - code
	if room < 2+aboutWidth {
		aboutWidth = 0
	} else {
		room -= 2 + aboutWidth
	}
	since := p.Since > 0 && room >= 2+sinceWidth
	if since {
		room -= 2 + sinceWidth
	}
	text := room - 2
	if text < minSummaryWidth {
		text = 0
	}
	code = max(min(code, width-2-class-2), 1)

	v.names = "  " + pad("Class", class) + "  " + pad("Message", code)
	if aboutWidth > 0 {
		v.names += "  " + pad("About", aboutWidth)
	}
	if text > 0 {
		v.names += "  " + pad("What it says", text)
	}
	if since {
		v.names += fmt.Sprintf("  Since v%d", p.Since)
	}
	v.line = func(i int, under bool) string {
		msg := p.Messages[i]
		cursor, name := "  ", pad(clip(msg.Code, code), code)
		if under {
			cursor, name = t.Paint(Note, ">")+" ", t.Strong(name)
		}
		line := cursor + t.Paint(messageClasses[msg.Class].tone, pad(messageClasses[msg.Class].one, class)) + "  " + name
		if aboutWidth > 0 {
			line += "  " + pad(clip(about(msg), aboutWidth), aboutWidth)
		}
		if text > 0 {
			line += "  " + pad(clip(msg.Text, text), text)
		}
		if since {
			line += "  " + t.Paint(Note, msg.Since)
		}
		return strings.TrimRight(line, " ")
	}
	v.detail = func(i int) []string { return m.messageDetail(p.Messages[i], width) }
	lines, pin := m.listLines(v)
	return m.framed(lines, pin, m.notice, m.listKeys(messagesSection))
}

// messageDetail is the message under the cursor in full: its ID, what it
// says, what it asks of the operator, and what it was in the version
// before where it changed.
func (m planModel) messageDetail(msg PlanMessage, width int) []string {
	head := msg.ID + " • " + messageClasses[msg.Class].one
	if msg.Since != "" {
		head += fmt.Sprintf(" • %s since v%d", msg.Since, m.plan.Since)
	}
	lines := strings.Split(m.theme.Strong(wrap(head, width)), "\n")
	lines = append(lines, strings.Split(wrap(msg.Text, width), "\n")...)
	for _, l := range append([]string{msg.Todo}, msg.Was...) {
		if l != "" {
			lines = append(lines, strings.Split(wrap(l, width), "\n")...)
		}
	}
	return lines
}

// kindTones are the tones of what happened to an entry since the version
// before.
var kindTones = map[string]Tone{"added": Good, "removed": Caution, "changed": Note}

func (m planModel) renderChanges() frame {
	t, p := m.theme, m.plan
	width, _ := m.size()
	if p.Since == 0 {
		first := "This is the first plan, so there is nothing to compare it with."
		if p.Preview {
			first = "This is the first contact preview, so there is nothing to compare it with."
		}
		return m.framed(strings.Split(wrap(first, width), "\n"), -1, m.notice, m.sectionKeys()+" • q leave")
	}
	if len(p.Changes) == 0 && p.Reordered != "" {
		// An empty list would say that nothing changed.
		only := fmt.Sprintf("Only the order changed since v%d: %s are in another order. Nothing was added, removed or changed.", p.Since, p.Reordered)
		return m.framed(strings.Split(wrap(only, width), "\n"), -1, m.notice, m.sectionKeys()+" • q leave")
	}
	v := listView{section: changesSection, counts: fmt.Sprintf("Since v%d: %s", p.Since, p.Changed),
		showing: "Showing every change", empty: fmt.Sprintf("Nothing changed since v%d.", p.Since)}
	what := widest(len(p.Changes), func(i int) string { return p.Changes[i].What }, lipgloss.Width("What"), maxKeyWidth)
	what = max(min(what, width-2-kindWidth-2), 1)
	text := width - 2 - kindWidth - 2 - what - 2
	if text < minSummaryWidth {
		text = 0
	}
	v.names = "  " + pad("Change", kindWidth) + "  " + pad("What", what)
	if text > 0 {
		v.names += "  What it does or says"
	}
	v.line = func(i int, under bool) string {
		c := p.Changes[i]
		cursor, name := "  ", pad(clip(c.What, what), what)
		if under {
			cursor, name = t.Paint(Note, ">")+" ", t.Strong(name)
		}
		line := cursor + t.Paint(kindTones[c.Kind], pad(c.Kind, kindWidth)) + "  " + name
		if text > 0 {
			line += "  " + clip(c.Text, text)
		}
		return strings.TrimRight(line, " ")
	}
	v.detail = func(i int) []string { return m.changeDetail(p.Changes[i], width) }
	lines, pin := m.listLines(v)
	return m.framed(lines, pin, m.notice, m.listKeys(changesSection))
}

// changeDetail is the change under the cursor in full: what changed and
// how, and what the item does or the message says now, or did when it was
// removed.
func (m planModel) changeDetail(c PlanChange, width int) []string {
	lines := strings.Split(m.theme.Strong(wrap(c.What+" • "+c.Is+" • "+c.Kind, width)), "\n")
	for _, d := range c.Details {
		lines = append(lines, strings.Split(wrap(d, width), "\n")...)
	}
	text := c.Text
	switch c.Kind {
	case "removed":
		text = "Was: " + text
	case "changed":
		text = "Now: " + text
	}
	return append(lines, strings.Split(wrap(text, width), "\n")...)
}

// fitted is the first lines of details that have room lines. Where they do
// not all fit, the last line says how many are left out.
func fitted(t Theme, lines []string, room int) []string {
	if len(lines) <= room {
		return lines
	}
	if room < 1 {
		return nil
	}
	return append(lines[:room-1:room-1], t.Paint(Muted, fmt.Sprintf("… %s more: d shows all of it", plural(len(lines)-room+1, "line"))))
}

// typedLine is what is being typed, after what it is for and before the
// mark of where the next letter goes. Of a text longer than the line, the
// end is on screen: that is where it is typed.
func typedLine(t Theme, label, typed string, width int) string {
	return t.Strong(label) + typedEnd(typed, max(width-lipgloss.Width(label)-1, 1)) + t.Paint(Note, "█")
}

// typedEnd is the end of a typed text that fits in room columns. A letter
// takes a column at least, so no more than room of them are looked at,
// however much was pasted.
func typedEnd(typed string, room int) string {
	r := []rune(typed)
	r = r[max(len(r)-room, 0):]
	for len(r) > 0 && lipgloss.Width(string(r)) > room {
		r = r[1:]
	}
	return string(r)
}
