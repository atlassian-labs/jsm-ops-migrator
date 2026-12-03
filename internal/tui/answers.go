package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
)

// answerReader reads an input a line at a time for questions that stop
// waiting when they are canceled. Where the terminal gets lines only it
// keeps its line editing, so Ctrl+C comes as a cancellation and not as a
// key, and whoever asked must not stay stuck at the question: the menu has
// to quit, and a command has to give its workspace back. A read that waits
// on a terminal cannot be called off: it stays behind, and the line it takes
// in the end goes to the next question on the same input, which would
// otherwise never see it.
type answerReader struct {
	in      io.Reader
	lines   *bufio.Reader
	waiting chan answerLine // the read under way, or nil
}

// answerLine is a line as bufio's ReadString returns it.
type answerLine struct {
	text string
	err  error
}

// leftWaiting holds readers with a pending read or input for the next prompt.
var leftWaiting struct {
	sync.Mutex
	readers []*answerReader
}

// answersOf reads in a line at a time, going on with the read a canceled
// question left on it.
func answersOf(in io.Reader) *answerReader {
	leftWaiting.Lock()
	defer leftWaiting.Unlock()
	for i, a := range leftWaiting.readers {
		if a.in == in {
			leftWaiting.readers = slices.Delete(leftWaiting.readers, i, i+1)
			return a
		}
	}
	return &answerReader{in: in, lines: bufio.NewReader(in)}
}

// next returns the next line as bufio's ReadString does, or ErrCanceled
// once ctx is done.
func (a *answerReader) next(ctx context.Context) (string, error) {
	if ctx.Err() != nil {
		return "", ErrCanceled
	}
	if a.waiting == nil {
		// The read sends on the channel it was started with: a.waiting is
		// cleared once its line is taken.
		got := make(chan answerLine, 1)
		a.waiting = got
		go func() {
			text, err := a.lines.ReadString('\n')
			got <- answerLine{text, err}
		}()
	}
	select {
	case line := <-a.waiting:
		a.waiting = nil
		return line.text, line.err
	case <-ctx.Done():
		// The next question finds the read by its input, which it can tell
		// from another only by its pointer. A terminal is always one.
		a.keep()
		return "", ErrCanceled
	}
}

func (a *answerReader) keep() {
	if reflect.ValueOf(a.in).Kind() == reflect.Pointer {
		leftWaiting.Lock()
		if !slices.Contains(leftWaiting.readers, a) {
			leftWaiting.readers = append(leftWaiting.readers, a)
		}
		leftWaiting.Unlock()
	}
}

// lineQuestions asks numbered questions on lines of their own, where the
// terminal gets lines only. The form library's own plain prompts cannot be
// left: they wait through a cancellation, and at the end of the input they
// answer with the option the cursor would start on, which nobody chose.
type lineQuestions struct {
	in  *answerReader
	out io.Writer
	// bold shows a question's title in bold, as the plain prompts have it
	// on a terminal with color.
	bold bool
}

// ReadWarningNotes asks for plain-text reasons on a line-only terminal.
// The form library's accessible input ignores cancellation while waiting
// for a line, so use the same interruptible reader as the apply confirmation.
func ReadWarningNotes(ctx context.Context, in io.Reader, out io.Writer, heading string, qs []Question) ([]string, error) {
	out = screen(out)
	if _, err := fmt.Fprintln(out, heading); err != nil {
		return nil, err
	}
	reader := answersOf(in)
	notes := make([]string, 0, len(qs))
	for _, q := range qs {
		if _, err := fmt.Fprintf(out, "\n%s\n%s\n", q.Title, q.Description); err != nil {
			return nil, err
		}
		for {
			if _, err := fmt.Fprint(out, q.Placeholder+": "); err != nil {
				return nil, err
			}
			line, err := reader.next(ctx)
			if errors.Is(err, io.EOF) || errors.Is(err, ErrCanceled) {
				_, _ = fmt.Fprintln(out)
				return nil, ErrCanceled
			}
			if err != nil {
				return nil, err
			}
			note := strings.TrimSpace(line)
			if q.Validate != nil {
				err = q.Validate(note)
			}
			if err == nil {
				notes = append(notes, note)
				break
			}
			if _, err := fmt.Fprintln(out, err); err != nil {
				return nil, err
			}
		}
	}
	if reader.lines.Buffered() > 0 {
		reader.keep()
	}
	return notes, nil
}

// choose asks for one of the options by its number and returns its Key. An
// empty line keeps selected, when it is one of them, and the question says
// so: that Enter is the only way to an answer nobody typed. The end of the
// input leaves the question, as Esc leaves a prompt, and so does the end of
// ctx, which is what Ctrl+C is here.
func (q lineQuestions) choose(ctx context.Context, title string, options []Option, selected string) (string, error) {
	if q.bold {
		title = lipgloss.NewStyle().Bold(true).Render(title)
	}
	lines := []string{title}
	keep := -1
	for i, o := range options {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, o.Label))
		if o.Key == selected {
			keep = i
		}
	}
	prompt := fmt.Sprintf("Enter a number between 1 and %d", len(options))
	if keep >= 0 {
		prompt += fmt.Sprintf(" (Enter keeps %d)", keep+1)
	}
	if _, err := io.WriteString(q.out, strings.Join(lines, "\n")+"\n"); err != nil {
		return "", err
	}
	for {
		if _, err := io.WriteString(q.out, prompt+": "); err != nil {
			return "", err
		}
		line, err := q.in.next(ctx)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, ErrCanceled) {
			return "", err
		}
		if err != nil && line == "" {
			if ctx.Err() != nil {
				// The terminal echoed the Ctrl+C on the question's line,
				// so what the command says next starts on its own.
				_, _ = io.WriteString(q.out, "\n")
			}
			return "", ErrCanceled
		}
		line = strings.TrimSpace(line)
		if line == "" && keep >= 0 {
			return options[keep].Key, nil
		}
		if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(options) {
			return options[n-1].Key, nil
		}
		if _, err := fmt.Fprintf(q.out, "That is not a number between 1 and %d.\n", len(options)); err != nil {
			return "", err
		}
	}
}

// line asks for a line of text and returns it without its line break. The
// end of the input leaves the question, as it leaves choose, and so does
// the end of ctx.
func (q lineQuestions) line(ctx context.Context, prompt string) (string, error) {
	if _, err := io.WriteString(q.out, prompt+": "); err != nil {
		return "", err
	}
	line, err := q.in.next(ctx)
	if err != nil && line == "" {
		if ctx.Err() != nil {
			_, _ = io.WriteString(q.out, "\n")
		}
		return "", ErrCanceled
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// chooseByNumber is Choose and the menu where the terminal gets lines only:
// a numbered question that Ctrl+C and the end of the input leave. An empty
// line keeps selected, or the first option when selected is none of them,
// which is where the cursor of a screen would start. It ends the question
// with a free line, as the plain prompts do.
func chooseByNumber(ctx context.Context, in io.Reader, out io.Writer, color bool, title string, options []Option, selected string) (string, error) {
	if len(options) > 0 && !slices.ContainsFunc(options, func(o Option) bool { return o.Key == selected }) {
		selected = options[0].Key
	}
	key, err := lineQuestions{in: answersOf(in), out: out, bold: color}.choose(ctx, title, options, selected)
	if err != nil && ctx.Err() != nil {
		return "", err
	}
	// After an answer, and after the end of the input, which left the
	// question's line unfinished.
	if _, werr := io.WriteString(out, "\n"); werr != nil && err == nil {
		err = werr
	}
	return key, err
}
