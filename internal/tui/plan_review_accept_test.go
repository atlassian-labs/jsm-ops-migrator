package tui

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// acceptedHere is fourMessages with an accept that records what it was
// called with, and saves the reason as it is given or fails as the test
// says.
func acceptedHere(accepted *[][2]string, fail *error) PlanReview {
	r := fourMessages()
	// Without its blocker: a plan with one takes no decisions.
	r.Messages = r.Messages[1:]
	// The reasons as the file holds them: those the plan opens with, and
	// every one saved since.
	reasons := map[string]string{}
	for _, msg := range r.Messages {
		if msg.Reason != "" {
			reasons[msg.ID] = msg.Reason
		}
	}
	r.Accept = func(_ context.Context, id, reason string) (map[string]string, error) {
		*accepted = append(*accepted, [2]string{id, reason})
		if fail != nil && *fail != nil {
			return nil, *fail
		}
		reasons[id] = reason
		return maps.Clone(reasons), nil
	}
	return r
}

// A warning is accepted where it is read: a on it asks why it is
// acceptable, and Enter saves what was typed as its reason. The list and
// the front page then say it is accepted.
func TestAWarningIsAcceptedWithAReasonTypedOnTheScreen(t *testing.T) {
	var accepted [][2]string
	m, _ := planning(t, planSized(acceptedHere(&accepted, nil), 110, 34), "3")
	if got := planScreen(m); !strings.Contains(got, "\n  Class        Message             Accepted  About     What it says") ||
		!strings.Contains(got, "\n> warning      stakeholder_access  not yet   users/P4  A stakeholder gets standard access.\n  manual task  inactive                      users/P5") ||
		!strings.HasSuffix(got, "\n↑/↓ message • a accept • enter its item • d in full • f filter • 1-5 section • q leave") {
		t.Errorf("the messages of a plan with a warning to accept:\n%s", got)
	}

	// The reason is typed above the keys that end it, and the keys of the
	// screen are letters meanwhile.
	typing, _ := planning(t, m, "aseats are bought first, q1")
	if got := planScreen(typing); typing.section != messagesSection ||
		!strings.HasSuffix(got, "\n\nWhy is this acceptable? seats are bought first, q1█\nenter accept • esc back") {
		t.Errorf("typing a reason:\n%s", got)
	}
	// Esc leaves the warning as it was, and nothing typed is no reason.
	if left, _ := planning(t, typing, "⎋"); left.typing != notTyping || len(accepted) != 0 {
		t.Errorf("esc: typing %d, %d accepted", left.typing, len(accepted))
	}
	empty, _ := planning(t, m, "a  ⏎")
	if got := planScreen(empty); empty.typing != typingReason || len(accepted) != 0 ||
		!strings.HasSuffix(got, "\nType why this is acceptable, or press esc.\nWhy is this acceptable?   █\nenter accept • esc back") {
		t.Errorf("enter on nothing:\n%s", got)
	}

	next, cmd := typing.Update(press(tea.KeyEnter, ""))
	if saving := next.(planModel); saving.saving != "Saving the reason for users/P4/stakeholder_access" || saving.typing != notTyping {
		t.Fatalf("enter: saving %q, typing %d", saving.saving, saving.typing)
	}
	saved := done(t, next, cmd)
	if len(accepted) != 1 || accepted[0] != [2]string{"users/P4/stakeholder_access", "seats are bought first, q1"} {
		t.Fatalf("accepted %v", accepted)
	}
	if got := planScreen(saved); !strings.Contains(got, "\n> warning      stakeholder_access  yes       users/P4") ||
		!strings.Contains(got, "\nA stakeholder gets standard access.\nAccepted, because: seats are bought first, q1\n") ||
		strings.Contains(got, "Apply runs only after") || !strings.Contains(got, "\n✓ Accepted users/P4/stakeholder_access.\n↑/↓ message •") {
		t.Errorf("after the reason was saved:\n%s", got)
	}
	front, _ := planning(t, saved, "1")
	if got := planScreen(front); !strings.Contains(got, "\n  ✓ 1 warning accepted\n  - Apply: 8 calls, after the line above\n") {
		t.Errorf("the front page after the reason was saved:\n%s", got)
	}
	// Accepted again, the warning opens with its reason, to change.
	if again, _ := planning(t, saved, "a"); again.typed != "seats are bought first, q1" {
		t.Errorf("a on an accepted warning opened with %q", again.typed)
	}
	// The front page opens the warnings on the first one still to accept.
	two := acceptedHere(&accepted, nil)
	two.Messages = append([]PlanMessage{{Class: WarningMessage, ID: "user_seats", Code: "user_seats", Text: seatsText, Reason: "known"}}, two.Messages...)
	opened, _ := planning(t, planSized(two, 110, 34), "↓↓⏎")
	if got := planScreen(opened); !strings.Contains(got, "\n  warning      user_seats          yes       the plan") || !strings.Contains(got, "\n> warning      stakeholder_access  not yet   users/P4") {
		t.Errorf("enter on the warnings:\n%s", got)
	}
	if got := planScreen(planSized(two, 110, 34)); !strings.Contains(got, "\n  ! 1 warning to accept, 1 accepted\n") {
		t.Errorf("the front page with one of two accepted:\n%s", got)
	}
}

// A reason that cannot be saved says why and leaves the warning to
// accept. Only a warning takes a reason, and only in a plan that takes
// decisions.
func TestAReasonThatIsNotSavedLeavesTheWarningToAccept(t *testing.T) {
	var accepted [][2]string
	fail := errors.New("the workspace cannot be written to")
	m, _ := planning(t, planSized(acceptedHere(&accepted, &fail), 110, 34), "3aknown")
	next, cmd := m.Update(press(tea.KeyEnter, ""))
	failed := done(t, next, cmd)
	if got := planScreen(failed); failed.unaccepted() != 1 || !strings.Contains(got, "  not yet   users/P4") ||
		!strings.Contains(got, "\n✗ Not saved: the workspace cannot be written to\n↑/↓ message •") {
		t.Errorf("after a reason that was not saved:\n%s", got)
	}
	if other, _ := planning(t, failed, "↓a"); other.typing != notTyping || other.notice != "Only a warning is accepted with a reason." {
		t.Errorf("a on a manual task: typing %d, notice %q", other.typing, other.notice)
	}

	blocked := fourMessages()
	blocked.Accept = acceptedHere(&accepted, nil).Accept
	if got, _ := planning(t, planSized(blocked, 110, 34), "3↓a"); got.typing != notTyping || got.notice != "This plan has a blocker: decisions are for the plan that follows its fix." {
		t.Errorf("a in a plan with a blocker: typing %d, notice %q", got.typing, got.notice)
	}
	old := acceptedHere(&accepted, nil)
	old.ReadOnly = "Plan v2 is not the latest plan version."
	if got, _ := planning(t, planSized(old, 110, 34), "3a"); got.typing != notTyping || got.notice != "Nothing can be decided for this plan: the Overview says why." {
		t.Errorf("a in a plan nothing can be decided for: typing %d, notice %q", got.typing, got.notice)
	}
	none := acceptedHere(&accepted, nil)
	none.Accept = nil
	if got, _ := planning(t, planSized(none, 110, 34), "3a"); got.typing != notTyping || got.notice != "A warning cannot be accepted from here." {
		t.Errorf("a without a way to save: typing %d, notice %q", got.typing, got.notice)
	}
	// A preview has no warning to accept: apply never runs it.
	preview := acceptedHere(&accepted, nil)
	preview.Preview, preview.ReadOnly = true, "This is a read-only contact preview."
	if got := planScreen(func() planModel { m, _ := planning(t, planSized(preview, 110, 34), "3"); return m }()); strings.Contains(got, "Accepted") || strings.Contains(got, "a accept") {
		t.Errorf("the messages of a preview:\n%s", got)
	}
}

// With every warning accepted and the user mappings saved, nothing stands
// before apply.
func TestNothingStandsBeforeApplyOnceAllIsDecided(t *testing.T) {
	var accepted [][2]string
	r := acceptedHere(&accepted, nil)
	r.Messages[0].Reason = "known"
	for i := range r.Users.Users {
		r.Users.Users[i].Saved = startChoice(r.Users.Users[i])
	}
	if got := planScreen(planSized(r, 110, 34)); !strings.Contains(got, "\nBefore apply\n> ✓ No blockers\n  ✓ User mappings saved: 4 accept, 3 defer, 0 skip\n  ✓ 1 warning accepted\n  → Apply: 8 calls\n") {
		t.Errorf("a plan with everything decided:\n%s", got)
	}
}

// Where the terminal gets lines only, each warning is read out and its
// reason asked for on a line. An empty line leaves the warning as it is.
func TestTheWarningsAreAcceptedByLine(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	var accepted [][2]string
	var out bytes.Buffer
	r := acceptedHere(&accepted, nil)
	r.Messages = append([]PlanMessage{{Class: WarningMessage, ID: "user_seats", Code: "user_seats", Text: seatsText,
		Todo: "Apply runs only after this warning is accepted, with a reason."}}, r.Messages...)
	// The warnings: leave the first, give the second a reason; then the
	// messages, and leave.
	if _, err := ReviewPlan(context.Background(), strings.NewReader("5\n\nthe owner agreed\n2\n7\n"), &out, false, r); err != nil {
		t.Fatal(err)
	}
	if len(accepted) != 1 || accepted[0] != [2]string{"users/P4/stakeholder_access", "the owner agreed"} {
		t.Fatalf("accepted %v\n%s", accepted, out.String())
	}
	for _, s := range []string{
		"4. User mappings (7, 2 need review)\n5. Accept the warnings\n6. Plan again\n7. Leave\n",
		"\nWarning user_seats: " + seatsText + "\nWhy is this acceptable? (Enter leaves it as it is): ",
		"\nWarning users/P4/stakeholder_access: A stakeholder gets standard access.\nWhy is this acceptable? (Enter leaves it as it is): Accepted users/P4/stakeholder_access.\n",
		"\n1 warning left to accept.\n",
		"\nWarning users/P4/stakeholder_access: A stakeholder gets standard access.\n   Accepted, because: the owner agreed\n",
		"\nWarning user_seats: " + seatsText + "\n   Apply runs only after this warning is accepted, with a reason.\n",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}
	// A reason that is not saved says why, and a plan nothing can be
	// decided for lists its warnings and asks nothing.
	out.Reset()
	fail := errors.New("the workspace cannot be written to")
	if _, err := ReviewPlan(context.Background(), strings.NewReader("5\nknown\n7\n"), &out, false, acceptedHere(&accepted, &fail)); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "Not saved: the workspace cannot be written to\n\n1 warning left to accept.\n") {
		t.Errorf("a reason that was not saved:\n%s", got)
	}
	out.Reset()
	old := acceptedHere(&accepted, nil)
	old.ReadOnly = "Plan v2 is not the latest plan version."
	if _, err := ReviewPlan(context.Background(), strings.NewReader("5\n7\n"), &out, false, old); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "Why is this acceptable?") || !strings.Contains(got, "\nNothing can be decided for this plan: the Overview says why.\n") {
		t.Errorf("a plan nothing can be decided for:\n%s", got)
	}
}

// decided is a plan with its user mappings saved and its warning
// accepted: nothing stands before apply.
func decided() PlanReview {
	var accepted [][2]string
	r := acceptedHere(&accepted, nil)
	r.Messages[0].Reason = "known"
	for i := range r.Users.Users {
		r.Users.Users[i].Saved = startChoice(r.Users.Users[i])
	}
	return r
}

// The front page is where the review is left for the next step: Enter on
// apply, once nothing stands before it, and r to plan again. Both end the
// review and say what was asked for.
func TestTheReviewIsLeftForApplyOrForANewPlan(t *testing.T) {
	m := planSized(decided(), 110, 34)
	if got := planScreen(m); !strings.HasSuffix(got, "\n↑/↓ move • enter open • r plan again • 1-5 section • q leave") {
		t.Errorf("the keys of the front page:\n%s", got)
	}
	if left, ended := planning(t, m, "↓↓↓⏎"); !ended || left.next != NextApply {
		t.Errorf("enter on apply: ended %v, next %q", ended, left.next)
	}
	if left, ended := planning(t, m, "r⏎"); !ended || left.next != NextPlan {
		t.Errorf("r, enter: ended %v, next %q", ended, left.next)
	}
	if left, ended := planning(t, m, "q"); !ended || left.next != "" {
		t.Errorf("q: ended %v, next %q", ended, left.next)
	}
	// r is a key of the front page alone, and a letter where one is typed.
	if in, ended := planning(t, m, "2r3ar"); ended || in.next != "" || in.typed != "knownr" {
		t.Errorf("r elsewhere: ended %v, next %q, typed %q", ended, in.next, in.typed)
	}
	// Decisions that are not saved would be gone with a new plan: r says
	// so, and plans nothing.
	changed, ended := planning(t, m, "5→1r")
	if ended || changed.next != "" || changed.notice != "Save the user decisions first, or leave them: planning again drops what is not saved." {
		t.Errorf("r with a decision not saved: ended %v, next %q, notice %q", ended, changed.next, changed.notice)
	}
	// A plan nothing can be decided for is still left for a new one.
	old := elevenItems()
	old.ReadOnly = "Plan v2 is not the latest plan version."
	if left, ended := planning(t, planSized(old, 110, 34), "r⏎"); !ended || left.next != NextPlan {
		t.Errorf("r, enter on an earlier version: ended %v, next %q", ended, left.next)
	}
}

// The screen and the numbered questions both give back what the operator
// asked for on the way out.
func TestReviewPlanSaysWhatWasAskedForOnTheWayOut(t *testing.T) {
	asAScreen(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	for keys, want := range map[string]string{"q": "", "r\r": NextPlan, "\x1b[B\x1b[B\x1b[B\r": NextApply, "2r\x1b": ""} {
		got, err := ReviewPlan(ctx, strings.NewReader(keys), &out, false, decided())
		if err != nil || got.Next != want {
			t.Errorf("%q: next %q, %v, want %q", keys, got.Next, err, want)
		}
	}

	t.Setenv("ACCESSIBLE", "1")
	out.Reset()
	got, err := ReviewPlan(context.Background(), strings.NewReader("6\n"), &out, false, decided())
	if err != nil || got.Next != NextApply || !strings.Contains(out.String(), "5. Accept the warnings\n6. Apply this plan: 8 calls\n7. Plan again\n8. Leave\n") {
		t.Errorf("apply by number: next %q, %v\n%s", got.Next, err, out.String())
	}
	// A plan with something left to decide does not offer apply, and
	// offers it once that is saved.
	var accepted [][2]string
	r := acceptedHere(&accepted, nil)
	for i := range r.Users.Users {
		r.Users.Users[i].Saved = startChoice(r.Users.Users[i])
	}
	out.Reset()
	got, err = ReviewPlan(context.Background(), strings.NewReader("5\nthe owner agreed\n6\n"), &out, false, r)
	if err != nil || got.Next != NextApply || strings.Count(out.String(), "Apply this plan") != 1 ||
		!strings.Contains(out.String(), "5. Accept the warnings\n6. Plan again\n7. Leave\n") {
		t.Errorf("apply once the warning is accepted: next %q, %v\n%s", got.Next, err, out.String())
	}
	out.Reset()
	if got, err = ReviewPlan(context.Background(), strings.NewReader("6\n\n"), &out, false, r); err != nil || got.Next != NextPlan {
		t.Errorf("plan again by number: next %q, %v", got.Next, err)
	}
}
