package tui

import (
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/term"
)

// Screen is the standard output of a command that runs in a terminal. It
// keeps one line at the bottom, the live line, that is redrawn in place: the
// spinner of an Activity or the bar of a Progress. Everything else written
// through it, or through the writer Above returns, lands above that line, so
// a result or a log line never cuts through it.
//
// A command writes to its Screen instead of the terminal for as long as it
// runs. It is safe for use from more than one goroutine.
type Screen struct {
	theme Theme
	// size asks the terminal how wide it is now: the operator can resize it
	// while a command runs. It is nil for a screen without a terminal behind
	// it, whose width is not known.
	size func() (width int, ok bool)
	now  func() time.Time

	mu   sync.Mutex
	out  io.Writer
	live string // the live line as drawn, or "" when there is none
	// held means the last write did not end its line. The live line stays
	// off the screen until one does: drawn there, it would become part of
	// that line.
	held bool
	// covered means a full screen is up over the terminal. What is written
	// meanwhile is kept, with the stream it is for, until it is gone.
	covered bool
	kept    []keptWrite
}

// keptWrite is what was written to a stream while a full screen covered
// the terminal.
type keptWrite struct {
	w io.Writer
	p []byte
}

// Cover keeps back everything written through the screen while a full
// screen is up over the terminal: a line written in the middle of it would
// stay there. The function it returns writes what was kept, in the order
// it came, and lets the screen write again. A nil Screen has nothing to
// keep.
func (s *Screen) Cover() (uncover func()) {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	// A live line that is up comes off first: ended under the cover, it
	// could not be erased, and would stay in front of what is written next.
	if s.live != "" && !s.held {
		_, _ = io.WriteString(s.out, eraseLine)
	}
	s.covered = true
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.covered = false
		for _, k := range s.kept {
			_, _ = s.writeAbove(k.w, k.p)
		}
		s.kept = nil
		// One that is still live, or came up meanwhile, is drawn again.
		s.draw()
	}
}

// eraseLine moves to the start of the cursor's line and clears it.
const eraseLine = "\r\x1b[2K"

// fallbackWidth is the width assumed for a terminal that does not tell its
// own, the one terminals have opened with for decades.
const fallbackWidth = 80

// NewScreen returns the screen of out, which is a terminal or the menu's
// copy of one.
func NewScreen(out io.Writer, theme Theme) *Screen {
	enableVirtualTerminal(screen(out))
	s := &Screen{theme: theme, out: out, now: time.Now}
	if f, ok := screen(out).(interface{ Fd() uintptr }); ok {
		s.size = func() (int, bool) {
			w, _, err := term.GetSize(f.Fd())
			return w, err == nil && w > 0
		}
	}
	return s
}

// Theme is how the screen's text is dressed.
func (s *Screen) Theme() Theme {
	if s == nil {
		return Theme{}
	}
	return s.theme
}

// Width is how many columns the terminal has, or 0 when it does not say.
func (s *Screen) Width() int {
	if s == nil {
		return 0
	}
	if s.size != nil {
		if w, ok := s.size(); ok {
			return w
		}
	}
	return 0
}

// liveWidth is the width a live line is drawn for.
func (s *Screen) liveWidth() int {
	if w := s.Width(); w > 0 {
		return w
	}
	return fallbackWidth
}

// Write prints p above the live line.
func (s *Screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeAbove(s.out, p)
}

// Above returns a writer for another stream that shares the terminal, as
// standard error does: what is written to it also lands above the live line.
func (s *Screen) Above(w io.Writer) io.Writer { return aboveWriter{s: s, w: w} }

type aboveWriter struct {
	s *Screen
	w io.Writer
}

func (a aboveWriter) Write(p []byte) (int, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	return a.s.writeAbove(a.w, p)
}

func (s *Screen) writeAbove(w io.Writer, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.covered {
		s.kept = append(s.kept, keptWrite{w, slices.Clone(p)})
		return len(p), nil
	}
	if s.live != "" && !s.held {
		_, _ = io.WriteString(s.out, eraseLine)
	}
	n, err := w.Write(p)
	s.held = p[len(p)-1] != '\n'
	s.draw()
	return n, err
}

// draw puts the live line back on the screen. The caller holds mu.
func (s *Screen) draw() {
	if s.live != "" && !s.held && !s.covered {
		_, _ = io.WriteString(s.out, eraseLine+s.live)
	}
}

// setLive replaces the live line, cut to the terminal's width: a line the
// terminal wrapped could no longer be cleared with it. The caller holds mu.
func (s *Screen) setLive(line string) {
	s.live = lipgloss.NewStyle().Inline(true).MaxWidth(s.liveWidth() - 1).Render(line)
	s.draw()
}

// endLive takes the live line off the screen, or with keep leaves it there
// as an ordinary line and starts a new one. The caller holds mu.
func (s *Screen) endLive(keep bool) {
	if s.live == "" {
		return
	}
	if !s.held && !s.covered {
		if keep {
			_, _ = io.WriteString(s.out, "\n")
		} else {
			_, _ = io.WriteString(s.out, eraseLine)
		}
	}
	s.live = ""
}

// Activity is a spinner with a few words beside it, for work whose end
// cannot be counted down to, such as a read: it shows the operator that the
// command is alive, and for how long. The methods of a nil Activity do
// nothing, which is what a command gets where there is no terminal to draw
// on.
type Activity struct {
	s     *Screen
	start time.Time
	stop  chan struct{}
	spun  sync.WaitGroup
	once  sync.Once

	// Guarded by s.mu.
	label string
	frame int
}

// quietFor is how long an activity runs before it shows the time it has
// taken: a count beside work that takes a moment is only noise.
const quietFor = 3 * time.Second

// Activity starts a spinner beside label. A nil Screen returns a nil
// Activity.
func (s *Screen) Activity(label string) *Activity {
	if s == nil {
		return nil
	}
	a := &Activity{s: s, start: s.now(), stop: make(chan struct{}), label: label}
	s.mu.Lock()
	s.setLive(a.line())
	s.mu.Unlock()
	a.spun.Go(a.spin)
	return a
}

func (a *Activity) spin() {
	t := time.NewTicker(spinner.MiniDot.FPS)
	defer t.Stop()
	for {
		select {
		case <-a.stop:
			return
		case <-t.C:
			a.s.mu.Lock()
			a.frame++
			a.s.setLive(a.line())
			a.s.mu.Unlock()
		}
	}
}

// line is the live line. The caller holds s.mu.
func (a *Activity) line() string {
	frames := spinner.MiniDot.Frames
	line := a.s.theme.Paint(Note, frames[a.frame%len(frames)]) + " " + a.label
	if took := a.s.now().Sub(a.start); took >= quietFor {
		line += a.s.theme.Paint(Muted, fmt.Sprintf(" (%s)", took.Round(time.Second)))
	}
	return line
}

// Say changes the words beside the spinner. Its next turn draws them: a
// count can change far more often than a terminal should be written to.
func (a *Activity) Say(label string) {
	if a == nil {
		return
	}
	a.s.mu.Lock()
	a.label = label
	a.s.mu.Unlock()
}

// Done ends the activity and takes its line off the screen. Calling it again
// does nothing.
func (a *Activity) Done() {
	if a == nil {
		return
	}
	a.once.Do(func() {
		close(a.stop)
		a.spun.Wait()
		a.s.mu.Lock()
		a.s.endLive(false)
		a.s.mu.Unlock()
	})
}
