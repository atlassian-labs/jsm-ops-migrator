package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// Above the actions, the marks have a column of their own, a detail sits
// under the line it belongs to, and every line wraps under its own start.
func TestStatusBlock(t *testing.T) {
	lines := []Line{
		{Text: "A line without a tone"},
		{Text: "Logged in to acme.atlassian.net, organization org-1", Tone: Good},
		{Text: "Plan v2 has 1 blocker to fix first", Tone: Bad},
		{Text: "See ~/jsm-ops-migrator/artifacts/plans/v2/risk-queue.md, then choose Plan again", Detail: true},
		{},
		{Text: "Plan failed", Tone: Bad},
		{Text: "Not checked: Atlassian email and API token, Services API and Global escalations API (needs the site's cloudId)", Detail: true},
		{Text: "Apply of plan v1 was paused after 3 of 9 writes", Tone: Caution},
		{Text: "Next: choose Plan to read PagerDuty and JSM", Tone: Note},
	}
	want := strings.Join([]string{
		"  A line without a tone",
		"✓ Logged in to acme.atlassian.net, organization org-1",
		"✗ Plan v2 has 1 blocker to fix first",
		"    See ~/jsm-ops-migrator/artifacts/plans/v2/risk-queue.md,",
		"    then choose Plan again",
		"",
		"✗ Plan failed",
		"    Not checked: Atlassian email and API token, Services API",
		"    and Global escalations API (needs the site's cloudId)",
		"! Apply of plan v1 was paused after 3 of 9 writes",
		"→ Next: choose Plan to read PagerDuty and JSM",
		"",
	}, "\n")
	for _, color := range []bool{false, true} {
		got := statusBlock(NewTheme(true, color), lines, 62)
		if plain := escapeRe.ReplaceAllString(got, ""); plain != want {
			t.Errorf("color %v: got:\n%s\nwant:\n%s", color, plain, want)
		}
		if strings.Contains(got, "\x1b[") != color {
			t.Errorf("color %v: %q", color, got)
		}
	}
}

func press(code rune, text string) tea.KeyPressMsg { return tea.KeyPressMsg{Code: code, Text: text} }

var menuActions = []MenuItem{
	{Key: "plan", Label: "Plan", Description: "read PagerDuty and JSM and build a new plan"},
	{Key: "pause", Label: "Pause", Description: "stop an apply running in another window after its current write"},
	{Key: QuitKey, Label: "Quit"},
}

func screenOf(m tea.Model) []string {
	return strings.Split(strings.TrimRight(escapeRe.ReplaceAllString(m.(menuModel).render(), ""), "\n"), "\n")
}

// The menu is laid out for the width the terminal reports, and again when
// that changes: a terminal can report its real size only after the menu is
// up, and the operator can resize it. A description goes on under itself,
// and a terminal with no room for descriptions shows the names alone.
func TestMenuLaysItselfOutAtEveryWidth(t *testing.T) {
	var m tea.Model = menuModel{theme: NewTheme(true, false), title: "JSM Ops Migrator", items: menuActions, cursor: 1,
		status: []Line{{Text: "Logged in to acme.atlassian.net", Tone: Good}, {Text: "Next: choose Plan to read PagerDuty and JSM", Tone: Note}}}
	head := []string{
		"JSM Ops Migrator",
		"────────────────",
		"",
		"✓ Logged in to acme.atlassian.net",
		"→ Next: choose Plan to read PagerDuty and JSM",
		"",
	}
	help := []string{"", "↑/↓ move • enter choose • q quit"}
	for _, c := range []struct {
		width   int
		actions []string
	}{
		// Before the terminal says how wide it is, it counts as 80 columns.
		{0, []string{
			"  Plan   read PagerDuty and JSM and build a new plan",
			"> Pause  stop an apply running in another window after its current write",
			"  Quit",
		}},
		{58, []string{
			"  Plan   read PagerDuty and JSM and build a new plan",
			"> Pause  stop an apply running in another window after",
			"         its current write",
			"  Quit",
		}},
		{26, []string{"  Plan", "> Pause", "  Quit"}},
	} {
		if c.width > 0 {
			m, _ = m.Update(tea.WindowSizeMsg{Width: c.width, Height: 30})
		}
		got, want := screenOf(m), append(append(append([]string{}, head...), c.actions...), help...)
		if c.width == 26 {
			// The status wraps too, each line under its own start.
			want = append([]string{
				"JSM Ops Migrator", "────────────────", "",
				"✓ Logged in to", "  acme.atlassian.net",
				"→ Next: choose Plan to", "  read PagerDuty and JSM", "",
			}, append(c.actions, help...)...)
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("width %d: got:\n%s\nwant:\n%s", c.width, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// The arrow keys and j and k move the cursor, which stops at both ends.
// Enter chooses the action under it, and q, Esc and Ctrl+C quit.
func TestMenuKeys(t *testing.T) {
	start := menuModel{theme: NewTheme(true, false), title: "JSM Ops Migrator", items: menuActions}
	for _, c := range []struct {
		keys   []tea.KeyPressMsg
		chosen string
	}{
		{[]tea.KeyPressMsg{press(tea.KeyEnter, "")}, "plan"},
		{[]tea.KeyPressMsg{press(tea.KeyUp, ""), press(tea.KeyDown, ""), press(tea.KeyEnter, "")}, "pause"},
		{[]tea.KeyPressMsg{press('j', "j"), press('j', "j"), press('j', "j"), press('k', "k"), press(tea.KeyEnter, "")}, "pause"},
		{[]tea.KeyPressMsg{press(tea.KeyEnd, ""), press(tea.KeyEnter, "")}, QuitKey},
		{[]tea.KeyPressMsg{press(tea.KeyDown, ""), press(tea.KeyHome, ""), press(tea.KeyEnter, "")}, "plan"},
		{[]tea.KeyPressMsg{press('q', "q")}, QuitKey},
		{[]tea.KeyPressMsg{press(tea.KeyEscape, "")}, QuitKey},
		{[]tea.KeyPressMsg{{Code: 'c', Mod: tea.ModCtrl}}, QuitKey},
	} {
		var m tea.Model = start
		var cmd tea.Cmd
		for _, k := range c.keys {
			m, cmd = m.Update(k)
		}
		if got := m.(menuModel).chosen; got != c.chosen || cmd == nil {
			t.Errorf("keys %v: chose %q, want %q; quit %v", c.keys, got, c.chosen, cmd != nil)
		}
	}
	if m, cmd := tea.Model(start).Update(press('x', "x")); m.(menuModel).chosen != "" || cmd != nil {
		t.Errorf("an unknown key chose %q", m.(menuModel).chosen)
	}
}

// Once an action is chosen the menu gives way to one line that names it, so
// the action's output starts at the top of the screen. After Quit nothing is
// left.
func TestMenuGivesWayToTheChosenAction(t *testing.T) {
	var m tea.Model = menuModel{theme: NewTheme(true, false), title: "JSM Ops Migrator", items: menuActions, cursor: 1}
	m, _ = m.Update(press(tea.KeyEnter, ""))
	if got := m.(menuModel).render(); got != "JSM Ops Migrator › Pause\n\n" {
		t.Errorf("after a choice: %q", got)
	}
	m, _ = tea.Model(menuModel{items: menuActions}).Update(press('q', "q"))
	if got := m.(menuModel).render(); got != "" {
		t.Errorf("after quit: %q", got)
	}
}

// commandActions are the actions the command's menu has, with the Quit that
// Menu adds. In a narrow terminal each description takes a second line.
var commandActions = []MenuItem{
	{Key: "plan", Label: "Plan", Description: "read PagerDuty and JSM and build a new plan"},
	{Key: "apply", Label: "Apply", Description: "write the confirmed plan to JSM Operations"},
	{Key: "resume", Label: "Resume", Description: "continue an apply that was paused or interrupted"},
	{Key: "pause", Label: "Pause", Description: "stop an apply running in another window after its current write"},
	{Key: "login", Label: "Login", Description: "store or change the credentials, site and organization"},
	{Key: QuitKey, Label: "Quit"},
}

func commandMenu() tea.Model {
	return menuModel{theme: NewTheme(true, false), title: "JSM Ops Migrator", items: commandActions,
		status: []Line{{Text: "Logged in to acme.atlassian.net, organization org-1", Tone: Good}, {Text: "Next: choose Plan to read PagerDuty and JSM", Tone: Note}}}
}

// onScreen is the menu's view, and what a terminal of height lines shows of
// it: all of a view that fits, and the last lines of a longer one, which is
// what bubbletea draws of a view that is not on its alternate screen. What
// follows the view's last line break counts as a line there, so it does here.
func onScreen(m tea.Model, height int) (view, shown []string) {
	view = strings.Split(escapeRe.ReplaceAllString(m.(menuModel).render(), ""), "\n")
	return view, view[max(len(view)-height, 0):]
}

// Enter starts the action the cursor is on, so that action is on the screen
// with its cursor however few lines the terminal has and wherever the cursor
// is moved to. The menu never takes more lines than the terminal has: the
// first of them would not be drawn.
func TestMenuKeepsTheSelectedActionOnScreen(t *testing.T) {
	check := func(m tea.Model, width, height int, when string) {
		t.Helper()
		view, shown := onScreen(m, height)
		if len(view) > height {
			t.Errorf("%dx%d, %s: the menu takes %d lines", width, height, when, len(view))
		}
		selected, cursors := "> "+commandActions[m.(menuModel).cursor].Label, 0
		for _, line := range shown {
			if strings.HasPrefix(line, "> ") {
				cursors++
			}
		}
		if !slices.ContainsFunc(shown, func(line string) bool { return strings.HasPrefix(line, selected) }) || cursors != 1 {
			t.Errorf("%dx%d, %s: %q is not on the screen, which has %d cursors:\n%s", width, height, when, selected, cursors, strings.Join(shown, "\n"))
		}
	}
	for _, width := range []int{26, 46, 80} {
		for height := 1; height <= 30; height++ {
			m, _ := commandMenu().Update(tea.WindowSizeMsg{Width: width, Height: height})
			check(m, width, height, "as it opens")
			for range commandActions {
				m, _ = m.Update(press(tea.KeyDown, ""))
				check(m, width, height, "after down")
			}
			for range commandActions {
				m, _ = m.Update(press(tea.KeyUp, ""))
				check(m, width, height, "after up")
			}
			m, _ = m.Update(press(tea.KeyEnd, ""))
			check(m, width, height, "after end")
			m, _ = m.Update(press(tea.KeyHome, ""))
			check(m, width, height, "after home")
			if m, _ = m.Update(press(tea.KeyEnter, "")); m.(menuModel).chosen != "plan" {
				t.Errorf("%dx%d: enter after home chose %q", width, height, m.(menuModel).chosen)
			}
		}
	}
}

// A terminal with fewer lines than the menu gets the part of it the cursor
// is in. The line break after the last line and the title are the first to
// go, and the status stays above the selected action while there is room.
func TestMenuInAShortTerminal(t *testing.T) {
	whole := []string{
		"JSM Ops Migrator",
		"────────────────",
		"",
		"✓ Logged in to acme.atlassian.net,",
		"  organization org-1",
		"→ Next: choose Plan to read PagerDuty and JSM",
		"",
		"> Plan    read PagerDuty and JSM and build a",
		"          new plan",
		"  Apply   write the confirmed plan to JSM",
		"          Operations",
		"  Resume  continue an apply that was paused",
		"          or interrupted",
		"  Pause   stop an apply running in another",
		"          window after its current write",
		"  Login   store or change the credentials,",
		"          site and organization",
		"  Quit",
		"",
		"↑/↓ move • enter choose • q quit",
	}
	down, end, up := press(tea.KeyDown, ""), press(tea.KeyEnd, ""), press(tea.KeyUp, "")
	for _, c := range []struct {
		height int
		keys   []tea.KeyPressMsg
		want   []string
	}{
		// With room for the line that follows the last line break, the menu
		// is as it is in any taller terminal.
		{21, nil, append(slices.Clone(whole), "")},
		{20, nil, whole},
		{19, nil, whole[3:]},
		{17, nil, whole[3:]},
		{16, nil, whole[3:19]},
		{8, nil, whole[3:11]},
		{8, []tea.KeyPressMsg{down}, []string{
			"  organization org-1",
			"→ Next: choose Plan to read PagerDuty and JSM",
			"",
			"  Plan    read PagerDuty and JSM and build a",
			"          new plan",
			"> Apply   write the confirmed plan to JSM",
			"          Operations",
			"  Resume  continue an apply that was paused",
		}},
		// Under the last action come the keys.
		{8, []tea.KeyPressMsg{end}, []string{
			"          or interrupted",
			"  Pause   stop an apply running in another",
			"          window after its current write",
			"  Login   store or change the credentials,",
			"          site and organization",
			"> Quit",
			"",
			"↑/↓ move • enter choose • q quit",
		}},
		{8, []tea.KeyPressMsg{end, up}, []string{
			"          Operations",
			"  Resume  continue an apply that was paused",
			"          or interrupted",
			"  Pause   stop an apply running in another",
			"          window after its current write",
			"> Login   store or change the credentials,",
			"          site and organization",
			"  Quit",
		}},
		// With no room for what follows the selected action, it is all
		// there is, and in one line its first line.
		{2, nil, whole[7:9]},
		{1, nil, whole[7:8]},
	} {
		m, _ := commandMenu().Update(tea.WindowSizeMsg{Width: 46, Height: c.height})
		for _, k := range c.keys {
			m, _ = m.Update(k)
		}
		if view, _ := onScreen(m, c.height); !slices.Equal(view, c.want) {
			t.Errorf("%d lines, keys %v: got:\n%s\nwant:\n%s", c.height, c.keys, strings.Join(view, "\n"), strings.Join(c.want, "\n"))
		}
	}
}

// The terminal can be resized while the menu is up: the menu follows the
// cursor in what is left of it, and is whole again once there is room.
func TestMenuFollowsTheTerminalsHeight(t *testing.T) {
	m, _ := commandMenu().Update(tea.WindowSizeMsg{Width: 46, Height: 40})
	for _, it := range commandActions {
		whole, _ := onScreen(m, 40)
		for _, height := range []int{8, 3, 12, 1, 40} {
			m, _ = m.Update(tea.WindowSizeMsg{Width: 46, Height: height})
			view, shown := onScreen(m, height)
			if len(view) > height || !slices.ContainsFunc(shown, func(line string) bool { return strings.HasPrefix(line, "> "+it.Label) }) {
				t.Errorf("%s, resized to %d lines: the menu takes %d lines:\n%s", it.Label, height, len(view), strings.Join(shown, "\n"))
			}
		}
		if view, _ := onScreen(m, 40); !slices.Equal(view, whole) {
			t.Errorf("%s, back at 40 lines: got:\n%s\nwant:\n%s", it.Label, strings.Join(view, "\n"), strings.Join(whole, "\n"))
		}
		m, _ = m.Update(press(tea.KeyDown, ""))
	}
}
