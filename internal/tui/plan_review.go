package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// PlanItem is one item of a plan as the review lists it. Its texts are fit
// for a terminal already: one line each, without control characters.
type PlanItem struct {
	Key, Action, Summary string
	// Calls says the item's action makes a call. LeftOut says why apply
	// makes none for it all the same: the decision saved for its user in
	// the user mappings, "defer" or "skip". It is empty for an item apply
	// takes as planned.
	Calls   bool
	LeftOut string
	// Since says how the item differs from the version before: "new",
	// "changed", or nothing for one that is as it was.
	Since string
	// Details are what else the plan knows of the item, a line each: what
	// it sends, what it waits for, what waits for it and what is said of it.
	// Full are the same with nothing left out, where Details name only the
	// first of a long list. It is nil where Details are everything.
	Details, Full []string
}

// runs reports whether apply makes a call for the item.
func (it PlanItem) runs() bool { return it.Calls && it.LeftOut == "" }

// MessageClass is what a message asks of the operator.
type MessageClass int

// The classes, the most urgent first: the order every list has them in.
const (
	// BlockerMessage must be fixed before apply can run.
	BlockerMessage MessageClass = iota
	// WarningMessage is accepted, with a reason, before apply runs.
	WarningMessage
	// ManualMessage is something the operator does by hand.
	ManualMessage
	// InformationMessage needs nothing done.
	InformationMessage
)

// messageClasses is how each class is named, for one message and for
// several, and the tone it has.
var messageClasses = [...]struct {
	one, many string
	tone      Tone
}{
	BlockerMessage:     {"blocker", "blockers", Bad},
	WarningMessage:     {"warning", "warnings", Caution},
	ManualMessage:      {"manual task", "manual tasks", Note},
	InformationMessage: {"information", "information", Muted},
}

// quantity is a count of messages of the class: "1 blocker", "2 warnings".
func (c MessageClass) quantity(n int) string {
	if n == 1 {
		return "1 " + messageClasses[c].one
	}
	return fmt.Sprintf("%d %s", n, messageClasses[c].many)
}

// PlanMessage is one message of a plan as the review lists it.
type PlanMessage struct {
	Class MessageClass
	// ID names the message in the plan, Code is its code alone, and About
	// is the key of the item it is about, empty for one about the whole
	// plan.
	ID, Code, About string
	Text            string
	// Todo says what the message asks of the operator.
	Todo string
	// Since says how the message differs from the version before: "new",
	// "changed", or nothing. Was says what it was where it changed, a line
	// each.
	Since string
	Was   []string
}

// PlanChange is one difference between the plan and the version before:
// an item or a message that was added, removed or changed.
type PlanChange struct {
	// Kind is "added", "removed" or "changed".
	Kind string
	// What is the item's key or the message's ID, and Is the item's action
	// or the message's class: as they are now, or were for one removed.
	What, Is string
	// Text is what the item does or the message says, now or when it was
	// removed, and Details how it changed, a line each.
	Text    string
	Details []string
	// Message says the change is of a message, not of an item.
	Message bool
}

// PlanReview is one plan version as the review shows it: what stands
// between the plan and apply, every item in the order apply takes them,
// every message, and what differs from the version before. Its texts are
// fit for a terminal already.
type PlanReview struct {
	// Title names the plan and where it goes.
	Title string
	// Made says when the plan was made and from which reads.
	Made string
	// ReadOnly says why nothing can be decided for this plan. It is empty
	// for the plan apply would run next.
	ReadOnly string
	// Preview says the plan is a preview, which apply never runs.
	Preview bool
	// Mappings says where the review of the plan's user mappings stands,
	// with the tone of something done or something to do. It is nil for a
	// plan without any.
	Mappings *Line
	// Apply is the command that applies this plan, as the operator types
	// it. It names the version: apply by itself takes the plan shown last,
	// which may be another.
	Apply string
	// Counts are the plan's items by step and action, as a table with its
	// column names first.
	Counts [][]string
	// Since is the version the plan is compared with, or 0 for the first,
	// and Changed says what differs from it, in words.
	Since   int
	Changed string
	// Reordered names what the plan holds in another order than that
	// version did: "the items", "the messages" or both. No entry of Changes
	// says so: they are what was added, removed or changed.
	Reordered string
	Items     []PlanItem
	Messages  []PlanMessage
	Changes   []PlanChange
}

// ReviewPlan shows a plan version on a screen of its own: a front page
// that says what stands between the plan and apply, and the plan's items,
// its messages and what changed since the version before, each a page at
// a time with the entry under the cursor in full. It returns once the
// operator leaves.
//
// It takes the whole screen while it is up: the alternate one, unless the
// menu already holds it. Where the terminal gets lines only, in accessible
// mode and on one that knows no escape sequences, it prints the front page
// and asks what to print next.
func ReviewPlan(ctx context.Context, in io.Reader, out io.Writer, color bool, r PlanReview) error {
	_, inMenu := out.(*teeTerminal)
	out = screen(out)
	if LinesOnly() {
		return accessiblePlanReview(ctx, in, out, color, r)
	}
	if inMenu {
		ClearScreen(out)
		defer ClearScreen(out)
	} else {
		defer FullScreen(out)()
	}
	_, err := tea.NewProgram(newPlanModel(NewTheme(true, color), r),
		tea.WithInput(in), tea.WithOutput(filtered(out)), tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrInterrupted) || (err != nil && ctx.Err() != nil) {
		return nil
	}
	return err
}

// planSection is one part of the plan review.
type planSection int

const (
	// overviewSection is the front page: what stands between the plan and
	// apply.
	overviewSection planSection = iota
	// itemsSection is every item, with the one under the cursor in detail.
	itemsSection
	// messagesSection is every message, the most urgent first.
	messagesSection
	// changesSection is what differs from the version before.
	changesSection
)

// The filters of the list of items. The list of messages has one for each
// class after its first, which shows every message.
const (
	everyEntry = iota
	// callingItems are the items apply makes a call for.
	callingItems
	// differingItems are the items that are new or changed since the
	// version before.
	differingItems
)

// planList is one of the review's lists: where it stands and what it
// shows.
type planList struct {
	paged
	// only narrows the list, as its section counts its filters: everyEntry
	// shows them all.
	only int
	// shown are the entries in the list, by their index.
	shown []int
	// detail is how many lines the details of an entry take at most at the
	// screen's width: the list keeps its place while the cursor moves.
	detail int
}

// current is the entry under the cursor, by its index, and false when the
// list is empty.
func (l planList) current() (int, bool) {
	if l.cursor < 0 || l.cursor >= len(l.shown) {
		return 0, false
	}
	return l.shown[l.cursor], true
}

// narrowed is the list showing those of its n entries that keep reports.
// The cursor stays on its entry, or goes to the next one still shown.
func (l planList) narrowed(n int, keep func(int) bool) planList {
	at, _ := l.current()
	l.shown, l.paged = nil, paged{}
	for i := range n {
		if keep(i) {
			l.shown = append(l.shown, i)
		}
	}
	l.cursor = max(len(l.shown)-1, 0)
	for pos, i := range l.shown {
		if i >= at {
			l.cursor = pos
			break
		}
	}
	return l
}

// planModel is the plan review on a screen. Like the menu, it is a program
// of its own that lays itself out for the size the terminal reports.
type planModel struct {
	theme   Theme
	plan    PlanReview
	section planSection
	// check is the line under the cursor of what stands before apply.
	check                    int
	items, messages, changes planList
	// query narrows the list of items to those that hold it.
	query string
	// searching says the keys are typed into a search, and typed is what
	// they have typed so far.
	searching bool
	typed     string
	notice    string // what the last key could not do
	// width and height are 0 until the terminal reports them.
	width, height int
	// keyWidth is the widest item key. calls is how many calls apply makes
	// for the plan, and leftOut how many more it would make had the user
	// mappings not left their users out.
	keyWidth, calls, leftOut int
	// full says the entry under the cursor is shown with nothing left out,
	// in place of its list, and scroll is the first of its lines on screen.
	full   bool
	scroll int
	done   bool
}

func newPlanModel(theme Theme, r PlanReview) planModel {
	m := planModel{theme: theme, plan: r}
	for _, it := range r.Items {
		m.keyWidth = max(m.keyWidth, lipgloss.Width(it.Key))
		switch {
		case it.runs():
			m.calls++
		case it.Calls:
			m.leftOut++
		}
	}
	every := func(int) bool { return true }
	m.items = m.items.narrowed(len(r.Items), every)
	m.messages = m.messages.narrowed(len(r.Messages), every)
	m.changes = m.changes.narrowed(len(r.Changes), every)
	return m.measured()
}

func (m planModel) Init() tea.Cmd { return nil }

func (m planModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m = m.measured()
	case tea.PasteMsg:
		if m.searching {
			m.typed += oneLine(msg.Content)
		}
	case tea.KeyPressMsg:
		m.notice = ""
		key := msg.String()
		switch {
		case key == "ctrl+c":
			m.done = true
		case m.searching:
			m = m.searchKey(key, msg.Text)
		case m.full:
			m = m.fullKey(key)
		case key == "q" || key == "esc":
			m.done = true
		case m.sectionOf(key) >= 0:
			m.section = planSection(m.sectionOf(key))
		default:
			m = m.sectionKey(key)
		}
		if m.done {
			return m, tea.Quit
		}
	}
	return m.inView(), nil
}

func (m planModel) View() tea.View { return tea.NewView(m.render()) }

// sections are the parts of the review, in the order of their keys: the
// first is 1.
func (m planModel) sections() []planSection {
	return []planSection{overviewSection, itemsSection, messagesSection, changesSection}
}

// sectionOf is the section a key opens, or -1 for a key that opens none.
func (m planModel) sectionOf(key string) int {
	all := m.sections()
	if len(key) != 1 || key[0] < '1' || int(key[0]-'1') >= len(all) {
		return -1
	}
	return int(all[key[0]-'1'])
}

// sectionKey takes a key of the section on screen: one that moves the
// cursor of its list, or one of its own.
func (m planModel) sectionKey(key string) planModel {
	if key == "d" && m.section != overviewSection {
		if list, _ := m.listOf(m.section); len(list.shown) == 0 {
			m.notice = "The list shows no entry."
			return m
		}
		m.full, m.scroll = true, 0
		return m
	}
	switch m.section {
	case itemsSection:
		if at, ok := m.items.moved(key, m.rows(itemsSection), len(m.items.shown)); ok {
			m.items.paged = at
			return m
		}
		return m.itemsKey(key)
	case messagesSection:
		if at, ok := m.messages.moved(key, m.rows(messagesSection), len(m.messages.shown)); ok {
			m.messages.paged = at
			return m
		}
		return m.messagesKey(key)
	case changesSection:
		if at, ok := m.changes.moved(key, m.rows(changesSection), len(m.changes.shown)); ok {
			m.changes.paged = at
			return m
		}
		return m.changesKey(key)
	}
	return m.overviewKey(key)
}

// planCheck is one line of what stands between the plan and apply.
type planCheck struct {
	tone Tone
	text string
	// open is what Enter does with the line under the cursor.
	open func(planModel) planModel
}

// count is how many messages of a class the plan has.
func (m planModel) count(class MessageClass) int {
	n := 0
	for _, msg := range m.plan.Messages {
		if msg.Class == class {
			n++
		}
	}
	return n
}

// checks are what stands between the plan and apply, in the order it is
// dealt with: the blockers, which only a new plan gets past, the user
// mappings, the warnings, and then apply itself. A preview has its
// blockers alone, and a plan nothing can be decided for has no apply.
func (m planModel) checks() []planCheck {
	said := func(notice string) func(planModel) planModel {
		return func(m planModel) planModel {
			m.notice = notice
			return m
		}
	}
	blockers, warnings := m.count(BlockerMessage), m.count(WarningMessage)
	checks := []planCheck{{Good, "No blockers", said("This plan has no blocker.")}}
	if blockers > 0 {
		checks[0] = planCheck{Bad, BlockerMessage.quantity(blockers) + " to fix, then plan again", func(m planModel) planModel {
			return m.showClass(BlockerMessage)
		}}
	}
	if m.plan.Preview {
		return checks
	}
	waiting := 0
	if l := m.plan.Mappings; l != nil {
		if l.Tone != Good {
			waiting++
		}
		// The command refuses a plan nothing can be decided for, or takes
		// another one: the line says why instead.
		how := "The user mappings are decided with plan review-mappings."
		if m.plan.ReadOnly != "" {
			how = m.plan.ReadOnly
		}
		checks = append(checks, planCheck{l.Tone, l.Text, said(how)})
	}
	if warnings > 0 {
		waiting++
		checks = append(checks, planCheck{Caution, WarningMessage.quantity(warnings) + " to accept", func(m planModel) planModel {
			return m.showClass(WarningMessage)
		}})
	}
	if m.plan.ReadOnly != "" {
		return checks
	}
	command := m.plan.Apply
	if command == "" {
		command = "apply"
	}
	apply := planCheck{Note, "Apply: " + m.callsWords(), said("Run '" + command + "' after leaving the review.")}
	switch {
	case blockers > 0:
		apply.tone, apply.text = Muted, apply.text+", once a new plan has no blocker"
	case waiting == 1:
		apply.tone, apply.text = Muted, apply.text+", after the line above"
	case waiting > 1:
		apply.tone, apply.text = Muted, apply.text+", after the lines above"
	}
	if apply.tone == Muted {
		apply.open = said("Apply comes after the lines above it.")
	}
	return append(checks, apply)
}

// callsWords say how many calls apply makes for the plan, and how many it
// leaves out because of what is saved for their users.
func (m planModel) callsWords() string {
	words := plural(m.calls, "call")
	if m.leftOut > 0 {
		words += fmt.Sprintf(", %d left out by the user mappings", m.leftOut)
	}
	return words
}

// fullKey takes a key while the entry under the cursor is shown in full:
// one that turns its lines, or one that goes back to its list. A section's
// key opens that section, as everywhere.
func (m planModel) fullKey(key string) planModel {
	width, _ := m.size()
	page := m.fullRoom()
	last := max(len(m.fullLines(width))-page, 0)
	switch key {
	case "up", "k":
		m.scroll--
	case "down", "j":
		m.scroll++
	case "pgup", "b":
		m.scroll -= page
	case "pgdown", "space", "n":
		m.scroll += page
	case "home":
		m.scroll = 0
	case "end":
		m.scroll = last
	case "esc", "d", "q", "enter":
		m.full = false
	default:
		if s := m.sectionOf(key); s >= 0 {
			m.full, m.section = false, planSection(s)
		}
	}
	m.scroll = max(min(m.scroll, last), 0)
	return m
}

func (m planModel) overviewKey(key string) planModel {
	checks := m.checks()
	switch key {
	case "up", "k":
		m.check--
	case "down", "j":
		m.check++
	case "home":
		m.check = 0
	case "end":
		m.check = len(checks) - 1
	case "enter":
		if m.check < len(checks) {
			m = checks[m.check].open(m)
		}
	}
	m.check = max(min(m.check, len(checks)-1), 0)
	return m
}

func (m planModel) itemsKey(key string) planModel {
	switch key {
	case "f", "tab":
		switch {
		case m.items.only == everyEntry:
			m.items.only = callingItems
		case m.items.only == callingItems && m.plan.Since > 0:
			m.items.only = differingItems
		default:
			m.items.only = everyEntry
		}
		m = m.narrowItems()
	case "/":
		m.searching, m.typed = true, m.query
	}
	return m
}

// narrowItems narrows the list of items by its filter and its search.
func (m planModel) narrowItems() planModel {
	query := strings.ToLower(m.query)
	m.items = m.items.narrowed(len(m.plan.Items), func(i int) bool {
		it := m.plan.Items[i]
		switch {
		case m.items.only == callingItems && !it.runs(), m.items.only == differingItems && it.Since == "":
			return false
		}
		return query == "" || strings.Contains(strings.ToLower(it.Key+" "+it.Action+" "+it.Summary), query)
	})
	return m
}

// showItem opens the list of items on the one with that key, which every
// filter and search gives way to. A key the plan does not have says so.
func (m planModel) showItem(key string) planModel {
	i := slices.IndexFunc(m.plan.Items, func(it PlanItem) bool { return it.Key == key })
	if i < 0 {
		m.notice = "That item is not in this plan."
		return m
	}
	m.section, m.query, m.items.only = itemsSection, "", everyEntry
	m = m.narrowItems()
	m.items.cursor = i
	return m
}

func (m planModel) messagesKey(key string) planModel {
	switch key {
	case "f", "tab":
		// The filter turns through the classes the plan has messages of.
		next := everyEntry
		for only := m.messages.only + 1; only <= len(messageClasses); only++ {
			if m.count(MessageClass(only-1)) > 0 {
				next = only
				break
			}
		}
		m.messages.only = next
		m = m.narrowMessages()
	case "enter":
		i, ok := m.messages.current()
		switch {
		case !ok:
		case m.plan.Messages[i].About == "":
			m.notice = "This message is about the whole plan, not about one item."
		default:
			m = m.showItem(m.plan.Messages[i].About)
		}
	}
	return m
}

// narrowMessages narrows the list of messages to the class of its filter.
func (m planModel) narrowMessages() planModel {
	m.messages = m.messages.narrowed(len(m.plan.Messages), func(i int) bool {
		return m.messages.only == everyEntry || int(m.plan.Messages[i].Class) == m.messages.only-1
	})
	return m
}

// showClass opens the list of messages on those of one class.
func (m planModel) showClass(class MessageClass) planModel {
	m.section, m.messages.only, m.messages.paged = messagesSection, int(class)+1, paged{}
	return m.narrowMessages()
}

// showMessage opens the list of messages on the one with that ID.
func (m planModel) showMessage(id string) planModel {
	i := slices.IndexFunc(m.plan.Messages, func(msg PlanMessage) bool { return msg.ID == id })
	if i < 0 {
		m.notice = "That message is not raised by this plan."
		return m
	}
	m.section, m.messages.only = messagesSection, everyEntry
	m = m.narrowMessages()
	m.messages.cursor = i
	return m
}

func (m planModel) changesKey(key string) planModel {
	if key != "enter" {
		return m
	}
	i, ok := m.changes.current()
	if !ok {
		return m
	}
	switch c := m.plan.Changes[i]; {
	case c.Kind == "removed":
		m.notice = "It is not in this plan anymore."
	case c.Message:
		m = m.showMessage(c.What)
	default:
		m = m.showItem(c.What)
	}
	return m
}

// searchKey takes a key typed into the search. Enter narrows the list to
// the items that hold what was typed, in their key or in what they do, and
// Enter on nothing shows every item again. Esc leaves the list as it was.
func (m planModel) searchKey(key, text string) planModel {
	switch key {
	case "enter":
		m.searching, m.query = false, strings.TrimSpace(m.typed)
		m = m.narrowItems()
		if len(m.items.shown) == 0 {
			m.notice = "No item matches: / and enter alone show every item again."
		}
	case "esc":
		m.searching = false
	case "backspace":
		if r := []rune(m.typed); len(r) > 0 {
			m.typed = string(r[:len(r)-1])
		}
	case "ctrl+u":
		m.typed = ""
	default:
		m.typed += oneLine(text)
	}
	return m
}

// oneLine is text that was typed or pasted as a line of the screen takes
// it. Its line breaks and every other control character, the eight-bit
// ones among them, become spaces: any of them could move the cursor or
// start an escape sequence. The invisible format characters, such as the
// ones that reverse the direction of the text after them, are removed, so
// the line reads as it is. The spaces stay as they were typed.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Cf, r):
			return -1
		case unicode.IsControl(r) || r == 0xFFFE || r == 0xFFFF:
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}

// inView turns each list to the page its cursor is on.
func (m planModel) inView() planModel {
	m.items.paged = m.items.inView(m.rows(itemsSection))
	m.messages.paged = m.messages.inView(m.rows(messagesSection))
	m.changes.paged = m.changes.inView(m.rows(changesSection))
	return m
}
