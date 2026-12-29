package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// PlanItem is one item of a plan as the review lists it. Its texts are fit
// for a terminal already: one line each, without control characters.
type PlanItem struct {
	Key, Action, Summary string
	// SummaryDetails expand what the item does, and are searchable with the summary.
	SummaryDetails []string
	// Calls says the item's action makes a call.
	Calls bool
	// Since says how the item differs from the version before: "new",
	// "changed", or nothing for one that is as it was.
	Since string
	// Details are what else the plan knows of the item, a line each: what
	// it sends, what it waits for, what waits for it and what is said of it.
	// Full are the same with nothing left out, where Details name only the
	// first of a long list. It is nil where Details are everything.
	Details, Full []string
	// User is which of the review's users the item is decided with,
	// counting from 1: the user it proposes a mapping for, or the one whose
	// accept its call waits for. It is 0 for an item no user decides.
	User int
	// Waits says the item's call is made only for a user who is accepted in
	// the user mappings that are saved: apply makes none for a user they
	// defer or skip.
	Waits bool
}

func (it PlanItem) detailLines(full bool) []string {
	details := it.Details
	if full && it.Full != nil {
		details = it.Full
	}
	return slices.Concat(it.SummaryDetails, details)
}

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
	// Reason is why a warning is accepted, as it is saved for apply. It is
	// empty for a warning nobody accepted yet, and for every other class.
	Reason string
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
	// Users are the plan's user mappings, to decide as ReviewMappings has
	// them decided. It is nil for a plan without any. OpenUsers opens the
	// review on them.
	Users     *Review
	OpenUsers bool
	// UsersReadOnly says why the user mappings cannot be decided for a plan
	// that an earlier version of the tool made, whatever else can be: no
	// command decides them either. Such a plan without saved ones is a
	// plan nothing can review them for, and its line says so.
	UsersReadOnly string
	// SaveUsers records the decisions for every user, in the users' order,
	// and returns what it recorded in a sentence. The review keeps the
	// decisions on screen when it fails, and says why. An error that is a
	// Recorded says they were recorded all the same: the review then has
	// them as saved. It runs while the screen is up, so it writes nothing
	// to the terminal.
	SaveUsers func(ctx context.Context, choices []ReviewChoice) (string, error)
	// Options are what a plan is made with now, which the form for a new
	// plan starts from. OptionsNote is what the operator should know about
	// them that the form cannot change, such as a setting the environment
	// sets for every command.
	Options     PlanOptions
	OptionsNote string
	// Enables are the staged schedules the plan on screen only verifies.
	// A new plan can enable the ones the operator chooses in the form.
	Enables []ScheduleEnable
	// ServiceChoices names the operator's choices about services that a
	// new plan is made with, as the flags that set them. The form has no
	// field for them, so it says them beside its settings: a choice made
	// for the plan on screen must not reach the new plan unseen. It is
	// empty where the new plan is given none.
	ServiceChoices string
	// NoPlan says why no new plan can be made now, as while a run is
	// unfinished: plan would refuse, so the form is not offered, and what
	// it would save is not saved.
	NoPlan string
	// Accept saves the reason a warning is accepted with, where apply reads
	// it, and returns the reasons the plan's warnings are accepted with
	// from then on, by the ID of their message: the one it saved, as it was
	// saved, and those of the other warnings as they are where apply reads
	// them, which someone may have changed since the review opened. The
	// review keeps what was typed out of the plan when it fails, and says
	// why. Like SaveUsers, it writes nothing to the terminal.
	Accept func(ctx context.Context, id, reason string) (map[string]string, error)
	// Refused says why apply would stop at the plan's acceptance file as
	// it is, whatever reasons it is completed with, in a sentence: it is
	// one apply refuses, or it is missing, which Missing says. Such a file
	// accepts no warning, and each warning says so until Accept has saved
	// a reason, which writes the file anew.
	Refused string
	Missing bool
	// Restore writes that file anew, with every warning and the reasons
	// that count, and returns them as Accept does. Apply needs the file
	// for a plan without a warning too, so while Refused says something
	// the front page has a line for it that stands before apply, and
	// Enter on it writes the file. It is nil for a plan nothing is decided
	// for.
	Restore func(ctx context.Context) (map[string]string, error)
}

// Recorded is the error of a SaveUsers that recorded the decisions and
// failed after that, as on a receipt that could not be written. Apply goes
// by them from then on, so the review has them as saved, and says the
// error for what is still to do.
type Recorded struct{ Err error }

func (e Recorded) Error() string { return e.Err.Error() }
func (e Recorded) Unwrap() error { return e.Err }

// What the operator asks for on the way out of a review.
const (
	// NextApply is to apply the plan: nothing stands before it anymore.
	NextApply = "apply"
	// NextPlan is to read both accounts and plan again.
	NextPlan = "plan"
)

// PlanOutcome is how a review ended.
type PlanOutcome struct {
	// Next is what the operator asked for on the way out, NextApply or
	// NextPlan, and empty for one who just left.
	Next string
	// Plan is what the new plan is to be made with, for NextPlan.
	Plan PlanOptions
}

// ReviewPlan shows a plan version on a screen of its own: a front page
// that says what stands between the plan and apply, and the plan's items,
// its messages and what changed since the version before, each a page at
// a time with the entry under the cursor in full. The plan's user mappings
// are decided in a section of their own, and its warnings accepted among
// its messages, each with a reason typed there. Both are saved from the
// screen, as often as the operator likes. It returns once the operator
// leaves, with what the operator asked for on the way out: the front page
// offers to apply the plan once nothing stands before that, and to plan
// again.
//
// It takes the whole screen while it is up: the alternate one, unless the
// menu already holds it. Where the terminal gets lines only, in accessible
// mode and on one that knows no escape sequences, it prints the front page
// and asks what to print next.
func ReviewPlan(ctx context.Context, in io.Reader, out io.Writer, color bool, r PlanReview) (PlanOutcome, error) {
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
	// A save runs beside the screen, with a context of its own: Ctrl+C is a
	// key here, and the one way to call a save off that does not come back.
	saving, stop := context.WithCancel(ctx)
	defer stop()
	saves := &saveGate{}
	m := newPlanModel(NewTheme(true, color), r)
	m.stop = stop
	m.start = func(save func(context.Context) tea.Msg) tea.Cmd {
		return func() tea.Msg {
			// Counted here, where the save starts: the program drops a
			// command it never gets to run, and a count made when the key
			// was pressed would then be waited on for good.
			if !saves.enter() {
				return nil
			}
			defer saves.leave()
			return save(saving)
		}
	}
	final, err := tea.NewProgram(m, tea.WithInput(in), tea.WithOutput(filtered(out)), tea.WithContext(ctx)).Run()
	// The screen is gone, however it went. A save still under way is called
	// off, and the review returns only once it is back, so nothing is still
	// writing when the command closes what it wrote to. One that has not
	// started by now never does.
	stop()
	saves.close()
	switch {
	case errors.Is(err, tea.ErrInterrupted), err != nil && ctx.Err() != nil:
		return PlanOutcome{}, nil
	case err != nil:
		return PlanOutcome{}, err
	}
	if left, ok := final.(planModel); ok {
		return left.outcome(), nil
	}
	return PlanOutcome{}, nil
}

// saveGate counts the saves under way beside a screen, and lets none start
// once the screen is gone.
type saveGate struct {
	mu     sync.Mutex
	closed bool
	saves  sync.WaitGroup
}

// enter counts a save that is starting. It reports false once the gate is
// closed: the save must not start.
func (g *saveGate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.saves.Add(1)
	return true
}

func (g *saveGate) leave() { g.saves.Done() }

// close lets no further save start, and returns once those under way are
// back.
func (g *saveGate) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.saves.Wait()
}

// outcome is what the operator asked for on the way out.
func (m planModel) outcome() PlanOutcome {
	out := PlanOutcome{Next: m.next}
	if m.next == NextPlan {
		out.Plan = m.options
	}
	return out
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
	// usersSection is the plan's user mappings, to decide and save.
	usersSection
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
	// typing says what the keys are typed into, and typed is what they have
	// typed so far.
	typing int
	typed  string
	notice string // what the last key could not do
	// enableAt is the schedule under the cursor among those the form
	// offers to enable.
	enableAt int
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
	// next is what the operator asked for on the way out.
	next string
	// restoring says a line of the front page asked for the acceptance
	// file to be written anew: the key that opened it starts the save.
	restoring bool
	// planning says the front page shows the form a new plan is asked for
	// with: options are its settings as they stand, and field the one
	// under the cursor.
	planning bool
	options  PlanOptions
	field    int

	// users is the review of the plan's user mappings, a screen of its own
	// inside this one, and hasUsers says the plan has any.
	users    reviewModel
	hasUsers bool
	// saving says what a save under way is recording. The keys pressed and
	// the texts pasted meanwhile wait in pending, and are taken once it is
	// done.
	saving  string
	pending []tea.Msg
	// leaving says Ctrl+C was pressed during a save: the review leaves as
	// soon as the save has come back.
	leaving bool
	// said is what the last save came to: what it recorded, or why it
	// could not.
	said Line
	// start runs a save beside the screen, and stop calls one off. Both
	// are set by ReviewPlan; a model without them runs a save as it is.
	start func(save func(context.Context) tea.Msg) tea.Cmd
	stop  func()
}

// What the keys are typed into.
const (
	notTyping = iota
	// typingSearch is a search of the items.
	typingSearch
	// typingReason is the reason the warning under the cursor is accepted
	// with.
	typingReason
)

// saveDone is what a save came to: what it recorded, in a sentence, or why
// it could not. keep makes the screen show what was recorded.
type saveDone struct {
	note string
	err  error
	keep func(planModel) planModel
}

func newPlanModel(theme Theme, r PlanReview) planModel {
	m := planModel{theme: theme, plan: r}
	for _, it := range r.Items {
		m.keyWidth = max(m.keyWidth, lipgloss.Width(it.Key))
	}
	every := func(int) bool { return true }
	m.items = m.items.narrowed(len(r.Items), every)
	m.messages = m.messages.narrowed(len(r.Messages), every)
	m.changes = m.changes.narrowed(len(r.Changes), every)
	if r.Users != nil {
		m.hasUsers, m.users = true, newReviewModel(theme, *r.Users)
		m.users.outer, m.users.locked = m.sectionKeys(), m.usersLocked()
		if r.OpenUsers {
			m.section = usersSection
		}
	}
	return m.counted().measured()
}

// left is why apply makes no call for an item whose action calls, or
// nothing for one it runs: the decision saved for the user the call waits
// for, "defer" or "skip". It goes by what is saved, as apply does, and not
// by what the screen shows of a decision still to save.
func (m planModel) left(it PlanItem) string {
	if !it.Calls || !it.Waits || it.User < 1 || it.User > len(m.users.review.Users) {
		return ""
	}
	if saved := m.users.review.Users[it.User-1].Saved.Decision; saved == Defer || saved == Skip {
		return saved
	}
	return ""
}

// runs reports whether apply makes a call for the item.
func (m planModel) runs(it PlanItem) bool { return it.Calls && m.left(it) == "" }

// counted is the model with apply's calls counted as what is saved for the
// users leaves them: once when the review opens, and after every save.
func (m planModel) counted() planModel {
	m.calls, m.leftOut = 0, 0
	for _, it := range m.plan.Items {
		switch {
		case m.runs(it):
			m.calls++
		case it.Calls:
			m.leftOut++
		}
	}
	return m
}

// locked says why no decision can be saved for the plan, in a line short
// enough for a notice. It is empty for the plan apply would run next.
func (m planModel) locked() string {
	switch {
	case m.plan.ReadOnly != "":
		return "Nothing can be decided for this plan: the Overview says why."
	case m.count(BlockerMessage) > 0:
		return "This plan has a blocker: decisions are for the plan that follows its fix."
	}
	return ""
}

// usersLocked says why no user mapping can be decided: what locked says,
// or what holds for the user mappings alone.
func (m planModel) usersLocked() string {
	if why := m.locked(); why != "" {
		return why
	}
	return m.plan.UsersReadOnly
}

func (m planModel) Init() tea.Cmd { return nil }

func (m planModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m = m.measured()
		// The users' review lays itself out under its own title alone: the
		// line of sections and the free line under it are this screen's.
		if m.hasUsers {
			next, _ := m.users.Update(tea.WindowSizeMsg{Width: msg.Width, Height: msg.Height - (planHead - titleHead)})
			m.users = next.(reviewModel)
		}
	case tea.PasteMsg:
		if m.saving != "" {
			// It waits with the keys around it, for the place they put it.
			m.pending = append(slices.Clone(m.pending), msg)
			return m, nil
		}
		m = m.pasted(msg.Content)
	case saveDone:
		return m.saved(msg)
	case tea.KeyPressMsg:
		if m.saving != "" {
			// A save is under way: Ctrl+C calls it off, and every other key
			// waits for its end, as it would at a prompt that is busy. The
			// keys are copied first: a model Update returned earlier keeps
			// its own.
			if msg.String() == "ctrl+c" {
				m.leaving = true
				if m.stop != nil {
					m.stop()
				}
			} else {
				m.pending = append(slices.Clone(m.pending), msg)
			}
			return m, nil
		}
		var cmd tea.Cmd
		if m, cmd = m.key(msg); cmd != nil {
			return m, cmd
		}
		if m.done {
			return m, tea.Quit
		}
	}
	return m.inView(), nil
}

// key takes one key press. It returns a command when the key started a
// save.
func (m planModel) key(msg tea.KeyPressMsg) (planModel, tea.Cmd) {
	// What the last key could not do is said until the next one, in
	// whatever section that one is pressed.
	m.notice, m.said, m.users.notice = "", Line{}, ""
	key := msg.String()
	switch {
	case key == "ctrl+c":
		m.done = true
	case m.typing != notTyping:
		return m.typeKey(key, msg.Text)
	case m.full:
		m = m.fullKey(key)
	case m.planning:
		m = m.optionsKey(key, msg.Text)
	case m.section == usersSection && (m.users.mode != listMode || m.sectionOf(key) < 0):
		// Every key but those that open a section is the users' review's,
		// and while it asks or chooses, those are too.
		return m.usersKey(msg)
	case key == "q" || key == "esc":
		if m.hasUsers && m.users.changed() > 0 {
			// The question is asked where the decisions it is about are.
			m.section, m.users.mode = usersSection, leaveMode
		} else {
			m.done = true
		}
	case m.sectionOf(key) >= 0:
		m.section = planSection(m.sectionOf(key))
	default:
		m = m.sectionKey(key)
	}
	if m.restoring {
		// The line of the acceptance file was opened.
		m.restoring = false
		return m.restore()
	}
	return m, nil
}

// restore writes the plan's acceptance file anew, where apply would stop
// at the one there or at its absence.
func (m planModel) restore() (planModel, tea.Cmd) {
	restore := m.plan.Restore
	return m.save("Writing the acceptance file", func(ctx context.Context) saveDone {
		reasons, err := restore(ctx)
		return saveDone{"Wrote the acceptance file anew.", err, func(m planModel) planModel {
			m.plan.Messages = accepted(m.plan.Messages, reasons)
			m.plan.Refused, m.plan.Missing = "", false
			return m.measured()
		}}
	})
}

// usersKey gives a key to the users' review. When it ends there with a
// save, the decisions are saved and the review goes on; when it ends
// without one, the operator left.
func (m planModel) usersKey(msg tea.KeyPressMsg) (planModel, tea.Cmd) {
	next, _ := m.users.Update(msg)
	m.users = next.(reviewModel)
	if !m.users.done {
		return m, nil
	}
	if !m.users.saved {
		m.done = true
		return m, nil
	}
	m.users.done, m.users.saved, m.users.mode = false, false, listMode
	if m.plan.SaveUsers == nil {
		m.said = Line{Tone: Bad, Text: "The decisions cannot be saved from here."}
		return m, nil
	}
	save, choices := m.plan.SaveUsers, m.users.final()
	return m.save("Saving the decisions for "+plural(len(choices), "user"), func(ctx context.Context) saveDone {
		note, err := save(ctx, choices)
		// Saved for the decisions the save was started with: a key cannot
		// have changed them since, as every key waited.
		return saveDone{note, err, func(m planModel) planModel {
			m.users = m.users.kept()
			// The calls are apply's by what is saved, which just changed,
			// and with them which items the list of those that call shows.
			return m.counted().narrowItems()
		}}
	})
}

// save starts a save beside the screen, which says what is being saved
// until it is back.
func (m planModel) save(what string, run func(context.Context) saveDone) (planModel, tea.Cmd) {
	m.saving = what
	if m.start == nil {
		return m, func() tea.Msg { return run(context.Background()) }
	}
	return m, m.start(func(ctx context.Context) tea.Msg { return run(ctx) })
}

// saved takes what a save came to, and then the keys that were pressed
// while it ran, in their order.
func (m planModel) saved(res saveDone) (tea.Model, tea.Cmd) {
	m.saving = ""
	switch {
	case errors.As(res.err, new(Recorded)):
		// Recorded, with something left to do: the screen goes by what is
		// saved, as apply does, and says what is left.
		m.said = Line{Tone: Bad, Text: capitalized(oneLine(res.err.Error()))}
		m = res.keep(m)
	case res.err != nil:
		m.said = Line{Tone: Bad, Text: "Not saved: " + oneLine(res.err.Error())}
	default:
		m.said = Line{Tone: Good, Text: oneLine(res.note)}
		m = res.keep(m)
	}
	if m.leaving {
		m.done = true
		return m, tea.Quit
	}
	pending := m.pending
	m.pending = nil
	for i, msg := range pending {
		said := m.said
		var cmd tea.Cmd
		switch msg := msg.(type) {
		case tea.PasteMsg:
			m = m.pasted(msg.Content)
		case tea.KeyPressMsg:
			m, cmd = m.key(msg)
		}
		if cmd != nil {
			// Another save: the keys after it wait for that one.
			m.pending = pending[i+1:]
			return m.inView(), cmd
		}
		if m.done {
			return m, tea.Quit
		}
		if m.said == (Line{}) && m.notice == "" {
			// What the save came to stays until a key says something else.
			m.said = said
		}
	}
	return m.inView(), nil
}

// pasted takes a text pasted in one piece: into what is being typed, and
// nowhere else, where its letters would be keys.
func (m planModel) pasted(text string) planModel {
	switch {
	case m.typing != notTyping:
		m.typed += oneLine(text)
	case m.planning && m.field == stakeholdersField:
		m.options.Stakeholders += oneLine(text)
	}
	return m
}

func (m planModel) View() tea.View { return tea.NewView(m.render()) }

// sections are the parts of the review, in the order of their keys: the
// first is 1.
func (m planModel) sections() []planSection {
	all := []planSection{overviewSection, itemsSection, messagesSection, changesSection}
	if m.hasUsers {
		all = append(all, usersSection)
	}
	return all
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
	if key == "d" && (m.section == itemsSection || m.section == messagesSection || m.section == changesSection) {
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

// unaccepted is how many of the plan's warnings have no reason saved.
func (m planModel) unaccepted() int {
	n := 0
	for _, msg := range m.plan.Messages {
		if msg.Class == WarningMessage && msg.Reason == "" {
			n++
		}
	}
	return n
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
	if m.hasUsers {
		check := planCheck{Good, "", func(m planModel) planModel {
			m.section = usersSection
			return m
		}}
		needs, of := 0, map[string]int{}
		for i, u := range m.users.review.Users {
			if u.NeedsReview {
				needs++
			}
			of[m.users.choices[i].Decision]++
		}
		switch changed := m.users.changed(); {
		case !m.users.reviewed() && m.plan.UsersReadOnly != "":
			// A count of the users to review would say that they can be.
			check.tone, check.text = Bad, "User mappings: cannot be reviewed in this plan, so plan again"
		case !m.users.reviewed():
			check.tone, check.text = Note, fmt.Sprintf("User mappings: not saved yet, %d need review", needs)
		case changed > 0:
			check.tone, check.text = Note, "User mappings: "+pluralAre(changed, "change")+" not saved"
		default:
			check.text = fmt.Sprintf("User mappings saved: %d accept, %d defer, %d skip", of[Accept], of[Defer], of[Skip])
		}
		if check.tone != Good {
			waiting++
		}
		checks = append(checks, check)
	}
	if warnings > 0 {
		check := planCheck{Good, WarningMessage.quantity(warnings) + " accepted", func(m planModel) planModel {
			m = m.showClass(WarningMessage)
			// On the first one still to accept, where there is one.
			for pos, i := range m.messages.shown {
				if m.plan.Messages[i].Reason == "" {
					m.messages.cursor = pos
					break
				}
			}
			return m
		}}
		if left := m.unaccepted(); left > 0 {
			waiting++
			check.tone, check.text = Caution, WarningMessage.quantity(left)+" to accept"
			if left < warnings {
				check.text += fmt.Sprintf(", %d accepted", warnings-left)
			}
		}
		checks = append(checks, check)
	}
	if m.plan.ReadOnly != "" {
		return checks
	}
	if m.plan.Refused != "" && m.plan.Restore != nil {
		// Apply stops at the file before it asks anything, for a plan
		// without a warning too: Enter writes it anew.
		text := "Acceptance file: apply would refuse it, enter writes it anew"
		if m.plan.Missing {
			text = "Acceptance file: missing, enter writes it anew"
		}
		waiting++
		checks = append(checks, planCheck{Bad, text, func(m planModel) planModel {
			m.restoring = true
			return m
		}})
	}
	// Nothing stands before it: Enter leaves the review for apply, which
	// asks its own question before the first call.
	apply := planCheck{Note, "Apply: " + m.callsWords(), func(m planModel) planModel {
		m.next, m.done = NextApply, true
		return m
	}}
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
	case "r":
		// A new plan can be a new version, which needs decisions of its
		// own: the ones made here and not saved would be gone without a
		// word.
		switch {
		case m.plan.NoPlan != "":
			m.notice = m.plan.NoPlan
		case m.hasUsers && m.users.changed() > 0:
			m.notice = "Save the user decisions first, or leave them: planning again drops what is not saved."
		default:
			// The form opens with what the plan on screen was made with.
			m.planning, m.options, m.field, m.enableAt = true, m.plan.Options, 0, 0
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
		m.typing, m.typed = typingSearch, m.query
	case "enter":
		i, ok := m.items.current()
		switch {
		case !ok || !m.hasUsers:
		case m.plan.Items[i].User < 1 || m.plan.Items[i].User > len(m.users.review.Users):
			m.notice = "No user mapping decides this item."
		default:
			m.section = usersSection
			m.users = m.users.filter(everyUser)
			m.users.cursor = m.plan.Items[i].User - 1
			m.users = m.users.inView()
		}
	}
	return m
}

// narrowItems narrows the list of items by its filter and its search.
func (m planModel) narrowItems() planModel {
	query := strings.ToLower(m.query)
	m.items = m.items.narrowed(len(m.plan.Items), func(i int) bool {
		it := m.plan.Items[i]
		switch {
		case m.items.only == callingItems && !m.runs(it), m.items.only == differingItems && it.Since == "":
			return false
		}
		return query == "" || strings.Contains(strings.ToLower(it.Key+" "+it.Action+" "+it.Summary), query) ||
			slices.ContainsFunc(it.SummaryDetails, func(line string) bool { return strings.Contains(strings.ToLower(line), query) })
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
	case "a":
		i, ok := m.messages.current()
		switch {
		case !ok:
		case m.plan.Messages[i].Class != WarningMessage:
			m.notice = "Only a warning is accepted with a reason."
		case m.locked() != "":
			m.notice = m.locked()
		case m.plan.Accept == nil:
			m.notice = "A warning cannot be accepted from here."
		default:
			// A warning accepted before opens with its reason, to change.
			m.typing, m.typed = typingReason, m.plan.Messages[i].Reason
		}
	}
	return m
}

// accept saves what was typed as the reason the warning under the cursor
// is accepted with. Nothing typed is no reason: the question stays.
func (m planModel) accept() (planModel, tea.Cmd) {
	i, ok := m.messages.current()
	reason := strings.TrimSpace(m.typed)
	if !ok || reason == "" {
		m.notice = "Type why this is acceptable, or press esc."
		return m, nil
	}
	m.typing = notTyping
	accept, id := m.plan.Accept, m.plan.Messages[i].ID
	return m.save("Saving the reason for "+id, func(ctx context.Context) saveDone {
		reasons, err := accept(ctx, id, reason)
		return saveDone{"Accepted " + id + ".", err, func(m planModel) planModel {
			// The messages are copied first: a model Update returned
			// earlier keeps its own.
			m.plan.Messages = accepted(m.plan.Messages, reasons)
			// The save wrote the file anew, so apply takes it now.
			m.plan.Refused, m.plan.Missing = "", false
			return m.measured()
		}}
	})
}

// accepted are the messages with each warning's reason as reasons has it,
// by the ID of the message: every warning's, since a save reads again what
// the others are accepted with.
func accepted(msgs []PlanMessage, reasons map[string]string) []PlanMessage {
	msgs = slices.Clone(msgs)
	for n, msg := range msgs {
		if msg.Class == WarningMessage {
			msgs[n].Reason = reasons[msg.ID]
		}
	}
	return msgs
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

// typeKey takes a key typed into a search or a reason. Enter on a search
// narrows the list to the items that hold what was typed, in their key or
// in what they do, and Enter on nothing shows every item again. Enter on a
// reason saves it. Esc leaves everything as it was.
func (m planModel) typeKey(key, text string) (planModel, tea.Cmd) {
	switch key {
	case "enter":
		if m.typing == typingReason {
			return m.accept()
		}
		m.typing, m.query = notTyping, strings.TrimSpace(m.typed)
		m = m.narrowItems()
		if len(m.items.shown) == 0 {
			m.notice = "No item matches: / and enter alone show every item again."
		}
	case "esc":
		m.typing = notTyping
	case "backspace":
		if r := []rune(m.typed); len(r) > 0 {
			m.typed = string(r[:len(r)-1])
		}
	case "ctrl+u":
		m.typed = ""
	default:
		m.typed += oneLine(text)
	}
	return m, nil
}

// oneLine is text that was typed, pasted or said by a save as a line of
// the screen takes it. Its line breaks and every other control character,
// the eight-bit ones among them, become spaces: any of them could move the
// cursor or start an escape sequence. The invisible format characters,
// such as the ones that reverse the direction of the text after them, are
// removed, so the line reads as it is. The spaces stay as they were typed.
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
