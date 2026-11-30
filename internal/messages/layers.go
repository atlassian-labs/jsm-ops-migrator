package messages

import "strings"

// Layers returns what each layer of err says, the outermost first.
//
// An error is built by layer: each caller puts its own words before or after
// the error it passes on, with ": " or "; " between them. Read as one line,
// the joints pile up, as in "reading the acceptance file: open plan.yaml: no
// such file or directory". Layers gives the words back without the joints,
// so a report can print them one below the other.
//
// A layer's own words are what is left of its text once the text of the
// error it wraps is taken out, which holds for every error built with
// fmt.Errorf and %w. They are split off only at a joint: a layer that puts
// the wrapped error in the middle of a sentence stays whole, with everything
// under it, because cut there neither half would read as a line. A layer
// that says a single word, such as a flag or a file name, only labels what
// follows, so it stays on that line, as in "--stdin: line 2: want
// NAME=value".
func Layers(err error) []string {
	if err == nil {
		return nil
	}
	rest := err.Error()
	inner := wrapped(err)
	var out []string
	for i, e := range inner {
		text := e.Error()
		at := find(rest, text, i == len(inner)-1)
		if at < 0 {
			continue
		}
		before, after := rest[:at], rest[at+len(text):]
		if !endsAtJoint(before) || !startsAtJoint(after) {
			continue
		}
		head, under := own(before), Layers(e)
		if n := len(head); n > 0 && len(under) > 0 && !strings.ContainsAny(head[n-1], " \t") {
			head, under[0] = head[:n-1], head[n-1]+": "+under[0]
		}
		out = add(add(out, head), under)
		rest = after
	}
	return add(out, own(rest))
}

// wrapped returns the errors err wraps: one for a single %w, and several for
// more than one %w, errors.Join or a type that classifies its cause.
func wrapped(err error) []error {
	var inner []error
	// The layer itself is asked, not with errors.As, which would also find
	// the layers under it.
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		inner = []error{u.Unwrap()}
	case interface{ Unwrap() []error }:
		inner = u.Unwrap()
	}
	// A new slice: the one Unwrap returned can be the error's own.
	var out []error
	for _, e := range inner {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}

// find returns where text stands in s, or -1. The last error a layer wraps
// usually ends the layer's text, so that place is tried first: its words can
// also appear earlier, in what the layer says itself.
func find(s, text string, last bool) int {
	switch {
	case text == "":
		return -1
	case last && strings.HasSuffix(s, text):
		return len(s) - len(text)
	}
	return strings.Index(s, text)
}

func endsAtJoint(before string) bool {
	return before == "" || strings.HasSuffix(before, ": ") || strings.HasSuffix(before, "; ") || strings.HasSuffix(before, "\n")
}

// A layer also adds to an error in brackets, as the API errors do with the
// request ID.
func startsAtJoint(after string) bool {
	return after == "" || strings.HasPrefix(after, ": ") || strings.HasPrefix(after, "; ") || strings.HasPrefix(after, "\n") ||
		strings.HasPrefix(after, " (")
}

// own returns a layer's own words without the joints around them. A
// semicolon inside them joins two statements, as it does in "the plan has a
// blocker; see risk-queue.md", so each becomes a line.
func own(words string) []string {
	var out []string
	for _, part := range strings.Split(words, "; ") {
		part = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(part), ":"), ":"))
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// add puts lines after out. Words in brackets belong to the line before
// them.
func add(out, lines []string) []string {
	for _, line := range lines {
		if strings.HasPrefix(line, "(") && len(out) > 0 {
			out[len(out)-1] += " " + line
			continue
		}
		out = append(out, line)
	}
	return out
}
