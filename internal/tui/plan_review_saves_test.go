package tui

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// No save starts once the screen is gone, and the review waits only for
// the saves that did start: a save the program never ran is not waited
// for.
func TestNoSaveStartsOnceTheScreenIsGone(t *testing.T) {
	g := &saveGate{}
	if !g.enter() {
		t.Fatal("a save could not start while the screen was up")
	}
	closed := make(chan struct{})
	go func() { g.close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("the gate closed while a save was under way")
	case <-time.After(20 * time.Millisecond):
	}
	g.leave()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the gate did not close once the save was back")
	}
	if g.enter() {
		t.Error("a save started after the gate was closed")
	}
	// One that never started is not waited for.
	done := make(chan struct{})
	go func() { (&saveGate{}).close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("an empty gate did not close")
	}
}

// The review comes back whenever its command is canceled, also in the
// moment a key starts a save: the program may drop that save before it
// runs, and nothing waits for it then.
func TestACanceledReviewComesBackWhileASaveStarts(t *testing.T) {
	asAScreen(t)
	for i := range 300 {
		var saved [][]ReviewChoice
		r := savedHere(&saved, nil)
		r.OpenUsers = true
		ctx, cancel := context.WithCancel(context.Background())
		back := make(chan struct{})
		go func() {
			_, _ = ReviewPlan(ctx, strings.NewReader("p\r"), io.Discard, false, r)
			close(back)
		}()
		time.Sleep(time.Duration(i%5) * time.Millisecond)
		cancel()
		select {
		case <-back:
		case <-time.After(10 * time.Second):
			t.Fatalf("run %d: the review did not come back after its command was canceled", i)
		}
	}
}

// waitingInput gives the keys it has, and then fails once it is told to:
// a terminal that goes away while the review is up.
type waitingInput struct {
	keys  io.Reader
	fail  chan struct{}
	given bool
}

func (w *waitingInput) Read(p []byte) (int, error) {
	if !w.given {
		w.given = true
		return w.keys.Read(p)
	}
	<-w.fail
	return 0, errors.New("the terminal went away")
}

// A save that is under way when the screen goes by itself is called off,
// and the review waits for it no longer than that takes.
func TestASaveIsCalledOffWhenTheScreenGoes(t *testing.T) {
	asAScreen(t)
	started, input := make(chan struct{}), &waitingInput{keys: strings.NewReader("p\r"), fail: make(chan struct{})}
	var once sync.Once
	var saved [][]ReviewChoice
	r := savedHere(&saved, nil)
	r.OpenUsers = true
	calledOff := false
	r.SaveUsers = func(ctx context.Context, _ []ReviewChoice) (string, error) {
		once.Do(func() { close(started) })
		select {
		case <-ctx.Done():
			calledOff = true
			return "", ctx.Err()
		case <-time.After(30 * time.Second):
			return "", errors.New("the save was never called off")
		}
	}
	back := make(chan struct{})
	go func() {
		_, _ = ReviewPlan(context.Background(), input, io.Discard, false, r)
		close(back)
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the save did not start")
	}
	close(input.fail)
	select {
	case <-back:
	case <-time.After(10 * time.Second):
		t.Fatal("the review waited for a save it could have called off")
	}
	if !calledOff {
		t.Error("the save was not called off")
	}
}

// What is pasted while a save runs waits with the keys around it, and
// lands where they put it.
func TestAPasteDuringASaveWaitsWithTheKeys(t *testing.T) {
	var saved [][]ReviewChoice
	m, _ := planning(t, planSized(savedHere(&saved, nil), 110, 36), "5p")
	next, save := m.Update(press(tea.KeyEnter, ""))
	// While the decisions are saved: the items, a search, a paste, Enter.
	for _, k := range typed("2/") {
		next, _ = next.Update(k)
	}
	next, _ = next.Update(tea.PasteMsg{Content: "users/P7"})
	next, _ = next.Update(press(tea.KeyEnter, ""))
	if waiting := next.(planModel); len(waiting.pending) != 4 || waiting.section != usersSection || waiting.query != "" {
		t.Fatalf("%d waiting, section %d, query %q", len(waiting.pending), waiting.section, waiting.query)
	}
	// The save is back: the keys and the paste are taken in their order.
	after := done(t, next, save)
	if after.section != itemsSection || after.query != "users/P7" || len(after.items.shown) != 1 || len(after.pending) != 0 {
		t.Errorf("section %d, query %q, %d items shown, %d waiting", after.section, after.query, len(after.items.shown), len(after.pending))
	}
	// Two keys given to one model each wait in a list of their own.
	after.saving, after.pending = "Saving", []tea.Msg{press('1', "1")}
	one, _ := after.Update(press('2', "2"))
	two, _ := after.Update(press('3', "3"))
	if a, b := one.(planModel).pending[1].(tea.KeyPressMsg).Text, two.(planModel).pending[1].(tea.KeyPressMsg).Text; a != "2" || b != "3" {
		t.Errorf("the waiting keys of two copies: %q and %q", a, b)
	}
}

// What a save says, an error or what it recorded, is cleaned the way what
// is typed is: it cannot move the cursor or turn the text around either.
func TestWhatASaveSaysCannotReachTheTerminalAsControl(t *testing.T) {
	var saved [][]ReviewChoice
	fail := errors.New("refused\u009b2J by the\u202e directory")
	m, _ := planning(t, planSized(savedHere(&saved, &fail), 110, 36), "5p")
	next, cmd := m.Update(press(tea.KeyEnter, ""))
	if got := done(t, next, cmd).render(); strings.ContainsAny(got, "\u009b\u202e") || !strings.Contains(got, "Not saved: refused 2J by the directory") {
		t.Errorf("an error on screen: %q", got)
	}
	r := savedHere(&saved, nil)
	r.SaveUsers = func(context.Context, []ReviewChoice) (string, error) { return "Recorded\u009b for\u202e plan v2.", nil }
	m, _ = planning(t, planSized(r, 110, 36), "5p")
	next, cmd = m.Update(press(tea.KeyEnter, ""))
	if got := done(t, next, cmd).render(); strings.ContainsAny(got, "\u009b\u202e") || !strings.Contains(got, "Recorded  for plan v2.") {
		t.Errorf("what was recorded on screen: %q", got)
	}
}

// What a key could not do is said until the next key, in whatever section
// that one is pressed: it does not come back with the section.
func TestANoticeOfTheUsersGoesWithTheNextKey(t *testing.T) {
	m, _ := planning(t, planSized(elevenItems(), 110, 36), "5⏎")
	if m.users.notice == "" {
		t.Fatal("enter on a user with one account at most said nothing")
	}
	back, _ := planning(t, m, "2↓↓5")
	if got := planScreen(back); back.users.notice != "" || strings.Contains(got, "matched one account at most") {
		t.Errorf("the notice came back with the section:\n%s", got)
	}
}

// However long an error is, the keys and the line under the cursor stay
// on the screen with it.
func TestALongErrorLeavesTheKeysOnScreen(t *testing.T) {
	var saved [][]ReviewChoice
	fail := errors.New(strings.Repeat("the directory did not answer in time, ", 40) + "at last")
	for _, size := range [][2]int{{30, 12}, {50, 18}, {80, 24}} {
		m, _ := planning(t, planSized(savedHere(&saved, &fail), size[0], size[1]), "5p")
		next, cmd := m.Update(press(tea.KeyEnter, ""))
		lines := strings.Split(planScreen(done(t, next, cmd)), "\n")
		shown := strings.Join(lines, "\n")
		if len(lines) > size[1]-1 || !strings.HasSuffix(lines[len(lines)-1], "leave") || !strings.Contains(shown, "\n> ") ||
			strings.Count(shown, "the directory") > 3*3 || !strings.Contains(shown, "…") {
			t.Errorf("%dx%d: %d lines:\n%s", size[0], size[1], len(lines), shown)
		}
	}
}

// The details of an item have room for the decision of its user at its
// longest, so a decision that is changed never pushes a line out.
func TestAnItemsDetailsHaveRoomForAChangedDecision(t *testing.T) {
	saved := ReviewChoice{Decision: Accept, Account: "id-1"}
	r := PlanReview{
		Title: "Plan v1", Made: "Made now.", Counts: [][]string{{"Step", "verify"}, {"users", "1"}},
		Items: []PlanItem{{Key: "users/P1", Action: "verify", Summary: "Verify the account.", Calls: true, User: 1}},
		Users: &Review{Title: "Review user mappings: plan v1", Users: []ReviewUser{{
			Email: "operator@example.com", Source: "PagerDuty user P1, role admin", Proposed: "map_existing",
			Account: "acct-1", AccountID: "id-1", Access: "yes", Acceptable: true, Saved: saved,
		}}},
	}
	// Saved, the decision takes a line. Turned to defer, it says what is
	// saved in its place, which takes two at this width.
	m, _ := planning(t, planSized(r, 60, 30), "2")
	if got := planScreen(m); !strings.Contains(got, "\nUser mapping of operator@example.com: accept acct-1, saved\n") {
		t.Fatalf("the details with the decision saved:\n%s", got)
	}
	m, _ = planning(t, m, "5→2")
	if got := planScreen(m); !strings.Contains(got, "\nUser mapping of operator@example.com: defer, not saved yet;\nsaved: accept acct-1\n") || strings.Contains(got, "more") {
		t.Errorf("the details after the decision was changed:\n%s", got)
	}
}
