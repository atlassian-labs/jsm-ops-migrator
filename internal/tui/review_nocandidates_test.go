package tui

import (
	"bytes"
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// planAgain is what the caller adds to the reason of an email whose
// accounts the plan did not keep.
const planAgain = "This plan did not keep the accounts the email matched. Run 'jsm-ops-migrator plan' again: the new plan lists them to choose from."

// withoutCandidates is sevenUsers as a plan from before the candidates were
// kept shows them: the ambiguous email has no accounts, and the caller says
// so in its reason.
func withoutCandidates() Review {
	r := sevenUsers()
	u := &r.Users[5]
	u.Candidates, u.NoCandidates = nil, true
	u.Reason += " " + planAgain
	return r
}

const (
	noticeNoCandidates = "This plan did not keep this email's accounts: run plan again to choose one."
	noticeOneAccount   = "This email matched one account at most: ← and → change the decision."
)

// An email that matched more than one account in a plan that kept none of
// them has nothing to choose from. Its details say how to get them, and
// Enter, which would open the candidates, says that the plan did not keep
// them and to plan again: not that the email matched one account at most,
// which is false. The notice is whole at 80 columns, and stays when the
// terminal is too short for the details. The arrows still turn the
// decision between defer and skip, which is all there is to decide.
func TestEnterOnAnEmailWithoutItsCandidatesSaysToPlanAgain(t *testing.T) {
	var m tea.Model = newReviewModel(NewTheme(true, false), withoutCandidates())
	m, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	on, _ := reviewing(t, m, "↓↓↓↓↓")
	screen := reviewScreen(on)
	for _, s := range []string{
		"> ambiguous@example.com",
		"Proposed: review_ambiguous\n",
		"Conflicting directory records for this exact email. This plan did not keep the\naccounts the email matched. Run 'jsm-ops-migrator plan' again: the new plan\nlists them to choose from.\n",
		"Decision: defer, not saved yet\n",
	} {
		if !strings.Contains(screen, s) {
			t.Errorf("the details miss %q:\n%s", s, screen)
		}
	}
	if strings.Contains(screen, "can be chosen") {
		t.Errorf("the details count candidates the plan does not have:\n%s", screen)
	}

	entered, ended := reviewing(t, on, "⏎")
	if ended || entered.mode != listMode || entered.notice != noticeNoCandidates {
		t.Fatalf("after Enter: ended %v, mode %v, notice %q", ended, entered.mode, entered.notice)
	}
	if screen := reviewScreen(entered); !strings.Contains(screen, noticeNoCandidates+"\n") || strings.Contains(screen, "one account at most") {
		t.Errorf("the screen after Enter:\n%s", screen)
	}
	for _, size := range [][2]int{{80, 10}, {80, 6}, {80, 3}} {
		short, _ := entered.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		if screen := reviewScreen(short.(reviewModel)); !strings.Contains(screen, noticeNoCandidates) {
			t.Errorf("at %dx%d the notice is not on the screen:\n%s", size[0], size[1], screen)
		}
	}

	// Defer and skip are all the selector turns through, and neither arrow
	// opens candidates that are not there.
	for keys, want := range map[string]string{"→": Skip, "→→": Defer, "←": Skip, "←←": Defer} {
		if turned, _ := reviewing(t, on, keys); turned.mode != listMode || turned.choices[5] != (ReviewChoice{Decision: want}) {
			t.Errorf("after %s: mode %v, decision %+v, want %s", keys, turned.mode, turned.choices[5], want)
		}
	}
}

// The other users are told what they were: Enter on an email that matched
// one account at most says so, and Enter on an ambiguous email with its
// candidates opens them.
func TestEnterElsewhereSaysWhatItDid(t *testing.T) {
	var m tea.Model = newReviewModel(NewTheme(true, false), withoutCandidates())
	m, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	for keys, email := range map[string]string{"⏎": "operator@example.com", "↓⏎": "missing@example.com", "↓↓↓↓⏎": "inactive@example.com"} {
		if got, _ := reviewing(t, m, keys); got.mode != listMode || got.notice != noticeOneAccount {
			t.Errorf("Enter on %s: mode %v, notice %q", email, got.mode, got.notice)
		}
	}
	var kept tea.Model = newReviewModel(NewTheme(true, false), sevenUsers())
	kept, _ = kept.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if got, _ := reviewing(t, kept, "↓↓↓↓↓⏎"); got.mode != candidatesMode || got.notice != "" {
		t.Errorf("Enter on an email with its candidates: mode %v, notice %q", got.mode, got.notice)
	}
}

// Where the terminal gets lines only, the review reads the reason out with
// the user, so the admin hears why there is no account to accept and how to
// get one, and is offered defer and skip.
func TestTheLineReviewSaysWhyAnEmailHasNoCandidates(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	// Only the three who need review, each kept as it is, then leave.
	choices, saved, err := ReviewMappings(context.Background(), strings.NewReader("1\n\n\n\n2\n"), &out, false, withoutCandidates())
	if err != nil || saved || choices != nil {
		t.Fatalf("choices %v, saved %v, err %v\n%s", choices, saved, err, out.String())
	}
	want := "User 6 of 7: ambiguous@example.com\nPagerDuty user P6, role user\nProposed: review_ambiguous\n" +
		"Conflicting directory records for this exact email. " + planAgain + "\n" +
		"Decision\n1. Defer: leave unresolved\n2. Skip: leave out of this plan\nEnter a number between 1 and 2 (Enter keeps 1): "
	if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "Candidate ") {
		t.Errorf("output misses %q, or names a candidate:\n%s", want, out.String())
	}
}
