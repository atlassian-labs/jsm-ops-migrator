package tui

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// accessiblePlanReview prints the front page of the review and then asks,
// with a numbered question that never redraws the screen, what to print
// next, until the operator leaves. One reader takes every answer: a reader
// of its own for each question could take the lines of the next. A canceled
// command leaves the review at the question it is on, as it leaves the
// screen.
func accessiblePlanReview(ctx context.Context, in io.Reader, out io.Writer, color bool, r PlanReview) error {
	ask := lineQuestions{in: answersOf(in), out: out}
	say := func(lines ...string) error {
		_, err := io.WriteString(out, strings.Join(lines, "\n")+"\n")
		return err
	}
	// The model counts and words what the screen does, so both say the same.
	m := newPlanModel(Theme{}, r)
	lines := []string{heading(r.Title, color), r.Made}
	if r.ReadOnly != "" {
		lines = append(lines, r.ReadOnly)
	}
	before := "Before apply:"
	if r.Preview {
		before = "Before the preview is complete:"
	}
	lines = append(lines, "", before)
	checks := m.checks()
	for _, c := range checks {
		lines = append(lines, "  "+c.text)
	}
	// The screen says how to apply the plan when Enter is pressed on its
	// line. Here it is said once nothing stands before it.
	if r.ReadOnly == "" && !r.Preview && r.Apply != "" && checks[len(checks)-1].tone == Note {
		lines = append(lines, "  To apply it, leave the review and run '"+r.Apply+"'.")
	}
	lines = append(lines, "", "What the plan holds:")
	for _, l := range countsLines(r.Counts, 0) {
		lines = append(lines, "  "+l)
	}
	lines = append(lines, "  Messages: "+m.messageCounts())
	if r.Since > 0 {
		lines = append(lines, "", fmt.Sprintf("Since v%d: %s", r.Since, r.Changed))
	}
	if err := say(append(lines, "")...); err != nil {
		return err
	}
	options := []Option{
		{Key: "items", Label: fmt.Sprintf("Items (%d)", len(r.Items))},
		{Key: "messages", Label: fmt.Sprintf("Messages (%d)", len(r.Messages))},
	}
	if r.Since > 0 {
		options = append(options, Option{Key: "changes", Label: fmt.Sprintf("Changes since v%d (%d)", r.Since, len(r.Changes))})
	}
	options = append(options, Option{Key: "leave", Label: "Leave"})
	for {
		which, err := ask.choose(ctx, "What do you want to see?", options, "")
		if err != nil || which == "leave" {
			return canceled(err)
		}
		var section []string
		switch which {
		case "items":
			section = planItemLines(r)
		case "messages":
			section = planMessageLines(r, m.messageCounts())
		case "changes":
			section = planChangeLines(r)
		}
		if err := say(append(append([]string{""}, section...), "")...); err != nil {
			return err
		}
	}
}

// planItemLines are the plan's items for a reader who takes them a line at a
// time: each with its number in the plan, its action and what it does, and
// under it how it differs from the version before and what else the plan
// knows of it.
func planItemLines(r PlanReview) []string {
	if len(r.Items) == 0 {
		return []string{"The plan has no items."}
	}
	lines := []string{"Items in the order apply takes them:"}
	for i, it := range r.Items {
		lines = append(lines, fmt.Sprintf("%d. %s %s: %s", i+1, it.Key, it.Action, it.Summary))
		if it.Since != "" {
			lines = append(lines, fmt.Sprintf("   %s since v%d", capitalized(it.Since), r.Since))
		}
		details := it.Details
		if it.Full != nil {
			details = it.Full
		}
		for _, d := range details {
			lines = append(lines, "   "+d)
		}
	}
	return lines
}

// planMessageLines are the plan's messages, the most urgent first as the plan
// has them: each with its class and its ID, and under it what it asks of
// the operator and how it differs from the version before.
func planMessageLines(r PlanReview, counts string) []string {
	if len(r.Messages) == 0 {
		return []string{"The plan raises no message."}
	}
	lines := []string{"Messages: " + counts}
	for _, msg := range r.Messages {
		lines = append(lines, fmt.Sprintf("%s %s: %s", capitalized(messageClasses[msg.Class].one), msg.ID, msg.Text))
		if msg.Todo != "" {
			lines = append(lines, "   "+msg.Todo)
		}
		if msg.Since != "" {
			lines = append(lines, fmt.Sprintf("   %s since v%d", capitalized(msg.Since), r.Since))
		}
		for _, was := range msg.Was {
			lines = append(lines, "   "+was)
		}
	}
	return lines
}

// planChangeLines are what differs from the version before: each item or
// message that was added, removed or changed, and under it how.
func planChangeLines(r PlanReview) []string {
	lines := []string{fmt.Sprintf("Changes since v%d: %s", r.Since, r.Changed)}
	for _, c := range r.Changes {
		lines = append(lines, fmt.Sprintf("%s %s (%s): %s", capitalized(c.Kind), c.What, c.Is, c.Text))
		for _, d := range c.Details {
			lines = append(lines, "   "+d)
		}
	}
	return lines
}

// capitalized is s with its first letter as a capital.
func capitalized(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
