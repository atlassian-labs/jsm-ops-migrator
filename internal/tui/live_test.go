package tui

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/bubbles/v2/spinner"
)

// lockedBuffer is a terminal a test can read while a spinner still draws on
// it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// What a command prints while a spinner runs lands above it, whole, and the
// spinner's line is gone once the work is done: the screen keeps only what
// was printed.
func TestActivityLeavesOnlyWhatWasPrinted(t *testing.T) {
	var out, errOut lockedBuffer
	s := NewScreen(&out, NewTheme(true, false))
	stderr := s.Above(&errOut)

	a := s.Activity("Reading PagerDuty")
	if _, err := s.Write([]byte("Read 100 users\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := stderr.Write([]byte("level=WARN msg=slow\n")); err != nil {
		t.Fatal(err)
	}
	// Long enough for the spinner to turn a few times after the lines.
	drawn := strings.Count(out.String(), "Reading PagerDuty")
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(out.String(), "Reading PagerDuty") < drawn+3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	turned := strings.Count(out.String(), "Reading PagerDuty") - drawn
	a.Done()
	a.Done()

	if got := LastLines(out.String(), 10); len(got) != 1 || got[0] != "Read 100 users" {
		t.Errorf("screen: %q", got)
	}
	if errOut.String() != "level=WARN msg=slow\n" {
		t.Errorf("stderr: %q", errOut.String())
	}
	if !strings.HasSuffix(out.String(), eraseLine) {
		t.Errorf("the spinner's line was left on the screen: %q", out.String())
	}
	if turned < 3 {
		t.Errorf("the spinner turned %d times", turned)
	}
	// Each line a command printed was written in one piece, after the
	// spinner's line was cleared.
	if !strings.Contains(out.String(), eraseLine+"Read 100 users\n") {
		t.Errorf("the printed line cut through the spinner: %q", out.String())
	}
}

// A line that is not finished keeps the spinner off the screen until it is:
// drawn there, the spinner would become part of that line.
func TestLiveLineWaitsForAnUnfinishedLine(t *testing.T) {
	var out lockedBuffer
	s := NewScreen(&out, NewTheme(true, false))
	s.mu.Lock()
	s.setLive("working")
	s.mu.Unlock()
	_, _ = s.Write([]byte("Plan v1: "))
	_, _ = s.Write([]byte("3 calls.\n"))
	s.mu.Lock()
	s.endLive(true)
	s.mu.Unlock()
	if want := eraseLine + "working" + eraseLine + "Plan v1: 3 calls.\n" + eraseLine + "working\n"; out.String() != want {
		t.Errorf("got  %q\nwant %q", out.String(), want)
	}
}

// After a few seconds the spinner says how long the work has taken.
func TestActivityShowsTheTimeItTakes(t *testing.T) {
	var out lockedBuffer
	s := NewScreen(&out, NewTheme(true, false))
	now := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	s.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	a := s.Activity("Reading JSM")
	if strings.Contains(out.String(), "(") {
		t.Errorf("a time from the start: %q", out.String())
	}
	mu.Lock()
	now = now.Add(75 * time.Second)
	mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "Reading JSM (1m15s)") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	a.Done()
	if !strings.Contains(out.String(), "Reading JSM (1m15s)") {
		t.Errorf("no time taken: %q", out.String())
	}
}

// Where there is no terminal there is no Screen, and nothing to draw.
func TestNilScreenAndActivityDoNothing(t *testing.T) {
	var s *Screen
	a := s.Activity("Reading")
	a.Done()
	if a != nil || s.Width() != 0 || s.Theme().Rich() {
		t.Errorf("activity %v, width %d, theme %+v", a, s.Width(), s.Theme())
	}
}

// The live line never reaches the terminal's edge: a line the terminal
// wrapped could not be cleared with one sequence.
func TestLiveLineIsCutAtTheTerminalsWidth(t *testing.T) {
	var out lockedBuffer
	s := NewScreen(&out, NewTheme(true, true))
	s.size = func() (int, bool) { return 20, true }
	a := s.Activity(strings.Repeat("long ", 20))
	a.Done()
	for _, line := range strings.Split(out.String(), eraseLine) {
		if w := len([]rune(escapeRe.ReplaceAllString(line, ""))); w >= 20 {
			t.Errorf("a line of %d columns: %q", w, line)
		}
	}
}

// The words beside a spinner can change while it turns, as the count of a
// read does, and the spinner's next turn shows them.
func TestActivitySaysWhatItIsDoing(t *testing.T) {
	var out lockedBuffer
	s := NewScreen(&out, NewTheme(true, false))
	a := s.Activity("Reading PagerDuty")
	a.Say("Reading PagerDuty: users, 3 read")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "users, 3 read") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	a.Done()
	if !strings.Contains(out.String(), "Reading PagerDuty: users, 3 read") {
		t.Errorf("the new words were never drawn: %q", out.String())
	}
	if got := LastLines(out.String(), 10); len(got) != 0 {
		t.Errorf("screen: %q", got)
	}
	// Where there is no terminal there is no activity to tell.
	var none *Activity
	none.Say("Reading JSM")
}

// While a full screen covers the terminal, nothing written through the
// screen reaches it, a spinner included: a line in the middle of a full
// screen would stay there. What was written comes once the cover is off,
// in its order and to its stream.
func TestACoveredScreenKeepsWhatIsWrittenUntilItIsUncovered(t *testing.T) {
	var out, errOut lockedBuffer
	s := NewScreen(&out, NewTheme(true, false))
	stderr := s.Above(&errOut)
	uncover := s.Cover()

	a := s.Activity("Running the pre-flight checks")
	if _, err := s.Write([]byte("Read 100 users\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := stderr.Write([]byte("level=WARN msg=slow\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * spinner.MiniDot.FPS)
	a.Done()
	if out.String() != "" || errOut.String() != "" {
		t.Fatalf("a covered screen wrote %q and %q", out.String(), errOut.String())
	}
	uncover()
	if out.String() != "Read 100 users\n" || errOut.String() != "level=WARN msg=slow\n" {
		t.Errorf("after the cover: %q and %q", out.String(), errOut.String())
	}
	// It writes as before from then on, and a screen that is not there has
	// nothing to cover.
	if _, err := s.Write([]byte("Done\n")); err != nil || !strings.HasSuffix(out.String(), "Done\n") {
		t.Errorf("after the cover: %v, %q", err, out.String())
	}
	var none *Screen
	none.Cover()()
}

// A spinner that is up when a full screen covers the terminal, and done
// under it, leaves nothing behind for what is written next.
func TestALiveLineEndedUnderACoverLeavesNothing(t *testing.T) {
	var out lockedBuffer
	s := NewScreen(&out, NewTheme(true, false))
	a := s.Activity("Reading PagerDuty")
	uncover := s.Cover()
	a.Done()
	uncover()
	if _, err := s.Write([]byte("Done\n")); err != nil {
		t.Fatal(err)
	}
	if got := LastLines(out.String(), 5); len(got) != 1 || got[0] != "Done" {
		t.Errorf("the screen: %q", got)
	}
}
