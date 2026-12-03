package tui

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// savedHere is elevenItems with a save that records what it was called
// with and answers as the test says.
func savedHere(saved *[][]ReviewChoice, fail *error) PlanReview {
	r := elevenItems()
	r.SaveUsers = func(_ context.Context, choices []ReviewChoice) (string, error) {
		*saved = append(*saved, choices)
		if fail != nil && *fail != nil {
			return "", *fail
		}
		return `Recorded 7 mapping decisions for plan v2, approved by "admin-account".`, nil
	}
	return r
}

// done runs the command a key started, as the program would, and gives
// its message back to the model.
func done(t *testing.T, m tea.Model, cmd tea.Cmd) planModel {
	t.Helper()
	if cmd == nil {
		t.Fatal("the key started nothing")
	}
	next, _ := m.Update(cmd())
	return next.(planModel)
}

// The plan's users are decided in the last section, which is the mappings
// review under the plan's title and its sections. Saving records the
// decisions and stays on the screen, and the front page then says they are
// saved.
func TestThePlanReviewDecidesAndSavesTheUserMappings(t *testing.T) {
	var saved [][]ReviewChoice
	m, _ := planning(t, planSized(savedHere(&saved, nil), 110, 36), "5")
	want := strings.Join([]string{
		"Plan v2 • acme.atlassian.net",
		"────────────────────────────",
		"  1 Overview    2 Items 11    3 Messages 1    4 Changes 5  ‹ 5 Users 7 ›",
		"",
		"7 users: 4 accept, 3 defer, 0 skip • not saved",
		"Showing all users, 2 need review",
		"",
		"  Login email              Proposed            Decision",
		"> changed@example.com      propose_invite    ‹ accept ›",
		"  missing@example.com      propose_invite      accept",
		"  pending@example.com      exclude_pending     defer",
		"  stakeholder@example.com  propose_invite      accept",
		"  inactive@example.com     review_inactive     defer",
		"  ambiguous@example.com    review_ambiguous    defer",
		"  other-site@example.com   propose_access      accept",
		"",
		"changed@example.com, PagerDuty user P1, role admin",
		"Proposed: propose_invite",
		"If approved, invite this login by email for JSM access, then wait for its Operations account.",
		"Decision: accept, not saved yet",
		"",
		"",
		"",
		"↑/↓ user • ←/→ decision • enter candidates • f filter • p save • 1-5 section • q leave",
	}, "\n")
	if got := planScreen(m); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	// The candidates and the preview are under the plan's title too, and
	// while either is up a number is not a section's key.
	chosen, _ := planning(t, m, "↓↓↓↓↓⏎1")
	if got := planScreen(chosen); chosen.section != usersSection || !strings.HasPrefix(got, "Plan v2 • acme.atlassian.net › ambiguous@example.com\n") ||
		!strings.Contains(got, "\n> amb1\n") {
		t.Errorf("the candidates:\n%s", got)
	}
	preview, _ := planning(t, m, "→p3")
	if got := planScreen(preview); preview.section != usersSection || !strings.HasPrefix(got, "Plan v2 • acme.atlassian.net › preview\n") ||
		!strings.Contains(got, "\n  changed@example.com      defer\n") {
		t.Errorf("the preview:\n%s", got)
	}

	// Enter in the preview saves. While the save runs the screen says so,
	// and its keys wait.
	var next tea.Model
	var cmd tea.Cmd
	next, cmd = preview.Update(press(tea.KeyEnter, ""))
	saving := next.(planModel)
	if got := planScreen(saving); saving.saving == "" || !strings.HasSuffix(got, "\n\nSaving the decisions for 7 users…\nctrl+c stop waiting") {
		t.Errorf("while saving:\n%s", got)
	}
	waited, _ := planning(t, saving, "1")
	if waited.section != usersSection || len(waited.pending) != 1 {
		t.Errorf("a key pressed during a save: section %d, %d keys waiting", waited.section, len(waited.pending))
	}
	// Once it is done, the screen says what was recorded, the decisions are
	// the saved ones, and the key that waited is taken.
	after := done(t, waited, cmd)
	wantChoices := []ReviewChoice{{Decision: Defer}, {Decision: Accept}, {Decision: Defer}, {Decision: Accept}, {Decision: Defer}, {Decision: Defer}, {Accept, "id-7"}}
	if len(saved) != 1 || !slices.Equal(saved[0], wantChoices) {
		t.Fatalf("saved %v, want %v", saved, wantChoices)
	}
	if got := planScreen(after); after.section != overviewSection || after.users.changed() != 0 || after.saving != "" ||
		!strings.Contains(got, "\n  ✓ User mappings saved: 3 accept, 4 defer, 0 skip\n  ! 1 warning to accept\n  - Apply: 6 calls, 2 left out by the user mappings, after the line above\n") ||
		!strings.HasSuffix(got, "\n\n✓ Recorded 7 mapping decisions for plan v2, approved by \"admin-account\".\n↑/↓ move • enter open • r plan again • 1-5 section • q leave") {
		t.Errorf("after the save:\n%s", got)
	}
	// What it recorded is said until the next key, and the users' list
	// shows the decisions as saved.
	users, _ := planning(t, after, "5")
	if got := planScreen(users); strings.Contains(got, "Recorded") || !strings.Contains(got, "7 users: 3 accept, 4 defer, 0 skip\n") ||
		!strings.Contains(got, "\nDecision: defer, saved\n") || strings.Contains(got, "*") {
		t.Errorf("the users after the save:\n%s", got)
	}
	// With nothing changed since, leaving asks nothing.
	if _, ended := planning(t, users, "q"); !ended {
		t.Error("q did not leave a review with nothing to lose")
	}
}

// A save that fails says why, above the keys, and keeps the decisions as
// they were made, to save again.
func TestASaveThatFailsKeepsTheDecisions(t *testing.T) {
	var saved [][]ReviewChoice
	fail := errors.New("approval requires an active account with the organization admin role")
	m, _ := planning(t, planSized(savedHere(&saved, &fail), 110, 36), "5→p")
	next, cmd := m.Update(press(tea.KeyEnter, ""))
	failed := done(t, next, cmd)
	if got := planScreen(failed); failed.users.changed() != 1 || !strings.Contains(got, "> changed@example.com      propose_invite    ‹ defer ›  *\n") ||
		!strings.Contains(got, "\n✗ Not saved: approval requires an active account with the organization admin role\n↑/↓ user •") {
		t.Errorf("after a save that failed:\n%s", got)
	}
	// Saving again, once it can be, records the same decisions.
	fail = nil
	again, _ := planning(t, failed, "p")
	next, cmd = again.Update(press(tea.KeyEnter, ""))
	if ok := done(t, next, cmd); len(saved) != 2 || !slices.Equal(saved[0], saved[1]) || ok.users.changed() != 0 || ok.said.Tone != Good {
		t.Errorf("saved %v, %d changes left, said %+v", saved, ok.users.changed(), ok.said)
	}
}

// Leaving asks before decisions that are not saved are dropped, from
// whatever section, and asks it where the decisions are.
func TestLeavingAsksBeforeUnsavedDecisionsAreDropped(t *testing.T) {
	var saved [][]ReviewChoice
	m, _ := planning(t, planSized(savedHere(&saved, nil), 110, 36), "5→1")
	if got := planScreen(m); !strings.Contains(got, "\n  → User mappings: not saved yet, 2 need review\n") {
		t.Errorf("the front page with a decision changed:\n%s", got)
	}
	asked, ended := planning(t, m, "q")
	if got := planScreen(asked); ended || asked.section != usersSection ||
		!strings.HasSuffix(got, "\nLeave without saving? 1 change is not saved.\ny leave without saving • n keep reviewing") {
		t.Errorf("q with a decision changed: ended %v\n%s", ended, got)
	}
	if kept, ended := planning(t, asked, "n"); ended || kept.users.mode != listMode || kept.users.changed() != 1 {
		t.Errorf("n: ended %v, mode %d", ended, kept.users.mode)
	}
	if _, ended := planning(t, asked, "y"); !ended || len(saved) != 0 {
		t.Errorf("y: ended %v, %d saves", ended, len(saved))
	}
	// Ctrl+C leaves at once, as it leaves every screen.
	next, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if !next.(planModel).done || cmd == nil {
		t.Error("ctrl+c did not leave")
	}

	// After a save, only what changed since is asked about.
	m, _ = planning(t, planSized(savedHere(&saved, nil), 110, 36), "5p")
	next, cmd = m.Update(press(tea.KeyEnter, ""))
	if again, _ := planning(t, done(t, next, cmd), "↓→1"); !strings.Contains(planScreen(again), "\n  → User mappings: 1 change is not saved\n") {
		t.Errorf("a decision changed after a save:\n%s", planScreen(again))
	}
}

// Ctrl+C during a save calls it off, and the review leaves once the save
// has come back: nothing is left writing behind it.
func TestCtrlCDuringASaveLeavesWhenItIsBack(t *testing.T) {
	var saved [][]ReviewChoice
	stopped := false
	m, _ := planning(t, planSized(savedHere(&saved, nil), 110, 36), "5p")
	m.stop = func() { stopped = true }
	next, cmd := m.Update(press(tea.KeyEnter, ""))
	next, quit := next.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if waiting := next.(planModel); !stopped || quit != nil || waiting.done || !waiting.leaving {
		t.Fatalf("ctrl+c during a save: stopped %v, done %v, leaving %v", stopped, waiting.done, waiting.leaving)
	}
	next, quit = next.Update(cmd())
	if !next.(planModel).done || quit == nil {
		t.Error("the review did not leave once the save was back")
	}
}

// A plan nothing can be decided for shows its users and what is proposed
// for them, and says why no decision is taken. So does a plan with a
// blocker: only a new plan gets past it, and that one needs its own
// review.
func TestAPlanNothingCanBeDecidedForShowsItsUsers(t *testing.T) {
	old := elevenItems()
	old.ReadOnly = "Plan v2 is not the latest plan version."
	for _, keys := range []string{"5→", "5p", "5↓↓↓↓↓⏎⏎"} {
		m, _ := planning(t, planSized(old, 110, 36), keys)
		if m.users.notice != "Nothing can be decided for this plan: the Overview says why." || m.users.changed() != 0 || m.users.mode == previewMode {
			t.Errorf("%q: notice %q, %d changes, mode %d", keys, m.users.notice, m.users.changed(), m.users.mode)
		}
	}
	// Its keys name none that changes or saves a decision, and neither does
	// Enter on a user whose email has no candidates.
	m, _ := planning(t, planSized(old, 110, 36), "5")
	if got := planScreen(m); !strings.HasSuffix(got, "\n↑/↓ user • enter candidates • f filter • 1-5 section • q leave") {
		t.Errorf("the keys of its users:\n%s", got)
	}
	if m, _ = planning(t, m, "⏎"); m.users.notice != "This email matched one account at most: there are no candidates to open." {
		t.Errorf("enter on a user without candidates: notice %q", m.users.notice)
	}
	// The candidates of an email are read there, and none is chosen.
	if m, _ = planning(t, m, "↓↓↓↓↓⏎"); m.users.mode != candidatesMode || !strings.HasSuffix(planScreen(m), "\n↑/↓ move • esc back") {
		t.Errorf("the candidates of an email, in mode %d:\n%s", m.users.mode, planScreen(m))
	}
	m, _ = planning(t, planSized(fourMessages(), 110, 36), "5→")
	if got := planScreen(m); !strings.Contains(got, "\nThis plan has a blocker: decisions are for the plan that follows its fix.\n↑/↓ user •") || m.users.changed() != 0 {
		t.Errorf("a plan with a blocker:\n%s", got)
	}
}

// Enter on an item opens the user it is decided with, and the item's
// details say what is decided for that user now.
func TestAnItemOpensTheUserItIsDecidedWith(t *testing.T) {
	m, _ := planning(t, planSized(elevenItems(), 110, 36), "5f↓→2↓↓↓↓↓↓")
	if got := planScreen(m); !strings.Contains(got, "\nusers/P4 • verify • changed since v1\n") ||
		!strings.Contains(got, "\nUser mapping of stakeholder@example.com: accept, not saved yet\n") {
		t.Errorf("the details of an item:\n%s", got)
	}
	// The filter of the users gives way, so the user is in the list.
	opened, _ := planning(t, m, "⏎")
	if got := planScreen(opened); opened.section != usersSection || opened.users.only != everyUser ||
		!strings.Contains(got, "\n> stakeholder@example.com  propose_invite    ‹ accept ›\n") {
		t.Errorf("enter on an item:\n%s", got)
	}
	// A plan without users has no such key.
	none := elevenItems()
	none.Users = nil
	plain, _ := planning(t, planSized(none, 110, 36), "2⏎5")
	if got := planScreen(plain); plain.section != itemsSection || strings.Contains(got, "enter its user") || strings.Contains(got, "Users") ||
		!strings.HasSuffix(got, "\n↑/↓ item • d in full • f filter • / search • 1-4 section • q leave") {
		t.Errorf("a plan without users:\n%s", got)
	}
}

// The screen takes real key presses, and its saves run beside it: the
// review comes back only once the save it started has.
func TestReviewPlanSavesFromARealScreen(t *testing.T) {
	asAScreen(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var saved [][]ReviewChoice
	r := savedHere(&saved, nil)
	slow := r.SaveUsers
	r.SaveUsers = func(ctx context.Context, choices []ReviewChoice) (string, error) {
		time.Sleep(50 * time.Millisecond)
		return slow(ctx, choices)
	}
	r.OpenUsers = true
	var out bytes.Buffer
	// Turn the first decision, save, and leave: the q waits for the save.
	if _, err := ReviewPlan(ctx, strings.NewReader("\x1b[Cp\rq"), &out, false, r); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0][0] != (ReviewChoice{Decision: Defer}) {
		t.Errorf("saved %v", saved)
	}
}

// Where the terminal gets lines only, the users are gone through with
// numbered questions, as the mappings review has them, and what is saved
// is said before the next question.
func TestThePlanReviewDecidesTheUsersByLine(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	var saved [][]ReviewChoice
	var out bytes.Buffer
	r := savedHere(&saved, nil)
	// The users, only the two who need review: skip the first and keep the
	// second, save, then leave.
	if _, err := ReviewPlan(context.Background(), strings.NewReader("4\n1\n2\n\n1\n7\n"), &out, false, r); err != nil {
		t.Fatal(err)
	}
	want := []ReviewChoice{{Decision: Accept}, {Decision: Accept}, {Decision: Defer}, {Decision: Accept}, {Decision: Skip}, {Decision: Defer}, {Accept, "id-7"}}
	if len(saved) != 1 || !slices.Equal(saved[0], want) {
		t.Fatalf("saved %v, want %v\n%s", saved, want, out.String())
	}
	for _, s := range []string{
		"4. User mappings (7, 2 need review)\n5. Accept the warnings\n6. Plan again\n7. Leave\n",
		"Review user mappings: plan v2\n",
		"Which users do you want to go through?\n1. Only the 2 who need review\n",
		"Save these decisions?\n1. Save\n2. Leave without saving\n",
		"\nRecorded 7 mapping decisions for plan v2, approved by \"admin-account\".\n\nWhat do you want to see or do?\n",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}

	// A save that fails says why, and leaving the users saves nothing.
	out.Reset()
	fail := errors.New("the directory is not reachable")
	r = savedHere(&saved, &fail)
	if _, err := ReviewPlan(context.Background(), strings.NewReader("4\n3\n1\n4\n3\n2\n7\n"), &out, false, r); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\nNot saved: the directory is not reachable\n") ||
		!strings.Contains(got, "\nLeft the user mappings without saving: the decisions are as they were.\n") || len(saved) != 2 {
		t.Errorf("%d saves:\n%s", len(saved), got)
	}
	// Opened on the users, the review is their questions alone: what the
	// save came to is the command's to say.
	out.Reset()
	r = savedHere(&saved, nil)
	r.OpenUsers = true
	if _, err := ReviewPlan(context.Background(), strings.NewReader("3\n1\n"), &out, false, r); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "Review user mappings: plan v2\n") || strings.Contains(got, "What do you want to see or do?") ||
		!strings.HasSuffix(got, "\nEnter a number between 1 and 2: ") || len(saved) != 3 {
		t.Errorf("opened on the users, %d saves:\n%s", len(saved), got)
	}
	// A plan nothing can be decided for lists its users and asks nothing.
	out.Reset()
	old := elevenItems()
	old.ReadOnly = "Plan v2 is not the latest plan version."
	if _, err := ReviewPlan(context.Background(), strings.NewReader("4\n7\n"), &out, false, old); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\nNothing can be decided for this plan: the Overview says why.\n"+
		"changed@example.com, PagerDuty user P1, role admin. Proposed: propose_invite. Saved decision: none\n") || strings.Contains(got, "Which users") {
		t.Errorf("a plan nothing can be decided for:\n%s", got)
	}
}
