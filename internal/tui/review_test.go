package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// sevenUsers is a plan's users of every kind: two with an account to
// accept, two left out by policy, and three who need review, one of them
// with an email that matched two directory records. An account's ID is not
// the text it is shown as, as it is for an ID that had to be made fit for
// a terminal.
func sevenUsers() Review {
	return Review{
		Title:  "Review user mappings: plan v1",
		Saving: "Saving records these decisions in this workspace only.",
		Users: []ReviewUser{
			{Email: "operator@example.com", Source: "PagerDuty user P1, role admin", Proposed: "map_existing",
				Reason: "Active exact match with JSM access on the target site.", Account: "account-1", AccountID: "id-1", Access: "yes", Acceptable: true},
			{Email: "missing@example.com", Source: "PagerDuty user P2, role user", Proposed: "review_directory_miss",
				Reason: "No user in your Atlassian organization’s directory matched this PagerDuty email.", NeedsReview: true},
			{Email: "pending@example.com", Source: "PagerDuty user P3, role user", Proposed: "exclude_pending", Reason: "PagerDuty invitation is pending."},
			{Email: "stakeholder@example.com", Source: "PagerDuty user P4, role read_only_limited_user", Proposed: "exclude_stakeholder",
				Reason: "Stakeholders are excluded by default."},
			{Email: "inactive@example.com", Source: "PagerDuty user P5, role user", Proposed: "review_inactive",
				Reason: "The directory did not confirm an active account.", NeedsReview: true},
			{Email: "ambiguous@example.com", Source: "PagerDuty user P6, role user", Proposed: "review_ambiguous",
				Reason: "Conflicting directory records for this exact email.", NeedsReview: true,
				Candidates: []ReviewCandidate{
					{ID: "id-amb1", Account: "amb1", Facts: "account active, organization membership active, JSM access yes"},
					{ID: "id-amb2", Account: "amb2", Facts: "account active, organization membership active, JSM access unknown",
						Problem: "Active exact match; target-site JSM access is unknown."},
				}},
			{Email: "other-site@example.com", Source: "PagerDuty user P7, role user", Proposed: "propose_access",
				Reason: "Active exact match needs JSM access on the target site.", Account: "account-7", AccountID: "id-7", Access: "no", Acceptable: true},
		},
	}
}

// typed are the key presses of a line of letters, with the arrows for the
// arrow keys, ⏎ for Enter, ⎋ for Esc and ⌫ for Backspace.
func typed(keys string) []tea.KeyPressMsg {
	special := map[rune]rune{'↓': tea.KeyDown, '↑': tea.KeyUp, '←': tea.KeyLeft, '→': tea.KeyRight, '⏎': tea.KeyEnter, '⎋': tea.KeyEscape, '⌫': tea.KeyBackspace}
	var out []tea.KeyPressMsg
	for _, r := range keys {
		if code, ok := special[r]; ok {
			out = append(out, press(code, ""))
		} else {
			out = append(out, press(r, string(r)))
		}
	}
	return out
}

// reviewing is the review after the keys, and whether the last one ended
// it.
func reviewing(t *testing.T, m tea.Model, keys string) (reviewModel, bool) {
	t.Helper()
	var cmd tea.Cmd
	for _, k := range typed(keys) {
		m, cmd = m.Update(k)
	}
	return m.(reviewModel), cmd != nil
}

func reviewScreen(m reviewModel) string { return escapeRe.ReplaceAllString(m.render(), "") }

func decisions(m reviewModel) string {
	words := make([]string, len(m.choices))
	for i := range m.choices {
		words[i] = said(m, i)
	}
	return strings.Join(words, ", ")
}

// said is the decision of one user, as the review names it.
func said(m reviewModel, user int) string { return m.review.Users[user].words(m.choices[user]) }

// asProposed is what the decisions of sevenUsers start as: accept where the
// plan proposes an account that can be accepted, and defer everywhere else.
const asProposed = "accept account-1, defer, defer, defer, defer, defer, accept account-7"

// The review lists every user with the login email, the proposed action
// and the decision, shows the reason for the one under the cursor, and
// narrows to the users who need review and back.
func TestReviewListsEveryUserAndFiltersToThoseWhoNeedReview(t *testing.T) {
	m := newReviewModel(NewTheme(true, false), sevenUsers())
	want := strings.Join([]string{
		"Review user mappings: plan v1",
		"─────────────────────────────",
		"7 users: 2 accept, 5 defer, 0 skip • not saved",
		"Showing all users, 3 need review",
		"",
		"  Login email              Proposed                 Decision",
		"> operator@example.com     map_existing           ‹ accept ›",
		"  missing@example.com      review_directory_miss    defer",
		"  pending@example.com      exclude_pending          defer",
		"  stakeholder@example.com  exclude_stakeholder      defer",
		"  inactive@example.com     review_inactive          defer",
		"  ambiguous@example.com    review_ambiguous         defer",
		"  other-site@example.com   propose_access           accept",
		"",
		"operator@example.com, PagerDuty user P1, role admin",
		"Proposed: map_existing, account account-1, JSM access yes",
		"Active exact match with JSM access on the target site.",
		"Decision: accept account-1, not saved yet",
		"",
		"",
		"",
		"↑/↓ user • ←/→ decision • enter candidates • f filter • p save • q leave",
	}, "\n")
	if got := reviewScreen(m); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	// The filter keeps the cursor on its user, or on the next one shown.
	m, _ = reviewing(t, m, "↓↓f")
	got := reviewScreen(m)
	for _, s := range []string{
		"Showing only the users who need review\n",
		"  missing@example.com      review_directory_miss    defer\n> inactive@example.com     review_inactive        ‹ defer ›\n  ambiguous@example.com    review_ambiguous         defer\n",
		"inactive@example.com, PagerDuty user P5, role user\nProposed: review_inactive\nThe directory did not confirm an active account.\n",
	} {
		if !strings.Contains(got, s) {
			t.Errorf("filtered: misses %q:\n%s", s, got)
		}
	}
	for _, s := range []string{"operator@", "pending@", "stakeholder@", "other-site@"} {
		if strings.Contains(got, s) {
			t.Errorf("filtered: still shows %s:\n%s", s, got)
		}
	}
	m, _ = reviewing(t, m, "f")
	if i, _ := m.current(); len(m.shown) != 7 || m.review.Users[i].Email != "inactive@example.com" {
		t.Errorf("back to all users: %d shown, cursor on %d", len(m.shown), i)
	}
	// With the filter on and nobody to review, the list says so, and the
	// keys of a decision have no user to change.
	none := sevenUsers()
	none.Users = none.Users[:1]
	if m, _ = reviewing(t, newReviewModel(NewTheme(true, false), none), "f→←⏎"); !strings.Contains(reviewScreen(m), "No user needs review.") || decisions(m) != "accept account-1" {
		t.Errorf("an empty list: %s\n%s", decisions(m), reviewScreen(m))
	}
}

// Every decision starts set: accept where the plan proposes an account that
// can be accepted, and defer everywhere else. The left and right arrows
// turn the decision of the user under the cursor through the ones it can
// have, and a decision that changed has a star.
func TestReviewDecisionsStartSetAndTurnWithTheArrowKeys(t *testing.T) {
	start := newReviewModel(NewTheme(true, false), sevenUsers())
	if decisions(start) != asProposed {
		t.Fatalf("the decisions start as %s", decisions(start))
	}
	// A user with an account to accept turns through all three, both ways.
	for keys, want := range map[string]string{"→": "defer", "→→": "skip", "→→→": "accept account-1", "←": "skip", "←←": "defer", "l": "defer", "h": "skip"} {
		if m, _ := reviewing(t, start, keys); said(m, 0) != want {
			t.Errorf("%s: %s, want %s", keys, said(m, 0), want)
		}
	}
	// One without has nothing to accept.
	for keys, want := range map[string]string{"↓→": "skip", "↓→→": "defer", "↓←": "skip"} {
		if m, _ := reviewing(t, start, keys); said(m, 1) != want {
			t.Errorf("%s: %s, want %s", keys, said(m, 1), want)
		}
	}

	m, _ := reviewing(t, start, "→↓→↓")
	if got := decisions(m); got != "defer, skip, defer, defer, defer, defer, accept account-7" {
		t.Errorf("decisions: %s", got)
	}
	got := reviewScreen(m)
	for _, s := range []string{
		"7 users: 1 accept, 5 defer, 1 skip • not saved\n",
		"  operator@example.com     map_existing             defer    *\n",
		"  missing@example.com      review_directory_miss    skip     *\n",
		"> pending@example.com      exclude_pending        ‹ defer ›\n",
		"  other-site@example.com   propose_access           accept\n",
	} {
		if !strings.Contains(got, s) {
			t.Errorf("misses %q:\n%s", s, got)
		}
	}
	// Turned back to what it was, a decision has no star.
	if m, _ = reviewing(t, m, "↑←"); strings.Contains(reviewScreen(m), "‹ defer ›  *") || !strings.Contains(reviewScreen(m), "> missing@example.com      review_directory_miss  ‹ defer ›\n") {
		t.Errorf("turned back:\n%s", reviewScreen(m))
	}
	// Enter is for candidates, which this user has none of.
	if m, _ = reviewing(t, m, "⏎"); m.mode != listMode || !strings.Contains(reviewScreen(m), "This email matched one account at most: ← and → change the decision.") {
		t.Errorf("after Enter:\n%s", reviewScreen(m))
	}
	// The colors come with a theme that has them, and only then.
	colored, _ := reviewing(t, newReviewModel(NewTheme(true, true), sevenUsers()), "→")
	if !strings.Contains(colored.render(), "\x1b[") || strings.Contains(m.render(), "\x1b[") {
		t.Error("the review must be colored exactly when its theme is")
	}
}

// An email that matched more than one directory record shows each record
// with what tells them apart. Only an account that can be chosen is, and the
// user can be left unresolved instead. Turning the decision to accept opens
// the candidates too, because an accept names one of them.
func TestReviewChoosesAmongTheCandidates(t *testing.T) {
	m, _ := reviewing(t, newReviewModel(NewTheme(true, false), sevenUsers()), "f↓↓")
	if !strings.Contains(reviewScreen(m), "2 candidates, 1 can be chosen: press enter to choose\n") {
		t.Fatalf("the list must say the user has candidates:\n%s", reviewScreen(m))
	}
	m, _ = reviewing(t, m, "⏎")
	want := strings.Join([]string{
		"Review user mappings: plan v1 › ambiguous@example.com",
		"─────────────────────────────────────────────────────",
		"PagerDuty user P6, role user",
		"Conflicting directory records for this exact email.",
		"",
		"Which Atlassian account is this person's?",
		"",
		"> amb1",
		"    account active, organization membership active, JSM access yes",
		"  amb2",
		"    account active, organization membership active, JSM access unknown",
		"    Cannot be chosen: Active exact match; target-site JSM access is unknown.",
		"  Leave unresolved (defer)",
		"",
		"",
		"↑/↓ move • enter choose • esc back",
	}, "\n")
	if got := reviewScreen(m); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	// The second record's access is unknown, so it is shown and not chosen.
	m, _ = reviewing(t, m, "↓⏎")
	if m.mode != candidatesMode || decisions(m) != asProposed || !strings.Contains(reviewScreen(m), "This account cannot be chosen.") {
		t.Errorf("an account that cannot be chosen: %s\n%s", decisions(m), reviewScreen(m))
	}
	m, _ = reviewing(t, m, "↑⏎")
	if m.mode != listMode || said(m, 5) != "accept amb1" {
		t.Errorf("after choosing: mode %d, %s", m.mode, decisions(m))
	}
	if got := reviewScreen(m); !strings.Contains(got, "> ambiguous@example.com    review_ambiguous       ‹ accept › *") || !strings.Contains(got, "Decision: accept amb1, not saved yet") {
		t.Errorf("the list after choosing:\n%s", got)
	}
	// Turned on, the decision drops the account. Turned back to accept, it
	// opens the candidates, and Esc there leaves the decision as it was.
	if m, _ = reviewing(t, m, "→"); m.mode != listMode || said(m, 5) != "defer" {
		t.Errorf("turned on: mode %d, %s", m.mode, said(m, 5))
	}
	if m, _ = reviewing(t, m, "←"); m.mode != candidatesMode || said(m, 5) != "defer" {
		t.Errorf("turned to accept: mode %d, %s", m.mode, said(m, 5))
	}
	if m, _ = reviewing(t, m, "⎋"); m.mode != listMode || said(m, 5) != "defer" {
		t.Errorf("after Esc: mode %d, %s", m.mode, said(m, 5))
	}
	// Chosen again, the candidates open on the account, and the last
	// option leaves the user unresolved.
	m, _ = reviewing(t, m, "←⏎⏎")
	if got := reviewScreen(m); m.mode != candidatesMode || !strings.Contains(got, "> amb1  (chosen)") {
		t.Errorf("the candidates again:\n%s", got)
	}
	if m, _ = reviewing(t, m, "↓↓↓⏎"); m.mode != listMode || decisions(m) != asProposed {
		t.Errorf("left unresolved: mode %d, %s", m.mode, decisions(m))
	}

	// An email none of whose records can be chosen has no accept to turn
	// to, and still shows its records.
	none := Review{Title: "Review user mappings: plan v1", Users: []ReviewUser{{
		Email: "unsure@example.com", Source: "PagerDuty user P8, role user", Proposed: "review_ambiguous", NeedsReview: true,
		Candidates: []ReviewCandidate{{Account: "gone-1", Facts: "account inactive", Problem: "The directory did not confirm an active account."}},
	}}}
	stuck := newReviewModel(NewTheme(true, false), none)
	for keys, want := range map[string]string{"→": "skip", "→→": "defer", "←": "skip"} {
		if m, _ := reviewing(t, stuck, keys); m.mode != listMode || said(m, 0) != want {
			t.Errorf("%s: mode %d, %s, want %s", keys, m.mode, said(m, 0), want)
		}
	}
	if m, _ := reviewing(t, stuck, "⏎"); m.mode != candidatesMode || !strings.Contains(reviewScreen(m), "Cannot be chosen: The directory did not confirm an active account.") {
		t.Errorf("the records of an email nothing can be chosen for:\n%s", reviewScreen(m))
	}
}

// Two accounts that read the same on a screen stay two: a choice is of the
// account's ID, never of the text it is shown as.
func TestAccountsThatReadTheSameStayApart(t *testing.T) {
	twins := Review{Title: "Review user mappings: plan v1", Users: []ReviewUser{{
		Email: "twins@example.com", Source: "PagerDuty user P9, role user", Proposed: "review_ambiguous", NeedsReview: true,
		Candidates: []ReviewCandidate{{ID: "first", Account: "same", Facts: "account active"}, {ID: "second", Account: "same", Facts: "account active"}},
	}}}
	m, _ := reviewing(t, newReviewModel(NewTheme(true, false), twins), "⏎↓⏎")
	if m.choices[0] != (ReviewChoice{Accept, "second"}) || said(m, 0) != "accept same" {
		t.Fatalf("chose %+v, shown as %q", m.choices[0], said(m, 0))
	}
	// Only the one chosen is marked, and the cursor opens on it.
	m, _ = reviewing(t, m, "⏎")
	if got := reviewScreen(m); strings.Count(got, "(chosen)") != 1 || !strings.Contains(got, "  same\n    account active\n> same  (chosen)\n") {
		t.Errorf("the candidates after choosing the second:\n%s", got)
	}
	if m, _ = reviewing(t, m, "↑⏎"); m.choices[0] != (ReviewChoice{Accept, "first"}) {
		t.Errorf("chose %+v", m.choices[0])
	}
}

// The preview says what saving does and counts the decisions, telling the
// accepts the plan proposed from the candidates the admin chose. Enter
// saves and Esc goes back to the list.
func TestReviewPreviewsAndSaves(t *testing.T) {
	// Saved untouched, the review records the decisions it started with.
	untouched, _ := reviewing(t, newReviewModel(NewTheme(true, false), sevenUsers()), "p")
	if got := reviewScreen(untouched); !strings.Contains(got, "  accept  2  (2 as proposed)\n  defer   5\n  skip    0\n") {
		t.Errorf("the preview of an untouched review:\n%s", got)
	}
	if saved, ended := reviewing(t, untouched, "⏎"); !ended || !saved.saved || decisions(saved) != asProposed {
		t.Errorf("an untouched review: ended %v, saved %v, %s", ended, saved.saved, decisions(saved))
	}

	m, _ := reviewing(t, newReviewModel(NewTheme(true, false), sevenUsers()), "→↓↓→↓↓↓⏎⏎p")
	want := strings.Join([]string{
		"Review user mappings: plan v1 › preview",
		"───────────────────────────────────────",
		"Saving records these decisions in this workspace only.",
		"",
		"  accept  2  (1 as proposed, 1 a chosen candidate)",
		"  defer   4",
		"  skip    1",
		"",
		"To save:",
		"  operator@example.com     defer",
		"  missing@example.com      defer",
		"  pending@example.com      skip",
		"  stakeholder@example.com  defer",
		"  inactive@example.com     defer",
		"  ambiguous@example.com    accept amb1",
		"  other-site@example.com   accept account-7",
		"",
		"enter save • esc back to the list",
	}, "\n")
	if got := reviewScreen(m); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if back, ended := reviewing(t, m, "⎋"); back.mode != listMode || ended || back.saved {
		t.Errorf("Esc: mode %d, ended %v, saved %v", back.mode, ended, back.saved)
	}
	m, ended := reviewing(t, m, "⏎")
	wantChoices := []ReviewChoice{{Decision: Defer}, {Decision: Defer}, {Decision: Skip}, {Decision: Defer}, {Decision: Defer}, {Accept, "id-amb1"}, {Accept, "id-7"}}
	if !ended || !m.saved || !slices.Equal(m.final(), wantChoices) || m.render() != "" {
		t.Errorf("saved %v, ended %v, choices %v", m.saved, ended, m.final())
	}
}

// Leaving discards what the admin changed, so the review asks first when
// there is something to lose. Ctrl+C leaves at once.
func TestReviewLeavesWithoutSaving(t *testing.T) {
	start := newReviewModel(NewTheme(true, false), sevenUsers())
	// The decisions a review starts with are not the admin's work.
	for _, keys := range []string{"q", "⎋", "↓↓q"} {
		if m, ended := reviewing(t, start, keys); !ended || m.saved {
			t.Errorf("%s with nothing changed: ended %v, saved %v", keys, ended, m.saved)
		}
	}
	m, ended := reviewing(t, start, "→q")
	if got := reviewScreen(m); ended || m.mode != leaveMode ||
		!strings.Contains(got, "Leave without saving? 1 change is not saved.\ny leave without saving • n keep reviewing") {
		t.Fatalf("ended %v:\n%s", ended, got)
	}
	// Any key but y keeps the review, with its decisions.
	if kept, ended := reviewing(t, m, "n"); ended || kept.mode != listMode || said(kept, 0) != "defer" {
		t.Errorf("after n: ended %v, mode %d, %s", ended, kept.mode, decisions(kept))
	}
	if kept, ended := reviewing(t, m, "→"); ended || kept.mode != leaveMode || said(kept, 0) != "defer" {
		t.Errorf("after another key: ended %v, mode %d, %s", ended, kept.mode, decisions(kept))
	}
	if left, ended := reviewing(t, m, "y"); !ended || left.saved || left.render() != "" {
		t.Errorf("after y: ended %v, saved %v", ended, left.saved)
	}
	var model tea.Model = m
	model, cmd := model.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if cmd == nil || model.(reviewModel).saved {
		t.Error("Ctrl+C must leave without saving")
	}
}

// A review that was saved opens with its decisions, whatever the plan
// proposes. Only what differs from them is new.
func TestReviewOpensWithTheSavedChoices(t *testing.T) {
	r := sevenUsers()
	saved := []ReviewChoice{{Decision: Skip}, {Decision: Defer}, {Decision: Skip}, {Decision: Skip}, {Decision: Defer}, {Accept, "id-amb1"}, {Accept, "id-7"}}
	for i := range r.Users {
		r.Users[i].Saved = saved[i]
	}
	m := newReviewModel(NewTheme(true, false), r)
	got := reviewScreen(m)
	for _, s := range []string{
		"7 users: 2 accept, 2 defer, 3 skip\n",
		"> operator@example.com     map_existing           ‹ skip ›\n",
		"  ambiguous@example.com    review_ambiguous         accept\n",
		"Decision: skip, saved\n",
	} {
		if !strings.Contains(got, s) {
			t.Errorf("misses %q:\n%s", s, got)
		}
	}
	// Saved again as they are, the decisions are recorded again: that
	// writes a receipt that went missing, and names this admin.
	again, _ := reviewing(t, m, "p")
	if got := reviewScreen(again); again.mode != previewMode || !strings.Contains(got, "Changed since the last save:\n  Nothing: every decision is as it was saved.\n") {
		t.Errorf("a preview of nothing new:\n%s", got)
	}
	if again, ended := reviewing(t, again, "⏎"); !ended || !again.saved || !slices.Equal(again.final(), saved) {
		t.Errorf("saved again: ended %v, saved %v, %v", ended, again.saved, again.final())
	}
	// The candidates open on the account that was chosen.
	m, _ = reviewing(t, m, "→↓↓↓↓↓⏎")
	if got := reviewScreen(m); !strings.Contains(got, "> amb1  (chosen)") {
		t.Errorf("the candidates of a saved choice:\n%s", got)
	}
	m, _ = reviewing(t, m, "↓↓⏎")
	got = reviewScreen(m)
	for _, s := range []string{"7 users: 2 accept, 3 defer, 2 skip • 2 changed\n", "Decision: defer, not saved yet; saved: accept amb1\n"} {
		if !strings.Contains(got, s) {
			t.Errorf("after two changes: misses %q:\n%s", s, got)
		}
	}
	m, _ = reviewing(t, m, "p")
	got = reviewScreen(m)
	for _, s := range []string{
		"  accept  2  (2 as proposed)\n  defer   3\n  skip    2\n",
		"Changed since the last save:\n  operator@example.com   skip → accept account-1\n  ambiguous@example.com  accept amb1 → defer\n\n",
	} {
		if !strings.Contains(got, s) {
			t.Errorf("the preview misses %q:\n%s", s, got)
		}
	}
}

// The review fits the terminal at every size: no line is wider than it and
// there are never more lines than it has, with the user under the cursor
// always among them.
func TestReviewFitsTheTerminal(t *testing.T) {
	r := Review{Title: "Review user mappings: plan v12", Saving: "Saving records these decisions in this workspace only."}
	for i := range 60 {
		u := ReviewUser{
			Email:  fmt.Sprintf("a-rather-long-login-name-%02d@a-long-company-name.example.com", i),
			Source: fmt.Sprintf("PagerDuty user P%02d, role user", i), Proposed: "review_directory_miss", NeedsReview: i%2 == 0,
			Reason: "No user in your Atlassian organization’s directory matched this PagerDuty email. Choose defer while you confirm the person’s Atlassian login email.",
		}
		if i == 59 {
			u.Proposed = "review_ambiguous"
			for n := range 12 {
				u.Candidates = append(u.Candidates, ReviewCandidate{
					ID: fmt.Sprintf("id-%02d", n), Account: fmt.Sprintf("an-example-account-with-a-rather-long-id-%02d", n),
					Facts: "account active, organization membership active, JSM access unknown", Problem: "Active exact match; target-site JSM access is unknown.",
				})
			}
		}
		r.Users = append(r.Users, u)
	}
	for _, size := range []struct{ width, height int }{{80, 24}, {120, 50}, {50, 18}, {30, 12}, {200, 8}} {
		var m tea.Model = newReviewModel(NewTheme(true, true), r)
		m, _ = m.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
		fits := func(what string) {
			t.Helper()
			// A terminal of a usual size needs nothing cut to fit.
			if rm := m.(reviewModel); size.width >= 50 && size.height >= 18 && rm.screen() != rm.render() {
				t.Errorf("%dx%d, %s: the screen is laid out too large:\n%s", size.width, size.height, what, escapeRe.ReplaceAllString(rm.screen(), ""))
			}
			lines := strings.Split(m.(reviewModel).render(), "\n")
			if len(lines) > size.height-1 {
				t.Errorf("%dx%d, %s: %d lines", size.width, size.height, what, len(lines))
			}
			for _, l := range lines {
				if w := lipgloss.Width(l); w > size.width-1 {
					t.Errorf("%dx%d, %s: a line of %d columns: %q", size.width, size.height, what, w, escapeRe.ReplaceAllString(l, ""))
				}
			}
		}
		onScreen := func(what string) {
			t.Helper()
			rm := m.(reviewModel)
			i, _ := rm.current()
			name := fmt.Sprintf("name-%02d", i)
			if size.width >= 50 && !strings.Contains(reviewScreen(rm), "> ") {
				t.Errorf("%dx%d, %s: the cursor is not on screen", size.width, size.height, what)
			}
			if size.width >= 80 && !strings.Contains(reviewScreen(rm), name) {
				t.Errorf("%dx%d, %s: user %d is not on screen", size.width, size.height, what, i)
			}
		}
		fits("the list")
		for _, k := range []tea.KeyPressMsg{press(tea.KeyPgDown, ""), press(tea.KeyDown, ""), press(tea.KeyEnd, ""), press(tea.KeyPgUp, ""), press(tea.KeyHome, ""), press(tea.KeyEnd, "")} {
			m, _ = m.Update(k)
			fits("the list after " + k.String())
			onScreen("after " + k.String())
		}
		if i, _ := m.(reviewModel).current(); i != 59 {
			t.Fatalf("End must go to the last user, got %d", i)
		}
		m, _ = m.Update(press(tea.KeyEnter, ""))
		fits("the candidates")
		for range 12 {
			m, _ = m.Update(press(tea.KeyDown, ""))
			fits("the candidates, further down")
		}
		if size.height > 12 && !strings.Contains(reviewScreen(m.(reviewModel)), "> Leave unresolved (defer)") {
			t.Errorf("%dx%d: the option under the cursor is not on screen:\n%s", size.width, size.height, reviewScreen(m.(reviewModel)))
		}
		m, _ = m.Update(press(tea.KeyEscape, ""))
		m, _ = m.Update(press('p', "p"))
		fits("the preview")
	}
}

// manyUsers is a plan with n users. Every third one needs review.
func manyUsers(n int) Review {
	r := Review{Title: "Review user mappings: plan v3", Saving: "Saving records these decisions in this workspace only."}
	for i := range n {
		r.Users = append(r.Users, ReviewUser{
			Email: fmt.Sprintf("user-%02d@example.com", i+1), Source: fmt.Sprintf("PagerDuty user P%02d, role user", i+1),
			Proposed: "review_directory_miss", Reason: "No directory record matched this email.", NeedsReview: i%3 == 0,
		})
	}
	return r
}

// userLines are the lines of the list that hold a user.
func userLines(m reviewModel) []string {
	var out []string
	for _, l := range strings.Split(reviewScreen(m), "\n") {
		if strings.Contains(l, "@example.com") && strings.Contains(l, "review_directory_miss") {
			out = append(out, strings.TrimSpace(strings.TrimPrefix(l, ">")))
		}
	}
	return out
}

// The list is shown a page at a time, of 20 users at most however tall the
// terminal is. The arrows go on from one page to the next, n and b turn the
// page, and the list says which page it is on.
func TestReviewShowsTheUsersAPageAtATime(t *testing.T) {
	var model tea.Model = newReviewModel(NewTheme(true, false), manyUsers(45))
	model, _ = model.Update(tea.WindowSizeMsg{Width: 100, Height: 60})
	m := model.(reviewModel)
	page := func(m reviewModel, first, last, of string) {
		t.Helper()
		lines := userLines(m)
		if len(lines) == 0 || !strings.HasPrefix(lines[0], "user-"+first+"@") || !strings.HasPrefix(lines[len(lines)-1], "user-"+last+"@") ||
			!strings.Contains(reviewScreen(m), "Showing all users, 15 need review • page "+of+" (n next, b back)\n") {
			t.Errorf("want users %s to %s on page %s:\n%s", first, last, of, reviewScreen(m))
		}
	}
	on := func(m reviewModel, email string) {
		t.Helper()
		if i, _ := m.current(); m.review.Users[i].Email != email || !strings.Contains(reviewScreen(m), "> "+email) {
			t.Errorf("the cursor is on %s, want %s:\n%s", m.review.Users[i].Email, email, reviewScreen(m))
		}
	}
	if got := len(userLines(m)); got != maxPageRows {
		t.Fatalf("a page of a tall terminal holds %d users, want %d", got, maxPageRows)
	}
	page(m, "01", "20", "1 of 3")

	// The arrows go through a page and on to the next one, and back.
	m, _ = reviewing(t, m, strings.Repeat("↓", 19))
	page(m, "01", "20", "1 of 3")
	on(m, "user-20@example.com")
	m, _ = reviewing(t, m, "↓")
	page(m, "21", "40", "2 of 3")
	on(m, "user-21@example.com")
	m, _ = reviewing(t, m, "↑")
	page(m, "01", "20", "1 of 3")
	on(m, "user-20@example.com")

	// n and b turn the page, to its first user. The last page is shorter,
	// and there is none after it or before the first.
	m, _ = reviewing(t, m, "n")
	on(m, "user-21@example.com")
	m, _ = reviewing(t, m, "↓↓n")
	page(m, "41", "45", "3 of 3")
	on(m, "user-41@example.com")
	if m, _ = reviewing(t, m, "↓n"); len(userLines(m)) != 5 {
		t.Errorf("the last page holds %d users, want 5", len(userLines(m)))
	}
	on(m, "user-42@example.com")
	m, _ = reviewing(t, m, "b")
	page(m, "21", "40", "2 of 3")
	on(m, "user-21@example.com")
	m, _ = reviewing(t, m, "bb")
	page(m, "01", "20", "1 of 3")
	on(m, "user-01@example.com")
	var next tea.Model = m
	for _, k := range []tea.KeyPressMsg{press(tea.KeyPgDown, ""), press(tea.KeyPgDown, ""), press(tea.KeyPgUp, "")} {
		next, _ = next.Update(k)
	}
	page(next.(reviewModel), "21", "40", "2 of 3")
	next, _ = next.Update(press(tea.KeyEnd, ""))
	page(next.(reviewModel), "41", "45", "3 of 3")
	on(next.(reviewModel), "user-45@example.com")

	// A decision made on one page is kept on the others.
	m, _ = reviewing(t, m, "→nb")
	if got := reviewScreen(m); !strings.Contains(got, "> user-01@example.com  review_directory_miss  ‹ skip ›   *\n") {
		t.Errorf("back on the first page:\n%s", got)
	}
	// The users who need review fit one page, so it names no page.
	m, _ = reviewing(t, m, "f")
	if got := reviewScreen(m); len(userLines(m)) != 15 || !strings.Contains(got, "Showing only the users who need review\n") {
		t.Errorf("filtered: %d users\n%s", len(userLines(m)), got)
	}

	// A terminal with room for fewer than 20 users has shorter pages.
	model, _ = tea.Model(newReviewModel(NewTheme(true, false), manyUsers(45))).Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if short := model.(reviewModel); len(userLines(short)) != 9 || !strings.Contains(reviewScreen(short), "• page 1 of 5 (n next, b back)\n") {
		t.Errorf("a low terminal: %d users on the page\n%s", len(userLines(short)), reviewScreen(short))
	}
	// Few users are one page, with their details right under them however
	// tall the terminal is.
	model, _ = tea.Model(newReviewModel(NewTheme(true, false), sevenUsers())).Update(tea.WindowSizeMsg{Width: 80, Height: 60})
	if got := reviewScreen(model.(reviewModel)); strings.Contains(got, "page") ||
		!strings.Contains(got, "  other-site@example.com   propose_access           accept\n\noperator@example.com, PagerDuty user P1, role admin\n") {
		t.Errorf("seven users on a tall terminal:\n%s", got)
	}
}

// In accessible mode the review asks about one user at a time with numbered
// answers, and never redraws: a screen reader reads it as it comes. The
// answer an empty line keeps is the decision the screen would start on.
func TestReviewInAccessibleMode(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	// The users who need review, in order: skip the first, keep the second
	// as it is with an empty line, and accept the one candidate that can be
	// chosen. The 9 is not an answer, so the question comes again.
	choices, saved, err := ReviewMappings(context.Background(), strings.NewReader("1\n2\n\n9\n1\n1\n"), &out, false, sevenUsers())
	want := []ReviewChoice{{Accept, "id-1"}, {Decision: Skip}, {Decision: Defer}, {Decision: Defer}, {Decision: Defer}, {Accept, "id-amb1"}, {Accept, "id-7"}}
	if err != nil || !saved || !slices.Equal(choices, want) {
		t.Fatalf("choices %v, saved %v, err %v\n%s", choices, saved, err, out.String())
	}
	for _, s := range []string{
		"Review user mappings: plan v1\n",
		"7 users, 3 need review.\n",
		"Which users do you want to go through?\n1. Only the 3 who need review\n2. All 7 users\n3. None: go to the preview\nEnter a number between 1 and 3 (Enter keeps 1): ",
		"User 2 of 7: missing@example.com\nPagerDuty user P2, role user\nProposed: review_directory_miss\n",
		"Decision\n1. Defer: leave unresolved\n2. Skip: leave out of this plan\nEnter a number between 1 and 2 (Enter keeps 1): ",
		"Candidate amb1: account active, organization membership active, JSM access yes\n",
		"Candidate amb2: account active, organization membership active, JSM access unknown. Cannot be chosen: Active exact match; target-site JSM access is unknown.\n",
		"Decision\n1. Accept amb1\n2. Defer: leave unresolved\n3. Skip: leave out of this plan\nEnter a number between 1 and 3 (Enter keeps 2): ",
		"That is not a number between 1 and 3.\n",
		"Saving records these decisions in this workspace only.\n",
		"  accept  3  (2 as proposed, 1 a chosen candidate)\n  defer   3\n  skip    1\n",
		"To save:\n  operator@example.com     accept account-1\n",
		"Save these decisions?\n1. Save\n2. Leave without saving\nEnter a number between 1 and 2: ",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "operator@example.com\nPagerDuty") || strings.Contains(out.String(), "\x1b[") {
		t.Errorf("asked about a user who needs no review, or drew on the screen:\n%s", out.String())
	}

	// Every user, with the account to accept as the answer an empty line
	// keeps; then the admin leaves without saving. So does input that ends
	// early.
	for _, input := range []string{"2\n" + strings.Repeat("\n", 7) + "2\n", "2\n1\n"} {
		out.Reset()
		choices, saved, err = ReviewMappings(context.Background(), strings.NewReader(input), &out, false, sevenUsers())
		if err != nil || saved || choices != nil ||
			!strings.Contains(out.String(), "Decision\n1. Accept account-1\n2. Defer: leave unresolved\n3. Skip: leave out of this plan\nEnter a number between 1 and 3 (Enter keeps 1): ") {
			t.Errorf("input %q: choices %v, saved %v, err %v\n%s", input, choices, saved, err, out.String())
		}
	}
}

// The screen takes real key presses: the review runs as a program of its
// own on the alternate screen and leaves the terminal as it was.
func TestReviewMappingsTakesTheKeysOfATerminal(t *testing.T) {
	asAScreen(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	// Turn the first user's decision on, move to the ambiguous one, open
	// its candidates and choose the first, then preview and save.
	keys := "\x1b[C" + strings.Repeat("\x1b[B", 5) + "\r\rp\r"
	choices, saved, err := ReviewMappings(ctx, strings.NewReader(keys), &out, false, sevenUsers())
	want := []ReviewChoice{{Decision: Defer}, {Decision: Defer}, {Decision: Defer}, {Decision: Defer}, {Decision: Defer}, {Accept, "id-amb1"}, {Accept, "id-7"}}
	if err != nil || !saved || !slices.Equal(choices, want) {
		t.Fatalf("choices %v, saved %v, err %v", choices, saved, err)
	}
	if got := out.String(); !strings.HasPrefix(got, "\x1b[?1049h") || !strings.HasSuffix(got, "\x1b[?1049l") {
		t.Errorf("the review must open and leave the alternate screen: %q", got)
	}
	// Leaving with a decision changed asks first; y confirms.
	out.Reset()
	if choices, saved, err = ReviewMappings(ctx, strings.NewReader("\x1b[Cqy"), &out, false, sevenUsers()); err != nil || saved || choices != nil {
		t.Errorf("left without saving: choices %v, saved %v, err %v", choices, saved, err)
	}
	// A canceled command ends the review without saving.
	done, stop := context.WithCancel(context.Background())
	stop()
	if choices, saved, err = ReviewMappings(done, strings.NewReader(""), &out, false, sevenUsers()); err != nil || saved || choices != nil {
		t.Errorf("canceled: choices %v, saved %v, err %v", choices, saved, err)
	}
}

// From the menu, the session is on the alternate screen already: the review
// clears it and must not leave it, and it draws on the terminal, not into
// the copy the menu keeps for its result.
func TestReviewFromTheMenuKeepsTheScreen(t *testing.T) {
	asAScreen(t)
	f, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var copied bytes.Buffer
	if _, saved, err := ReviewMappings(ctx, strings.NewReader("q"), Tee(f, &copied), false, sevenUsers()); err != nil || saved {
		t.Fatalf("saved %v, err %v", saved, err)
	}
	data, _ := os.ReadFile(f.Name())
	if got := string(data); strings.Contains(got, "\x1b[?1049") || !strings.HasPrefix(got, "\x1b[H\x1b[2J") || !strings.HasSuffix(got, "\x1b[H\x1b[2J") {
		t.Errorf("the terminal got %q", got)
	}
	if copied.Len() != 0 {
		t.Errorf("the menu's copy got the review: %q", copied.String())
	}
}
