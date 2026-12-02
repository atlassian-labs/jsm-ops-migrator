package tui

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/lipgloss/v2"
)

// Progress draws a line per task in a terminal, with a bar that is redrawn
// in place as the task goes, and prints other lines above the one being
// drawn. A spinner turns beside the bar of a task that is not done: one item
// can take minutes, and a bar that stands still looks like a command that
// hangs. It keeps the terminal as it is, so Ctrl+C still reaches the command
// as a signal. Where no line can be redrawn it prints plain lines instead,
// one per task once the task is done. It is safe for use from more than one
// goroutine.
type Progress struct {
	mu    sync.Mutex
	out   io.Writer // where the plain lines go
	s     *Screen   // nil where no line can be redrawn
	label string    // the task whose line is being drawn, or ""
	// The task's count as last drawn, and the spinner's frame.
	done, total, flagged, frame int
	// resting is set once the line being drawn is ended with its task
	// unfinished: nothing turns anymore.
	resting bool
	stop    chan struct{} // closed to end the spinner; nil until it turns
	spun    sync.WaitGroup
}

// NewProgress starts showing tasks on out. Only a command's Screen is drawn
// on: a command has none where its output takes no redrawn lines, such as a
// terminal whose TERM is dumb, so any other writer gets the plain lines of
// the accessible mode, never a screen of its own.
func NewProgress(out io.Writer) *Progress {
	s, ok := out.(*Screen)
	if !ok || Accessible() {
		return &Progress{out: out}
	}
	return &Progress{out: out, s: s}
}

// labelWidth holds a step name of up to that many characters. The bar takes
// what the terminal has left beside the label and the counts, between
// minBarWidth and maxBarWidth: a narrow terminal gets a shorter bar, so the
// counts after it stay on the line.
const (
	labelWidth  = 24
	maxBarWidth = 36
	minBarWidth = 10
)

// Update redraws the line of the task label: done of total, of which flagged
// need the operator's attention. A task other than the one being drawn ends
// that one's line first.
func (p *Progress) Update(label string, done, total, flagged int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.s == nil {
		// Announce a completed step once. A line per item would repeatedly
		// interrupt a screen reader, and fill a terminal that cannot redraw
		// one.
		if done == total {
			_, _ = fmt.Fprintf(p.out, "%s: %d/%d\n", label, done, total)
		}
		return
	}
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	if p.label != "" && p.label != label {
		p.endLine()
	}
	p.label, p.done, p.total, p.flagged, p.resting = label, done, total, flagged, false
	p.s.setLive(p.line())
	if p.stop == nil {
		// The spinner gets the channel itself: by the time it starts, Close
		// may have taken it from p.
		stop := make(chan struct{})
		p.stop = stop
		p.spun.Go(func() { p.spin(stop) })
	}
}

// spin turns the spinner of the task being drawn until stop is closed.
func (p *Progress) spin(stop <-chan struct{}) {
	t := time.NewTicker(spinner.MiniDot.FPS)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			p.mu.Lock()
			if p.label != "" && p.done < p.total {
				p.s.mu.Lock()
				p.frame++
				p.s.setLive(p.line())
				p.s.mu.Unlock()
			}
			p.mu.Unlock()
		}
	}
}

// line is the line of the task being drawn. The caller holds mu.
func (p *Progress) line() string {
	t, done, total, flagged := p.s.theme, p.done, p.total, p.flagged
	percent := 1.0
	if total > 0 {
		percent = float64(done) / float64(total)
	}
	var mark string
	switch frames := spinner.MiniDot.Frames; {
	case done < total && p.resting && flagged > 0:
		mark = t.Paint(Caution, MarkCaution)
	case done < total && p.resting:
		// A spinner's frame left on a line that is over would read as work
		// still going on. The dash marks what did not run to its end, as
		// it marks a check that did not run.
		mark = t.Paint(Muted, MarkSkipped)
	case done < total:
		mark = t.Paint(Note, frames[p.frame%len(frames)])
	case flagged > 0:
		mark = t.Paint(Caution, MarkCaution)
	default:
		mark = t.Paint(Good, MarkGood)
	}
	// The count is as wide as the total, so the bar keeps its width while
	// the count grows.
	tail := fmt.Sprintf(" %3.0f%%  %*d/%d", percent*100, len(strconv.Itoa(total)), done, total)
	note := ""
	if flagged > 0 {
		need := "need"
		if flagged == 1 {
			need = "needs"
		}
		note = fmt.Sprintf("  %d %s attention", flagged, need)
	}
	head := fmt.Sprintf("%s %-*s  ", mark, labelWidth, p.label)
	size := min(maxBarWidth, max(minBarWidth, p.s.liveWidth()-1-lipgloss.Width(head+tail+note)))
	// Two different blocks, so a bar without color still shows how far it is.
	filled := min(size, int(percent*float64(size)))
	bar := t.Paint(Good, strings.Repeat("█", filled)) + t.Paint(Muted, strings.Repeat("░", size-filled))
	return head + bar + tail + t.Paint(Caution, note)
}

// Println prints line above the line being drawn, which is drawn again
// under it.
func (p *Progress) Println(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.s == nil {
		_, _ = io.WriteString(p.out, line+"\n")
		return
	}
	_, _ = p.s.Write([]byte(strings.TrimRight(line, "\n") + "\n"))
}

// endLine ends the line being drawn. A task that is not done keeps its count
// and trades its spinner for a mark that stands still: its run was paused or
// stopped at an item, or went on to the next task while an item of this one
// still waits. The caller holds mu and the screen's.
func (p *Progress) endLine() {
	if p.done < p.total {
		p.resting = true
		p.s.setLive(p.line())
	}
	p.s.endLive(true)
}

// Close ends the line being drawn, so what is printed next starts on a line
// of its own.
func (p *Progress) Close() {
	p.mu.Lock()
	stop := p.stop
	p.stop = nil
	if p.s != nil && p.label != "" {
		p.s.mu.Lock()
		p.endLine()
		p.s.mu.Unlock()
		p.label = ""
	}
	p.mu.Unlock()
	// The spinner takes mu to draw, so it is waited for without it.
	if stop != nil {
		close(stop)
		p.spun.Wait()
	}
}
