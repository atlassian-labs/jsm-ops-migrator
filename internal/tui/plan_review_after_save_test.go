package tui

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// A save that recorded the decisions and failed after that has them as
// saved: apply goes by them, so the screen does, and it says what is left
// to do in place of what was recorded.
func TestASaveThatRecordedTheDecisionsHasThemAsSaved(t *testing.T) {
	var saved [][]ReviewChoice
	var fail error = Recorded{Err: errors.New("recorded 7 mapping decisions for plan v2, but their receipt is still to write: no room")}
	m, _ := planning(t, planSized(savedHere(&saved, &fail), 110, 40), "5→p")
	next, cmd := m.Update(press(tea.KeyEnter, ""))
	after := done(t, next, cmd)
	if got := planScreen(after); after.users.changed() != 0 || strings.Contains(got, "Not saved") ||
		!strings.Contains(got, "\n7 users: 3 accept, 4 defer, 0 skip\n") ||
		!strings.Contains(got, "\n> changed@example.com      propose_invite    ‹ defer ›\n") ||
		!strings.Contains(got, "\nDecision: defer, saved\n") ||
		!strings.Contains(got, "\n✗ Recorded 7 mapping decisions for plan v2, but their receipt is still to write: no room\n↑/↓ user •") {
		t.Errorf("after a save that recorded the decisions and then failed, with %d changes:\n%s", after.users.changed(), got)
	}
	// The front page counts apply's calls by them, and leaving asks nothing:
	// no decision is left to lose.
	front, _ := planning(t, after, "1")
	if got := planScreen(front); !strings.Contains(got, "\n  ✓ User mappings saved: 3 accept, 4 defer, 0 skip\n") ||
		!strings.Contains(got, "Apply: 6 calls, 2 left out by the user mappings") {
		t.Errorf("the front page after it:\n%s", got)
	}
	if left, _ := planning(t, front, "q"); !left.done {
		t.Errorf("q after it did not leave:\n%s", planScreen(left))
	}

	// One that recorded nothing leaves them as they were.
	fail = errors.New("approval requires an active account with the organization admin role")
	m, _ = planning(t, planSized(savedHere(&saved, &fail), 110, 40), "5→p")
	next, cmd = m.Update(press(tea.KeyEnter, ""))
	if failed := done(t, next, cmd); failed.users.changed() != 1 || failed.calls != 8 {
		t.Errorf("after a save that recorded nothing: %d changes, %d calls", failed.users.changed(), failed.calls)
	}
}

// The list of the items that make a call is made again after a save: an
// item whose call the saved decisions leave out is no longer in it. The
// search stays, and the cursor goes to the next item still listed.
func TestTheItemsThatCallAreListedAgainAfterASave(t *testing.T) {
	var saved [][]ReviewChoice
	m, _ := planning(t, planSized(savedHere(&saved, nil), 110, 40), "2f/users/access⏎")
	if got := planScreen(m); len(m.items.shown) != 4 || !strings.Contains(got, ">  1  users/access/P1  create") {
		t.Fatalf("the items that call and match the search, %d of them:\n%s", len(m.items.shown), got)
	}
	// The first user is deferred and the decisions are saved.
	m, _ = planning(t, m, "5→p")
	next, cmd := m.Update(press(tea.KeyEnter, ""))
	items, _ := planning(t, done(t, next, cmd), "2")
	if got := planScreen(items); len(items.items.shown) != 3 || items.query != "users/access" || strings.Contains(got, "users/access/P1") ||
		!strings.Contains(got, "\n11 items in the order apply takes them • 6 make a call, 2 left out by the user mappings\n") ||
		!strings.Contains(got, ">  3  users/access/P2  create") {
		t.Errorf("the same list after the save, %d items, search %q:\n%s", len(items.items.shown), items.query, got)
	}
}

// The items by line say what the screen says under an item: what is
// decided for its user, and what apply does with a call that waits for
// that user.
func TestTheItemsByLineSayWhatApplyDoesWithACall(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	r := elevenItems()
	for i, u := range r.Users.Users {
		r.Users.Users[i].Saved = startChoice(u)
	}
	r.Users.Users[0].Saved = ReviewChoice{Decision: Defer}
	var out bytes.Buffer
	// The items, then leave.
	if _, err := ReviewPlan(context.Background(), strings.NewReader("1\n7\n"), &out, false, r); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"\n  Apply: 6 calls, 2 left out by the user mappings, after the line above\n",
		"\n1. users/access/P1 create: " + inviteSummary + "\n   New since v1\n   Sends: {\"email\":\"changed@example.com\"}\n   Needed by users/P1\n" +
			"   User mapping of changed@example.com: defer, saved\n" +
			"   Left out: the saved user mappings defer this user, so apply makes no call for this item.\n2. users/P1 verify: ",
		"   After users/access/P2\n   User mapping of missing@example.com: accept, saved\n   Runs: this user is accepted in the saved user mappings.\n5. users/P3 skip: ",
		// An item that makes no call says what is decided for its user alone.
		"\n5. users/P3 skip: PagerDuty invitation is pending.\n   User mapping of pending@example.com: defer, saved\n6. ",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}
}

// twoWarnings is acceptedHere with a second warning to accept.
func twoWarnings(accepted *[][2]string) PlanReview {
	r := acceptedHere(accepted, nil)
	r.Messages = append([]PlanMessage{{Class: WarningMessage, ID: "users/P7/other_site", Code: "other_site", About: "users/P7",
		Text: "The account is on another site.", Todo: "Apply runs only after this warning is accepted, with a reason."}}, r.Messages...)
	return r
}

// A save reads again what every warning is accepted with, where apply reads
// it: a reason someone gave another warning there since the review opened
// is on the screen after it, and one that was taken out there is gone.
func TestASavedReasonShowsWhatTheOtherWarningsAreAcceptedWithNow(t *testing.T) {
	var accepted [][2]string
	r := twoWarnings(&accepted)
	save := r.Accept
	r.Accept = func(ctx context.Context, id, reason string) (map[string]string, error) {
		reasons, err := save(ctx, id, reason)
		// Typed into the file while the review was open.
		reasons["users/P4/stakeholder_access"] = "seats are bought first"
		return reasons, err
	}
	m, _ := planning(t, planSized(r, 110, 34), "3aknown")
	next, cmd := m.Update(press(tea.KeyEnter, ""))
	after := done(t, next, cmd)
	if got := planScreen(after); after.unaccepted() != 0 ||
		!strings.Contains(got, "\n> warning      other_site          yes       users/P7  The account is on another site.\n  warning      stakeholder_access  yes       users/P4") ||
		!strings.Contains(got, "\nAccepted, because: known\n") {
		t.Errorf("after a save that read another warning's reason, %d left:\n%s", after.unaccepted(), got)
	}

	// The other way: the reason the review opened with is no longer there.
	r = twoWarnings(&accepted)
	r.Messages[1].Reason = "seats are bought first"
	r.Accept = func(_ context.Context, id, reason string) (map[string]string, error) {
		return map[string]string{id: reason}, nil
	}
	m, _ = planning(t, planSized(r, 110, 34), "3aknown")
	next, cmd = m.Update(press(tea.KeyEnter, ""))
	if after := done(t, next, cmd); after.unaccepted() != 1 || after.plan.Messages[1].Reason != "" {
		t.Errorf("after a save that no longer found the other reason: %d left, %+v", after.unaccepted(), after.plan.Messages[1])
	}
}

// A warning says why apply would refuse the acceptance file as it is,
// until a reason saved from the review has written the file anew.
func TestAWarningSaysWhyApplyWouldRefuseTheAcceptanceFile(t *testing.T) {
	const refused = `As it is, the acceptance file does not accept this plan: accepted twice: "users/P4/stakeholder_access". A reason saved here writes the file anew.`
	var accepted [][2]string
	r := acceptedHere(&accepted, nil)
	r.Refused = refused
	m, _ := planning(t, planSized(r, 110, 34), "3")
	if got := strings.Join(strings.Fields(planScreen(m)), " "); !strings.Contains(got, "Apply runs only after this warning is accepted, with a reason. "+refused) {
		t.Errorf("a warning of a plan whose acceptance file apply would refuse:\n%s", planScreen(m))
	}
	typing, _ := planning(t, m, "aseats are bought first")
	next, cmd := typing.Update(press(tea.KeyEnter, ""))
	if got := planScreen(done(t, next, cmd)); strings.Contains(got, "As it is") || !strings.Contains(got, "\nAccepted, because: seats are bought first\n") {
		t.Errorf("after a reason was saved:\n%s", got)
	}

	// By line, the messages say the same.
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	if _, err := ReviewPlan(context.Background(), strings.NewReader("2\n7\n"), &out, false, r); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\n   Apply runs only after this warning is accepted, with a reason. "+refused+"\n") {
		t.Errorf("the messages by line:\n%s", got)
	}
}
