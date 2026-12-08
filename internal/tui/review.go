package tui

import (
	"context"
	"errors"
	"io"
	"slices"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// The decisions a review records for a user.
const (
	Accept = "accept"
	Defer  = "defer"
	Skip   = "skip"
)

// ReviewChoice is what is decided for one user. The zero value is no
// decision: what a user has saved before the first review.
type ReviewChoice struct {
	Decision string // Accept, Defer or Skip
	// Account is the account an Accept names, by the ID the caller gave it
	// in ReviewUser.AccountID or ReviewCandidate.ID. It is never shown: two
	// accounts can read the same on a screen, and must stay two.
	Account string
}

// ReviewCandidate is one of the accounts an email matched.
type ReviewCandidate struct {
	// ID names the account in a ReviewChoice, and Account is the account
	// as shown.
	ID, Account string
	// Facts is how the directory describes the account.
	Facts string
	// Problem says why the account cannot be chosen. It is empty for one
	// that can.
	Problem string
}

// ReviewUser is one user as the review shows it. Its texts are fit for a
// terminal already: one line each, without control characters.
type ReviewUser struct {
	Email string
	// Source says who the user is in the system they come from.
	Source string
	// Proposed is the proposed action, and Reason why it is proposed.
	Proposed, Reason string
	// Account is the account the proposal names, as shown, and Access what
	// is known of its access. AccountID names it in a ReviewChoice. Both
	// are empty for a proposal that names none, as an invitation does.
	Account, Access string
	AccountID       string
	// Acceptable says the proposal can be accepted.
	Acceptable bool
	// Authorizes names what accepting the proposal lets a later step do for
	// the user beyond mapping it, as the preview counts it: "invitation" or
	// "access grant". It is empty for a proposal whose accept changes
	// nothing outside the workspace.
	Authorizes string
	// Candidates are the accounts of an email that matched more than one.
	Candidates []ReviewCandidate
	// NoCandidates is set for an email that matched more than one account
	// in a plan that did not keep those accounts: there are none to choose
	// from here, and only a new plan lists them. Reason says how to get
	// one; Enter, which would open the candidates, says why it cannot.
	NoCandidates bool
	// NeedsReview marks a user the plan could not settle by itself.
	NeedsReview bool
	// Saved is the choice an earlier review saved.
	Saved ReviewChoice
}

// words is a choice for u as the review names it: "accept" with the account
// as shown, "defer", "skip", or "-" for none.
func (u ReviewUser) words(c ReviewChoice) string {
	switch c.Decision {
	case "":
		return "-"
	case Accept:
	default:
		return c.Decision
	}
	name := ""
	if u.Acceptable && c.Account == u.AccountID {
		name = u.Account
	}
	for _, k := range u.Candidates {
		if name == "" && k.Problem == "" && k.ID == c.Account {
			name = k.Account
		}
	}
	if name == "" {
		return Accept
	}
	return Accept + " " + name
}

// ReviewWords names what a review is of. Every field that is empty says what
// a review of users and the accounts their emails matched says, so the zero
// value is that review.
type ReviewWords struct {
	// Noun is one of the things reviewed ("user"), Label the heading over
	// their names ("Login email") and Target what an accept names
	// ("account").
	Noun, Label, Target string
	// Question is asked over the candidates of one of them.
	Question string
	// Nothing says why Enter opens no candidates for one that has none.
	Nothing string
}

// Review is the user mappings of one plan, to go through with
// ReviewMappings.
type Review struct {
	Title string
	Users []ReviewUser
	// Words is set for a review of something other than users.
	Words ReviewWords
	// Saving says what saving does and what it leaves to a later step. The
	// preview shows it above the decisions.
	Saving string
}

// words are the review's words, with those of a user review where it names
// none.
func (r Review) words() ReviewWords {
	w := r.Words
	if w.Noun == "" {
		w.Noun = "user"
	}
	if w.Label == "" {
		w.Label = "Login email"
	}
	if w.Target == "" {
		w.Target = "account"
	}
	if w.Question == "" {
		w.Question = "Which Atlassian account is this person's?"
	}
	if w.Nothing == "" {
		w.Nothing = "This email matched one account at most: ← and → change the decision."
	}
	return w
}

// who is the word that follows the noun in "the users who need review":
// people are who, anything else is that.
func (w ReviewWords) who() string {
	if w.Noun == "user" {
		return "who"
	}
	return "that"
}

// ReviewMappings shows every user of r with its proposal and a decision to
// change, choosing among the candidates of an ambiguous email, a page of
// users at a time. A decision starts as the one saved before, or else as
// accept where the plan's proposal can be accepted and as defer everywhere
// else. Once the admin saves, it returns the decisions in the users' order.
// saved is false when the admin left without saving, and nothing was
// decided then.
//
// It takes the whole screen while it is up: the alternate one, unless the
// menu already holds it. Where the terminal gets lines only, in accessible
// mode and on one that knows no escape sequences, it asks user by user
// instead.
func ReviewMappings(ctx context.Context, in io.Reader, out io.Writer, color bool, r Review) (choices []ReviewChoice, saved bool, err error) {
	_, inMenu := out.(*teeTerminal)
	out = screen(out)
	if LinesOnly() {
		return accessibleReview(ctx, in, out, color, r)
	}
	if inMenu {
		ClearScreen(out)
		defer ClearScreen(out)
	} else {
		defer FullScreen(out)()
	}
	final, err := tea.NewProgram(newReviewModel(NewTheme(true, color), r),
		tea.WithInput(in), tea.WithOutput(filtered(out)), tea.WithContext(ctx)).Run()
	switch {
	case errors.Is(err, tea.ErrInterrupted), err != nil && ctx.Err() != nil:
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	if done, ok := final.(reviewModel); ok && done.saved {
		return done.final(), true, nil
	}
	return nil, false, nil
}

// reviewMode is what the review screen is showing.
type reviewMode int

const (
	// listMode is every user, with the one under the cursor in detail.
	listMode reviewMode = iota
	// candidatesMode is the accounts of one ambiguous email, to choose from.
	candidatesMode
	// previewMode is what saving would record.
	previewMode
	// leaveMode asks before unsaved decisions are dropped.
	leaveMode
)

// reviewFilter is which users the list shows.
type reviewFilter int

const (
	everyUser reviewFilter = iota
	// needingReview are the users the plan could not settle by itself.
	needingReview
	// authorizing are the users whose proposal, once accepted, lets a later
	// step act for them. They start on accept and need no review, so no
	// other filter brings them together.
	authorizing
)

// reviewModel is the review on a screen. Like the menu, it is a program of
// its own that lays itself out for the size the terminal reports.
type reviewModel struct {
	theme  Theme
	review Review
	// choices are the decisions, one per user, and opened what they were
	// when the review opened: what leaving without saving would lose is
	// only what differs from them.
	choices, opened []ReviewChoice
	// only narrows the list, and shown are the users in the list, by their
	// index.
	only  reviewFilter
	shown []int
	// paged is where the list stands: its cursor and its page, as positions
	// in shown.
	paged
	mode   reviewMode
	option int    // the option under the cursor while a candidate is chosen
	notice string // what the last key could not do
	// width and height are 0 until the terminal reports them.
	width, height int
	// emailWidth and actionWidth are the widest email and proposed action,
	// and detail how many lines a user's details take at most at this
	// width: the list keeps its place while the cursor moves.
	emailWidth, actionWidth, detail int
	done, saved                     bool
	// outer names the keys of the screen the review is a part of, which
	// its own keys go between. It is empty for a review on its own.
	outer string
	// locked says why no decision can be changed or saved: the review then
	// only shows what is proposed and what was decided. It is empty for a
	// review that decides.
	locked string
}

func newReviewModel(theme Theme, r Review) reviewModel {
	m := reviewModel{theme: theme, review: r, choices: make([]ReviewChoice, len(r.Users))}
	for i, u := range r.Users {
		m.choices[i] = startChoice(u)
		m.shown = append(m.shown, i)
		m.emailWidth = max(m.emailWidth, lipgloss.Width(u.Email))
		m.actionWidth = max(m.actionWidth, lipgloss.Width(u.Proposed))
	}
	m.opened = slices.Clone(m.choices)
	m.detail = m.tallestDetail()
	return m
}

// startChoice is the decision a user's selector starts on: the saved one,
// or else accept where the plan's proposal can be accepted, and defer,
// which leaves the user unresolved, everywhere else. An
// ambiguous email starts on defer too, because an accept names one of its
// accounts.
func startChoice(u ReviewUser) ReviewChoice {
	switch {
	case u.Saved.Decision != "":
		return u.Saved
	case u.Acceptable:
		return ReviewChoice{Decision: Accept, Account: u.AccountID}
	}
	return ReviewChoice{Decision: Defer}
}

// offers are the decisions the selector of u turns through. Accept is among
// them only where there is an account to accept.
func offers(u ReviewUser) []string {
	if u.Acceptable || slices.ContainsFunc(u.Candidates, func(c ReviewCandidate) bool { return c.Problem == "" }) {
		return []string{Accept, Defer, Skip}
	}
	return []string{Defer, Skip}
}

func (m reviewModel) Init() tea.Cmd { return nil }

func (m reviewModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.detail = m.tallestDetail()
	case tea.KeyPressMsg:
		m.notice = ""
		key := msg.String()
		switch {
		case key == "ctrl+c":
			m.done = true
		case m.mode == candidatesMode:
			m = m.candidateKey(key)
		case m.mode == previewMode:
			m = m.previewKey(key)
		case m.mode == leaveMode:
			m = m.leaveKey(key)
		default:
			m = m.listKey(key)
		}
		if m.done {
			return m, tea.Quit
		}
	}
	return m.inView(), nil
}

func (m reviewModel) View() tea.View { return tea.NewView(m.render()) }

// current is the user under the cursor, by its index, and false when the
// list is empty.
func (m reviewModel) current() (int, bool) {
	if m.cursor < 0 || m.cursor >= len(m.shown) {
		return 0, false
	}
	return m.shown[m.cursor], true
}

// decide records a choice for a user. The choices are copied first: a model
// Update returned earlier keeps its own.
func (m reviewModel) decide(user int, c ReviewChoice) reviewModel {
	m.choices = slices.Clone(m.choices)
	m.choices[user] = c
	return m
}

// changed counts the users whose decision is not the one the review opened
// with.
func (m reviewModel) changed() int {
	n := 0
	for i, c := range m.choices {
		if c != m.opened[i] {
			n++
		}
	}
	return n
}

// reviewed reports whether an earlier review was saved.
func (m reviewModel) reviewed() bool {
	return slices.ContainsFunc(m.review.Users, func(u ReviewUser) bool { return u.Saved.Decision != "" })
}

// final is what saving records: the decision of every user.
func (m reviewModel) final() []ReviewChoice { return slices.Clone(m.choices) }

func (m reviewModel) listKey(key string) reviewModel {
	rows, _ := m.layout()
	if at, ok := m.moved(key, rows, len(m.shown)); ok {
		m.paged = at
		return m
	}
	if m.locked != "" && slices.Contains([]string{"left", "h", "right", "l", "p"}, key) {
		m.notice = m.locked
		return m
	}
	switch key {
	case "f", "tab":
		m = m.filter(m.nextFilter())
	case "p":
		// Also with nothing changed: saving again writes the receipt again,
		// which repairs one that is missing, and records this admin as the
		// one who approved.
		m.mode = previewMode
	case "q", "esc":
		if m.changed() > 0 {
			m.mode = leaveMode
		} else {
			m.done = true
		}
	default:
		i, ok := m.current()
		if !ok {
			break
		}
		switch u := m.review.Users[i]; {
		case key == "left" || key == "h":
			m = m.turn(i, -1)
		case key == "right" || key == "l":
			m = m.turn(i, 1)
		case key == "enter" && len(u.Candidates) > 0:
			m = m.choosing(u)
		case key == "enter" && u.NoCandidates:
			// Short enough for a notice, which is cut at the screen's
			// width, and whole without the details above it, which a short
			// terminal gives up first.
			m.notice = "This plan did not keep this email's accounts: run plan again to choose one."
		case key == "enter" && m.locked != "":
			// The keys the notice below names change nothing there.
			m.notice = "This email matched one account at most: there are no candidates to open."
		case key == "enter":
			m.notice = m.review.words().Nothing
		}
	}
	m.paged = m.within(len(m.shown))
	return m
}

// turn moves the selector of a user to the next decision, or to the one
// before. Turning to accept for an ambiguous email opens its candidates
// instead: the accept is of the account chosen there, and leaving them
// keeps the decision as it was.
func (m reviewModel) turn(user, step int) reviewModel {
	u := m.review.Users[user]
	all := offers(u)
	at := slices.Index(all, m.choices[user].Decision)
	switch next := all[((at+step)%len(all)+len(all))%len(all)]; {
	case next != Accept:
		return m.decide(user, ReviewChoice{Decision: next})
	case u.Acceptable:
		return m.decide(user, ReviewChoice{Decision: Accept, Account: u.AccountID})
	}
	return m.choosing(u)
}

// authorizes reports whether accepting the proposal of u lets a later step
// act for it.
func (u ReviewUser) authorizes() bool { return u.Acceptable && u.Authorizes != "" }

// nextFilter is the filter the list turns to: from all users to those who
// need review, then to those whose accept authorizes something, where the
// plan has any, and back.
func (m reviewModel) nextFilter() reviewFilter {
	switch {
	case m.only == everyUser:
		return needingReview
	case m.only == needingReview && slices.ContainsFunc(m.review.Users, ReviewUser.authorizes):
		return authorizing
	}
	return everyUser
}

// filter narrows the list, or shows all users again. The cursor stays on
// its user, or goes to the next one still shown.
func (m reviewModel) filter(only reviewFilter) reviewModel {
	at, _ := m.current()
	m.only, m.shown, m.top = only, nil, 0
	for i, u := range m.review.Users {
		if only == everyUser || (only == needingReview && u.NeedsReview) || (only == authorizing && u.authorizes()) {
			m.shown = append(m.shown, i)
		}
	}
	m.cursor = max(len(m.shown)-1, 0)
	for n, i := range m.shown {
		if i >= at {
			m.cursor = n
			break
		}
	}
	return m
}

// choosing opens the candidates of u, with the cursor on the one chosen
// before, or else on the first that can be.
func (m reviewModel) choosing(u ReviewUser) reviewModel {
	m.mode, m.option = candidatesMode, 0
	i, _ := m.current()
	chosen := slices.IndexFunc(u.Candidates, func(c ReviewCandidate) bool {
		return m.choices[i].Decision == Accept && c.Problem == "" && c.ID == m.choices[i].Account
	})
	if chosen < 0 {
		chosen = slices.IndexFunc(u.Candidates, func(c ReviewCandidate) bool { return c.Problem == "" })
	}
	m.option = max(chosen, 0)
	return m
}

func (m reviewModel) candidateKey(key string) reviewModel {
	i, _ := m.current()
	u := m.review.Users[i]
	// The option after the candidates leaves the user unresolved.
	last := len(u.Candidates)
	switch key {
	case "up", "k":
		m.option = max(m.option-1, 0)
	case "down", "j":
		m.option = min(m.option+1, last)
	case "home":
		m.option = 0
	case "end":
		m.option = last
	case "esc", "q", "left":
		m.mode = listMode
	case "enter":
		switch {
		case m.locked != "":
			m.notice = m.locked
		case m.option == last:
			m = m.decide(i, ReviewChoice{Decision: Defer})
			m.mode = listMode
		case u.Candidates[m.option].Problem != "":
			m.notice = "This " + m.review.words().Target + " cannot be chosen."
		default:
			m = m.decide(i, ReviewChoice{Decision: Accept, Account: u.Candidates[m.option].ID})
			m.mode = listMode
		}
	}
	return m
}

func (m reviewModel) previewKey(key string) reviewModel {
	switch key {
	case "enter", "y":
		m.done, m.saved = true, true
	case "esc", "q", "n":
		m.mode = listMode
	case "i":
		// The preview may have no room for everyone an accept authorizes
		// something for. The list has, a page at a time, and there the
		// decisions can be changed.
		if accepts := authorizedBy(m.review.Users, m.choices); len(accepts.kinds) > 0 {
			m.mode = listMode
			m = m.filter(authorizing)
			m.cursor = 0
		}
	}
	return m
}

func (m reviewModel) leaveKey(key string) reviewModel {
	switch key {
	case "y":
		m.done = true
	case "n", "esc":
		m.mode = listMode
	}
	return m
}

// about is what the screen on show is about, after the title: the user
// whose candidates are chosen from, or the preview. The list is about
// nothing more than the title says.
func (m reviewModel) about() string {
	switch m.mode {
	case candidatesMode:
		if i, ok := m.current(); ok {
			return m.review.Users[i].Email
		}
	case previewMode:
		return "preview"
	}
	return ""
}

// kept is the review once its decisions are saved: they are what it opened
// with, and what every user has saved, so nothing is left to lose.
func (m reviewModel) kept() reviewModel {
	m.review.Users = slices.Clone(m.review.Users)
	for i := range m.review.Users {
		m.review.Users[i].Saved = m.choices[i]
	}
	m.opened = slices.Clone(m.choices)
	return m
}

// inView turns the list to the page the cursor is on.
func (m reviewModel) inView() reviewModel {
	rows, _ := m.layout()
	m.paged = m.paged.inView(rows)
	return m
}
