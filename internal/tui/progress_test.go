package tui

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/lipgloss/v2"
)

// The bar of a task is redrawn in place, a line printed meanwhile goes above
// it, and the next task starts a line of its own. What is left on the screen
// is one line per task and the printed lines, as LastLines reads it.
func TestProgressRedrawsItsLineInPlace(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	var out bytes.Buffer
	p := NewProgress(NewScreen(&out, NewTheme(true, false)))
	p.Update("teams", 1, 4, 0)
	p.Update("teams", 2, 4, 1)
	p.Println("  Warning  teams/T2/call_failed  The create call failed")
	p.Update("teams", 4, 4, 1)
	p.Update("users", 0, 0, 0)
	p.Close()
	p.Close()

	// A terminal that does not say how wide it is counts as 80 columns, so
	// the bar gives way to the note about the item that needs attention.
	got := LastLines(out.String(), 10)
	want := []string{
		"  Warning  teams/T2/call_failed  The create call failed",
		"! teams                     " + strings.Repeat("█", 22) + " 100%  4/4  1 needs attention",
		"✓ users                     " + strings.Repeat("█", maxBarWidth) + " 100%  0/0",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("screen:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if strings.Count(out.String(), "\n") != 3 {
		t.Errorf("%d line ends, want 3: %q", strings.Count(out.String(), "\n"), out.String())
	}
	// A task that is not done has a spinner where its mark will be.
	half := " teams                     " + strings.Repeat("█", 11) + strings.Repeat("░", 11) + "  50%  2/4  1 needs attention"
	if !strings.Contains(out.String(), eraseLine+spinner.MiniDot.Frames[0]+half) {
		t.Errorf("no half bar %q in %q", half, out.String())
	}
}

// The spinner of a task that is not done keeps turning between its items,
// and stops with the task: a done task's line is never drawn again.
func TestProgressSpinsWhileATaskIsNotDone(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	var out lockedBuffer
	p := NewProgress(NewScreen(&out, NewTheme(true, false)))
	p.Update("teams", 1, 2, 0)
	deadline := time.Now().Add(5 * time.Second)
	turned := func() int { return strings.Count(out.String(), " teams") }
	for turned() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if turned() < 4 {
		t.Fatalf("the spinner did not turn: %q", out.String())
	}
	p.Update("teams", 2, 2, 0)
	drawn := turned()
	time.Sleep(3 * spinner.MiniDot.FPS)
	if turned() != drawn {
		t.Errorf("a done task was drawn again: %q", out.String())
	}
	p.Close()
	if got := LastLines(out.String(), 5); len(got) != 1 || !strings.HasPrefix(got[0], "✓ teams") {
		t.Errorf("screen: %q", got)
	}
}

// Without color the bar is drawn with two different blocks and nothing else,
// so --no-color and a terminal without colors still show how far a task is.
func TestProgressWithoutColorHasNoColorSequences(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	for _, color := range []bool{false, true} {
		var out bytes.Buffer
		p := NewProgress(NewScreen(&out, NewTheme(true, color)))
		p.Update("teams", 1, 2, 1)
		p.Close()
		if got := strings.Contains(out.String(), "\x1b[3"); got != color {
			t.Errorf("color %v: color sequences %v in %q", color, got, out.String())
		}
	}
}

// A narrow terminal gets a shorter bar, and one too narrow for the shortest
// bar gets a line cut at its edge, never one it would wrap: a wrapped line
// could not be redrawn in place.
func TestProgressLineFitsTheTerminal(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	for width, bar := range map[int]int{200: maxBarWidth, 80: 35, 60: 15, 30: 1} {
		var out bytes.Buffer
		s := NewScreen(&out, NewTheme(true, false))
		s.size = func() (int, bool) { return width, true }
		p := NewProgress(s)
		p.Update("escalation_policies", 1200, 1200, 0)
		p.Close()
		line := LastLines(out.String(), 1)[0]
		if got := strings.Count(line, "█"); got != bar {
			t.Errorf("%d columns: a bar of %d, want %d: %q", width, got, bar, line)
		}
		if got := lipgloss.Width(line); got >= width {
			t.Errorf("%d columns: a line of %d: %q", width, got, line)
		}
	}
}

// Only a command's Screen is drawn on. A command has none where its output
// takes no escape sequences, as on a terminal whose TERM is dumb, and the
// writer it has instead gets plain lines without a single control character.
func TestProgressWithoutAScreenUsesPlainLines(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	var out bytes.Buffer
	p := NewProgress(&out)
	p.Update("teams", 1, 2, 0)
	p.Println("Warning about a team")
	p.Update("teams", 2, 2, 1)
	p.Update("users", 1, 1, 0)
	p.Close()
	if want := "Warning about a team\nteams: 2/2\nusers: 1/1\n"; out.String() != want {
		t.Fatalf("progress without a screen = %q, want %q", out.String(), want)
	}
}

func TestAccessibleProgressUsesPlainLines(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	p := NewProgress(&out)
	p.Update("teams", 1, 2, 0)
	p.Println("Warning about a team")
	p.Update("teams", 2, 2, 1)
	p.Update("users", 1, 1, 0)
	p.Close()
	if want := "Warning about a team\nteams: 2/2\nusers: 1/1\n"; out.String() != want {
		t.Fatalf("accessible progress = %q, want %q", out.String(), want)
	}
}

// A run that is paused, or that stops at an item, ends its step's line
// before the step is done. The line keeps its count, and its spinner gives
// way to a mark that stands still: a frame left on a line that is over
// would read as work still going on.
func TestAnUnfinishedTaskEndsItsLineWithAStillMark(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	for _, c := range []struct {
		name          string
		flagged       int
		start, finish string
	}{
		{"nothing needs attention", 0, MarkSkipped + " teams ", "  25%  1/4"},
		{"an item needs attention", 1, MarkCaution + " teams ", "  25%  1/4  1 needs attention"},
	} {
		var out bytes.Buffer
		p := NewProgress(NewScreen(&out, NewTheme(true, false)))
		p.Update("teams", 1, 4, c.flagged)
		p.Close()
		got := LastLines(out.String(), 5)
		if len(got) != 1 || !strings.HasPrefix(got[0], c.start) || !strings.HasSuffix(got[0], c.finish) {
			t.Errorf("%s: the line left on the screen is %q, want %q ... %q", c.name, got, c.start, c.finish)
			continue
		}
		for _, frame := range spinner.MiniDot.Frames {
			if strings.Contains(got[0], frame) {
				t.Errorf("%s: a spinner's frame is left on %q", c.name, got[0])
			}
		}
	}
	// While the task goes on, the spinner is still there.
	var out bytes.Buffer
	p := NewProgress(NewScreen(&out, NewTheme(true, false)))
	p.Update("teams", 1, 4, 0)
	if !strings.Contains(out.String(), spinner.MiniDot.Frames[0]+" teams ") {
		t.Errorf("no spinner on a task that is not done: %q", out.String())
	}
	p.Close()
}

// A run goes on to the next step while an item of the one before still
// waits. The line of that step ends there, as it does at Close, so it gets
// its still mark there too.
func TestAStepLeftUnfinishedForTheNextEndsWithAStillMark(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	for _, c := range []struct {
		name          string
		flagged       int
		start, finish string
	}{
		{"an item needs attention", 1, MarkCaution + " users ", "  50%  1/2  1 needs attention"},
		{"nothing needs attention", 0, MarkSkipped + " users ", "  50%  1/2"},
	} {
		var out bytes.Buffer
		p := NewProgress(NewScreen(&out, NewTheme(true, false)))
		p.Update("users", 1, 2, c.flagged)
		p.Update("teams", 3, 3, 0)
		p.Close()
		got := LastLines(out.String(), 5)
		if len(got) != 2 || !strings.HasPrefix(got[0], c.start) || !strings.HasSuffix(got[0], c.finish) || !strings.HasPrefix(got[1], MarkGood+" teams ") {
			t.Errorf("%s: the lines left on the screen are %q, want %q ... %q, then the next step done", c.name, got, c.start, c.finish)
			continue
		}
		for _, frame := range spinner.MiniDot.Frames {
			if strings.Contains(got[0], frame) {
				t.Errorf("%s: a spinner's frame is left on %q", c.name, got[0])
			}
		}
	}
}
