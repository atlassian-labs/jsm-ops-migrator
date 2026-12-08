package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
)

// size is the room the screen is laid out for.
func (m reviewModel) size() (width, height int) { return screenSize(m.width, m.height) }

// The lines of the list screen that are neither users nor details: the
// title with its rule, the counts, what is shown, the columns' names, and a
// free line above and under the details and above the columns' names.
const listChrome = 8

// layout is how many users a page of the list holds and how many lines the
// details under it get. A page is as long as the terminal has room for, up
// to maxPageRows, and no longer than the list of all users: it stays the
// same when the filter narrows the list, so the details keep their place.
func (m reviewModel) layout() (rows, detail int) {
	width, height := m.size()
	// Beside them are the notice and the keys, which can take a second
	// line.
	keys := strings.Count(wrap(m.listKeys(), width), "\n") + 1
	return listRoom(height, listChrome+1, keys, m.detail, len(m.review.Users))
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

// frame is the review as laid out for the terminal's size: the list, the
// candidates of one user, or the preview.
func (m reviewModel) frame() frame {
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
	return m.frame().whole()
}

// render is the screen as drawn, cut to what the terminal has room for.
func (m reviewModel) render() string {
	if m.done {
		return ""
	}
	width, height := m.size()
	return m.frame().drawn(width, height)
}

// head is the title, with what the screen is about after it, and a rule.
func (m reviewModel) head(about string, width int) string {
	return titled(m.theme, m.review.Title, about, width)
}

// footed ends a frame with the notice and the keys.
func (m reviewModel) footed(top []string, pin int, notice, keys string) frame {
	width, _ := m.size()
	return footed(m.theme, width, top, pin, notice, keys)
}

// listKeys are the keys of the list, as its last line names them. A locked
// review names none that changes or saves a decision: there, such a key
// only says why it does not.
func (m reviewModel) listKeys() string {
	noun := m.review.words().Noun
	keys := "↑/↓ " + noun + " • ←/→ decision • enter candidates • f filter • p save"
	if m.locked != "" {
		keys = "↑/↓ " + noun + " • enter candidates • f filter"
	}
	if m.outer != "" {
		keys += " • " + m.outer
	}
	return keys + " • q leave"
}

func (m reviewModel) renderList() frame {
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
	showing += m.pageNote(rows, len(m.shown))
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
	return append(lines, clip("Decision: "+u.decided(c), width))
}

// longestDecided is decided for the choices that read the longest: an
// accept of the account with the longest name, not saved, in place of a
// saved one of the same.
func (u ReviewUser) longestDecided() string {
	name := u.Account
	for _, k := range u.Candidates {
		if lipgloss.Width(k.Account) > lipgloss.Width(name) {
			name = k.Account
		}
	}
	accept := strings.TrimSpace(Accept + " " + name)
	return accept + ", not saved yet; saved: " + accept
}

// decided is a choice for u with where it stands: saved, or not yet, and
// then what is saved in its place.
func (u ReviewUser) decided(c ReviewChoice) string {
	switch {
	case c == u.Saved:
		return u.words(c) + ", saved"
	case u.Saved.Decision == "":
		return u.words(c) + ", not saved yet"
	}
	return u.words(c) + ", not saved yet; saved: " + u.words(u.Saved)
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
func (m reviewModel) renderCandidates() frame {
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
				under = append(under, wrappedLines(t, Caution, "Cannot be chosen: "+c.Problem, width-4)...)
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
	keys := "↑/↓ move • enter choose • esc back"
	if m.locked != "" {
		// The candidates are only read there.
		keys = "↑/↓ move • esc back"
	}
	// Under the title and its rule, and above a free line, the notice and
	// the keys.
	room := max(height-2-2-strings.Count(wrap(keys, width), "\n")-1, 1)
	if len(lines) > room {
		// What is above the block scrolls away first, and a block taller
		// than the room shows its start.
		start := min(max(to-room, 0), from)
		lines, from = lines[start:min(start+room, len(lines))], from-start
	}
	head := strings.Split(strings.TrimSuffix(m.head(m.about(), width), "\n"), "\n")
	return m.footed(append(head, lines...), len(head)+from, m.notice, keys)
}

// renderPreview is what saving records: how many of each decision, who the
// accepts authorize something for, and the users whose decision is not the
// saved one. What the accepts authorize is counted in the foot, so it is on
// the screen whenever the key that saves is.
func (m reviewModel) renderPreview() frame {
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
		foot = append(foot, wrappedLines(t, Caution, accepts.sentence()+".", width)...)
		lines = append(lines, "", t.Strong(clip("Accepted "+listed(accepts.plurals())+":", width)))
		who = accepts.lines(width)
	}
	foot = append(foot, wrappedLines(t, Muted, keys, width)...)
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
	head := strings.Split(strings.TrimSuffix(m.head(m.about(), width), "\n"), "\n")
	return frame{top: append(append(head, lines...), ""), foot: foot, pin: -1, head: titleHead}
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
