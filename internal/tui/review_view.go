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

// size is the room the screen is laid out for. The last column and the last
// line stay free: some terminals move on as soon as they are written in.
func (m reviewModel) size() (width, height int) {
	width, height = m.width, m.height
	if width <= 0 {
		width = fallbackWidth
	}
	if height <= 0 {
		height = fallbackHeight
	}
	return width - 1, height - 1
}

// The lines of the list screen that are neither users nor details: the
// title with its rule, the counts, what is shown, the columns' names, and a
// free line above and under the details and above the columns' names.
const listChrome = 8

// minListRows is how many users the list shows at least. A terminal too low
// for them and the details shows less of the details.
const minListRows = 3

// maxPageRows is how many users a page of the list holds at most: a page
// is read as a whole, and a longer one is not.
const maxPageRows = 20

// layout is how many users a page of the list holds and how many lines the
// details under it get. A page is as long as the terminal has room for, up
// to maxPageRows, and no longer than the list of all users: it stays the
// same when the filter narrows the list, so the details keep their place.
func (m reviewModel) layout() (rows, detail int) {
	width, height := m.size()
	// The last two are the notice and the keys, which can take a second
	// line.
	free := height - listChrome - 1 - strings.Count(wrap(m.listKeys(), width), "\n") - 1
	detail = max(min(m.detail, free-minListRows), 0)
	return max(min(free-detail, maxPageRows, len(m.review.Users)), 1), detail
}

const (
	// decisionWidth is the room of the decision, which is the last column:
	// the selector around it and the star of one that changed, as in
	// "‹ accept › *".
	decisionWidth = 12
	// minEmailWidth is the narrowest the email column gets before the
	// proposed action gives way to it: the details name the action too.
	minEmailWidth = 16
)

// columns is how wide the email column is, and the proposed action's, which
// is 0 on a terminal with no room for it.
func (m reviewModel) columns(width int) (email, action int) {
	room := width - 2 - 2 - decisionWidth
	email = max(m.emailWidth, lipgloss.Width(m.review.words().Label))
	action = max(m.actionWidth, lipgloss.Width("Proposed"))
	if room-action-2 < min(email, minEmailWidth) {
		return max(min(email, room), 1), 0
	}
	return min(email, room-action-2), action
}

// reviewFrame is a screen of the review in two parts. The foot is what the
// keys of the moment answer to: a notice or a question, and the keys
// themselves. A terminal with fewer lines than the screen keeps it, and the
// top gives way: a question whose keys still work must not be the part that
// is cut.
type reviewFrame struct {
	top, foot []string
	// pin is the line of top that the cursor is on, which stays too, or -1.
	pin int
}

// lines are the frame's lines for a terminal with room for height of them.
// The end of the top goes first, down to the line under the cursor, and
// then its start. A terminal without room for the foot gets the start of
// it, which is the question.
func (f reviewFrame) lines(height int) []string {
	foot := f.foot[:min(len(f.foot), max(height, 0))]
	top, room := f.top, max(height-len(foot), 0)
	if len(top) > room {
		start := max(f.pin+1-room, 0)
		if start == 1 {
			// The rule goes with its title.
			start = 2
		}
		top = top[start:min(start+room, len(top))]
	}
	return append(slices.Clone(top), foot...)
}

// footed ends a frame with a free line, the notice and the keys. An empty
// notice keeps its line while there is room, so the keys stay in place when
// one comes: it is a line of the top then.
func (m reviewModel) footed(top []string, pin int, notice, keys string) reviewFrame {
	width, _ := m.size()
	f := reviewFrame{top: append(top, ""), pin: pin}
	if notice == "" {
		f.top = append(f.top, "")
	} else {
		f.foot = append(f.foot, m.theme.Paint(Caution, clip(notice, width)))
	}
	f.foot = append(f.foot, m.wrapped(Muted, keys, width)...)
	return f
}

// wrapped is s as lines of width columns at most, each painted by tone.
func (m reviewModel) wrapped(tone Tone, s string, width int) []string {
	return strings.Split(m.paintLines(tone, wrap(s, width)), "\n")
}

// frame is the review as laid out for the terminal's size: the list, the
// candidates of one user, or the preview.
func (m reviewModel) frame() reviewFrame {
	switch m.mode {
	case candidatesMode:
		return m.renderCandidates()
	case previewMode:
		return m.renderPreview()
	}
	return m.renderList()
}

// screen is the review whole, as a terminal with room for it shows it. Once
// the review is over it is nothing, as the menu is.
func (m reviewModel) screen() string {
	if m.done {
		return ""
	}
	f := m.frame()
	return strings.Join(f.lines(len(f.top)+len(f.foot)), "\n")
}

// render is the screen as drawn. A terminal with fewer lines than the
// screen gets what fits of it, the foot first, and one too narrow for a
// word gets its lines cut: a line past the terminal's end would scroll the
// screen away under the cursor.
func (m reviewModel) render() string {
	if m.done {
		return ""
	}
	width, height := m.size()
	lines := m.frame().lines(height)
	view := strings.Join(lines, "\n")
	for _, l := range lines {
		if lipgloss.Width(l) > width {
			return lipgloss.NewStyle().MaxWidth(width).Render(view)
		}
	}
	return view
}

// paintLines colors each line of s by tone. Painted as one block, the
// shorter lines would be filled out with spaces.
func (m reviewModel) paintLines(tone Tone, s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = m.theme.Paint(tone, l)
	}
	return strings.Join(lines, "\n")
}

// head is the title, with what the screen is about after it, and a rule.
func (m reviewModel) head(about string, width int) string {
	title := clip(m.review.Title, width)
	plain := title
	title = m.theme.Strong(title)
	if about != "" {
		about = clip(about, max(width-lipgloss.Width(plain)-3, 1))
		title += m.theme.Paint(Muted, " › ") + about
		plain += " › " + about
	}
	return title + "\n" + m.theme.Paint(Muted, strings.Repeat("─", min(lipgloss.Width(plain), width))) + "\n"
}

// listKeys are the keys of the list, as its last line names them.
func (m reviewModel) listKeys() string {
	return "↑/↓ " + m.review.words().Noun + " • ←/→ decision • enter candidates • f filter • p save • q leave"
}

func (m reviewModel) renderList() reviewFrame {
	t := m.theme
	width, _ := m.size()
	rows, detail := m.layout()
	users := m.review.Users
	words := m.review.words()

	var b strings.Builder
	b.WriteString(m.head("", width))
	needs, of := 0, map[string]int{}
	for i, u := range users {
		if u.NeedsReview {
			needs++
		}
		of[m.choices[i].Decision]++
	}
	counts := fmt.Sprintf("%s: %d accept, %d defer, %d skip", plural(len(users), words.Noun), of[Accept], of[Defer], of[Skip])
	state := ""
	switch n := m.changed(); {
	case !m.reviewed():
		state = " • not saved"
	case n > 0:
		state = fmt.Sprintf(" • %d changed", n)
	}
	// Painted only where the line is shown whole: a cut would go through
	// the color's own characters.
	if state != "" && lipgloss.Width(counts+state) <= width {
		state = t.Paint(Caution, state)
	}
	b.WriteString(clip(counts+state, width) + "\n")
	showing := fmt.Sprintf("Showing all %ss, %d need review", words.Noun, needs)
	switch m.only {
	case needingReview:
		showing = "Showing only the " + words.Noun + "s " + words.who() + " need review"
	case authorizing:
		showing = "Showing only " + listed(authorizedBy(users, nil).plurals())
	}
	if pages := (len(m.shown) + rows - 1) / rows; pages > 1 {
		showing += fmt.Sprintf(" • page %d of %d (n next, b back)", m.top/rows+1, pages)
	}
	b.WriteString(t.Paint(Muted, clip(showing, width)) + "\n\n")

	emailWidth, actionWidth := m.columns(width)
	names := "  " + pad(words.Label, emailWidth)
	if actionWidth > 0 {
		names += "  " + pad("Proposed", actionWidth)
	}
	// The name stands over the decisions, which start inside the selector.
	names += "    Decision"
	b.WriteString(t.Paint(Muted, strings.TrimRight(names, " ")) + "\n")
	pin := -1
	for n := m.top; n < m.top+rows; n++ {
		switch {
		case n < len(m.shown):
			if n == m.cursor {
				pin = strings.Count(b.String(), "\n")
			}
			b.WriteString(m.userLine(m.shown[n], n == m.cursor, emailWidth, actionWidth))
		case n == 0:
			b.WriteString("  No " + words.Noun + " needs review.")
		}
		b.WriteString("\n")
	}

	var lines []string
	if i, ok := m.current(); ok {
		lines = m.detailLines(users[i], m.choices[i], width)
	}
	b.WriteString("\n")
	for n := range detail {
		if n < len(lines) {
			b.WriteString(lines[n])
		}
		b.WriteString("\n")
	}

	notice, keys := m.notice, m.listKeys()
	if m.mode == leaveMode {
		notice = fmt.Sprintf("Leave without saving? %s not saved.", pluralAre(m.changed(), "change"))
		keys = "y leave without saving • n keep reviewing"
	}
	return m.footed(strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n"), pin, notice, keys)
}

// decisionTones are the tones of a decision in the list.
var decisionTones = map[string]Tone{Accept: Good, Defer: Caution, Skip: Muted}

// userLine is one user in the list: the login email, the proposed action
// and the decision, with a star when it is not the one the review opened
// with. The decision of the user under the cursor stands in a selector,
// which says the arrow keys change it.
func (m reviewModel) userLine(i int, under bool, emailWidth, actionWidth int) string {
	t, u, c := m.theme, m.review.Users[i], m.choices[i]
	cursor, email := "  ", pad(clip(u.Email, emailWidth), emailWidth)
	decision := "  " + t.Paint(decisionTones[c.Decision], c.Decision)
	if under {
		cursor, email = t.Paint(Note, ">")+" ", t.Strong(email)
		decision = t.Paint(Note, "‹") + " " + t.Strong(t.Paint(decisionTones[c.Decision], c.Decision)) + " " + t.Paint(Note, "›")
	}
	if c != m.opened[i] {
		// The stars are a column of their own, after the widest selector.
		decision = pad(decision, decisionWidth-2) + " " + t.Paint(Caution, "*")
	}
	line := cursor + email
	if actionWidth > 0 {
		tone := Plain
		if u.NeedsReview {
			tone = Caution
		}
		line += "  " + t.Paint(tone, pad(u.Proposed, actionWidth))
	}
	return strings.TrimRight(line+"  "+decision, " ")
}

// detailLines are the details of the user under the cursor: who it is, what
// is proposed and why, and what is decided. The email is whole here, which
// the list may have had to cut.
func (m reviewModel) detailLines(u ReviewUser, c ReviewChoice, width int) []string {
	t := m.theme
	lines := strings.Split(wrap(u.Email+", "+u.Source, width), "\n")
	lines = append(lines, strings.Split(wrap(proposal(u, m.review.words().Target), width), "\n")...)
	if u.Reason != "" {
		lines = append(lines, strings.Split(wrap(u.Reason, width), "\n")...)
	}
	if n := len(u.Candidates); n > 0 {
		can := 0
		for _, k := range u.Candidates {
			if k.Problem == "" {
				can++
			}
		}
		lines = append(lines, t.Paint(Note, clip(fmt.Sprintf("%s, %d can be chosen: press enter to choose", plural(n, "candidate"), can), width)))
	}
	decision := "Decision: " + u.words(c)
	switch {
	case c == u.Saved:
		decision += ", saved"
	case u.Saved.Decision == "":
		decision += ", not saved yet"
	default:
		decision += ", not saved yet; saved: " + u.words(u.Saved)
	}
	return append(lines, clip(decision, width))
}

// proposal is what is proposed for u, in one line. target is what the
// proposal names: an account, whose access is said with it, or what another
// review accepts.
func proposal(u ReviewUser, target string) string {
	s := "Proposed: " + u.Proposed
	if u.Account != "" {
		s += ", " + target + " " + u.Account
		if u.Access != "" {
			s += ", JSM access " + u.Access
		}
	}
	return s
}

// tallestDetail is how many lines the details of a user take at most at
// the screen's width.
func (m reviewModel) tallestDetail() int {
	width, _ := m.size()
	tallest := 0
	for _, u := range m.review.Users {
		tallest = max(tallest, len(m.detailLines(u, ReviewChoice{}, width)))
	}
	return tallest
}

// renderCandidates is the accounts an ambiguous email matched, with what
// tells them apart, and the choice to leave the user unresolved.
func (m reviewModel) renderCandidates() reviewFrame {
	t := m.theme
	width, height := m.size()
	i, _ := m.current()
	u := m.review.Users[i]

	lines := []string{clip(u.Source, width)}
	if u.Reason != "" {
		lines = append(lines, strings.Split(wrap(u.Reason, width), "\n")...)
	}
	lines = append(lines, "", t.Strong(clip(m.review.words().Question, width)), "")

	// Each option is a block of lines. from and to are the block under the
	// cursor, which stays on screen whatever the others take.
	from, to := 0, 0
	for n := 0; n <= len(u.Candidates); n++ {
		cursor, name := "  ", "Leave unresolved (defer)"
		var under []string
		if n < len(u.Candidates) {
			c := u.Candidates[n]
			name = clip(c.Account, width-2)
			under = strings.Split(wrap(c.Facts, width-4), "\n")
			if c.Problem != "" {
				under = append(under, strings.Split(m.paintLines(Caution, wrap("Cannot be chosen: "+c.Problem, width-4)), "\n")...)
			}
			if m.choices[i].Decision == Accept && c.Problem == "" && m.choices[i].Account == c.ID && lipgloss.Width(name)+10 <= width-2 {
				name += t.Paint(Good, "  (chosen)")
			}
		}
		if n == m.option {
			cursor, name = t.Paint(Note, ">")+" ", t.Strong(name)
			from = len(lines)
		}
		lines = append(lines, cursor+name)
		for _, l := range under {
			lines = append(lines, "    "+l)
		}
		if n == m.option {
			to = len(lines)
		}
	}
	const keys = "↑/↓ move • enter choose • esc back"
	// Under the title and its rule, and above a free line, the notice and
	// the keys.
	room := max(height-2-2-strings.Count(wrap(keys, width), "\n")-1, 1)
	if len(lines) > room {
		// What is above the block scrolls away first, and a block taller
		// than the room shows its start.
		start := min(max(to-room, 0), from)
		lines, from = lines[start:min(start+room, len(lines))], from-start
	}
	head := strings.Split(strings.TrimSuffix(m.head(u.Email, width), "\n"), "\n")
	return m.footed(append(head, lines...), len(head)+from, m.notice, keys)
}

// renderPreview is what saving records: how many of each decision, who the
// accepts authorize something for, and the users whose decision is not the
// saved one. What the accepts authorize is counted in the foot, so it is on
// the screen whenever the key that saves is.
func (m reviewModel) renderPreview() reviewFrame {
	t := m.theme
	width, height := m.size()
	lines := strings.Split(wrap(m.review.Saving, width), "\n")
	lines = append(lines, "")
	for _, l := range summaryLines(m.review.Users, m.choices) {
		lines = append(lines, clip(l, width))
	}
	keys := "enter save • esc back to the list"
	var foot, who []string
	accepts := authorizedBy(m.review.Users, m.choices)
	if len(accepts.kinds) > 0 {
		keys = "enter save • i show them in the list • esc back to the list"
		// Wrapped, not cut as a notice is: every count has to be read.
		foot = append(foot, m.wrapped(Caution, accepts.sentence()+".", width)...)
		lines = append(lines, "", t.Strong(clip("Accepted "+listed(accepts.plurals())+":", width)))
		who = accepts.lines(width)
	}
	foot = append(foot, m.wrapped(Muted, keys, width)...)
	heading := "Changed since the last save:"
	if !m.reviewed() {
		heading = "To save:"
	}
	changes := changeLines(m.review.Users, m.choices, width)
	// Under the title and its rule are these lines, a free line and the
	// heading of the changes, and after them a free line and the foot. Who
	// the accepts authorize something for take what is left but a line,
	// then the changes, and both say how many more there are.
	room := height - 2 - len(lines) - 2 - 1 - len(foot)
	if len(who) > 0 {
		who = cut(who, room-1)
		lines = append(lines, who...)
	}
	lines = append(lines, "", t.Strong(clip(heading, width)))
	lines = append(lines, cut(changes, room-len(who))...)
	head := strings.Split(strings.TrimSuffix(m.head("preview", width), "\n"), "\n")
	return reviewFrame{top: append(append(head, lines...), ""), foot: foot, pin: -1}
}

// cut is the first lines of a list that has room lines, and one at least:
// the last of them says how many more there are.
func cut(lines []string, room int) []string {
	if room = max(room, 1); len(lines) > room {
		return append(slices.Clone(lines[:room-1]), fmt.Sprintf("  and %d more", len(lines)-room+1))
	}
	return lines
}

// authorized is what the accepts of a review authorize: the invitations
// and access grants a later step sends once they are saved.
type authorized struct {
	// kinds are what is authorized, each once, and count how many of each.
	kinds []string
	count map[string]int
	// who is each user an accept authorizes something for: the login email
	// and what it is, with the account it is for where there is one.
	who [][]string
}

// authorizedBy is what the choices accept of the proposals that authorize
// something. Without choices it is what the proposals would, all accepted.
// The kinds come in the order the plan's users bring them up, whatever is
// accepted, so they are named in one order while the decisions change.
func authorizedBy(users []ReviewUser, choices []ReviewChoice) authorized {
	a := authorized{count: map[string]int{}}
	var kinds []string
	for i, u := range users {
		if !u.authorizes() {
			continue
		}
		if !slices.Contains(kinds, u.Authorizes) {
			kinds = append(kinds, u.Authorizes)
		}
		if choices != nil && (choices[i] != ReviewChoice{Decision: Accept, Account: u.AccountID}) {
			continue
		}
		a.count[u.Authorizes]++
		what := u.Authorizes
		if u.Account != "" {
			what += " to " + u.Account
		}
		a.who = append(a.who, []string{u.Email, what})
	}
	for _, k := range kinds {
		if a.count[k] > 0 {
			a.kinds = append(a.kinds, k)
		}
	}
	return a
}

// sentence says how many of each kind saving accepts: "Saving accepts 1
// invitation and 2 access grants".
func (a authorized) sentence() string {
	counts := make([]string, len(a.kinds))
	for i, k := range a.kinds {
		counts[i] = plural(a.count[k], k)
	}
	return "Saving accepts " + listed(counts)
}

// plurals are the kinds as a heading names them: "invitations".
func (a authorized) plurals() []string {
	out := make([]string, len(a.kinds))
	for i, k := range a.kinds {
		out[i] = k + "s"
	}
	return out
}

// lines name each user an accept authorizes something for, cut to width
// columns where width is not 0.
func (a authorized) lines(width int) []string {
	lines := strings.Split(strings.TrimRight(Columns(a.who, "  ", 0), "\n"), "\n")
	for i, l := range lines {
		lines[i] = clip(l, width)
	}
	return lines
}

// authorizedLines say what the accepts authorize to a reader who takes the
// preview a line at a time: how many of each kind, then every user.
func authorizedLines(users []ReviewUser, choices []ReviewChoice) []string {
	a := authorizedBy(users, choices)
	if len(a.kinds) == 0 {
		return nil
	}
	return append([]string{a.sentence() + ":"}, a.lines(0)...)
}

// listed joins words as a sentence lists them: "a", "a and b", "a, b and
// c".
func listed(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// summaryLines count the decisions saving would record. The accepts say how
// many are of the account the plan proposed, which is where a decision
// starts, and how many of a candidate the admin chose.
func summaryLines(users []ReviewUser, choices []ReviewChoice) []string {
	counts := map[string]int{}
	proposed, candidates := 0, 0
	for i, c := range choices {
		counts[c.Decision]++
		switch {
		case c.Decision != Accept:
		case users[i].Acceptable:
			proposed++
		default:
			candidates++
		}
	}
	var notes []string
	if proposed > 0 {
		notes = append(notes, fmt.Sprintf("%d as proposed", proposed))
	}
	if candidates > 0 {
		notes = append(notes, fmt.Sprintf("%d a chosen candidate", candidates))
	}
	lines := make([]string, 0, 3)
	for _, d := range []string{Accept, Defer, Skip} {
		line := fmt.Sprintf("  %-6s  %d", d, counts[d])
		if d == Accept && len(notes) > 0 {
			line += "  (" + strings.Join(notes, ", ") + ")"
		}
		lines = append(lines, line)
	}
	return lines
}

// changeLines name the users saving records a new decision for: every user
// in a first review, and after it each one whose decision is not the saved
// one, with both.
func changeLines(users []ReviewUser, choices []ReviewChoice, width int) []string {
	var rows [][]string
	for i, c := range choices {
		switch u := users[i]; {
		case u.Saved.Decision == "":
			rows = append(rows, []string{u.Email, u.words(c)})
		case c != u.Saved:
			rows = append(rows, []string{u.Email, u.words(u.Saved) + " → " + u.words(c)})
		}
	}
	if len(rows) == 0 {
		return []string{"  Nothing: every decision is as it was saved."}
	}
	lines := strings.Split(strings.TrimRight(Columns(rows, "  ", 0), "\n"), "\n")
	for i, l := range lines {
		lines[i] = clip(l, width)
	}
	return lines
}

// clip cuts s to width columns, with … for what was cut.
func clip(s string, width int) string {
	if width <= 0 || lipgloss.Width(s) <= width {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r))+1 > width {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// pad fills s out with spaces to width columns.
func pad(s string, width int) string {
	return s + strings.Repeat(" ", max(width-lipgloss.Width(s), 0))
}

// plural is a count with its noun: "1 user", "2 users".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// pluralAre is plural with its verb: "1 change is", "2 changes are".
func pluralAre(n int, noun string) string {
	if n == 1 {
		return "1 " + noun + " is"
	}
	return fmt.Sprintf("%d %ss are", n, noun)
}
