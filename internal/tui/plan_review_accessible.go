package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// accessiblePlanReview prints the front page of the review and then asks,
// with a numbered question that never redraws the screen, what to print
// next, until the operator leaves. One reader takes every answer: a reader
// of its own for each question could take the lines of the next. A canceled
// command leaves the review at the question it is on, as it leaves the
// screen.
func accessiblePlanReview(ctx context.Context, in io.Reader, out io.Writer, color bool, r PlanReview) (PlanOutcome, error) {
	ask := lineQuestions{in: answersOf(in), out: out}
	say := func(lines ...string) error {
		_, err := io.WriteString(out, strings.Join(lines, "\n")+"\n")
		return err
	}
	// The model counts and words what the screen does, so both say the same.
	m := newPlanModel(Theme{}, r)
	if r.OpenUsers && r.Users != nil {
		// Asked for the users alone, the review is their questions: every
		// further one would be one more to answer before the command is
		// done, and the command says itself what the save came to.
		lines, err := decideByLine(ctx, ask, out, color, &r, m.usersLocked())
		if err != nil || (m.usersLocked() == "" && r.SaveUsers != nil) {
			return PlanOutcome{}, canceled(err)
		}
		return PlanOutcome{}, say(lines...)
	}
	lines := []string{heading(r.Title, color), r.Made}
	if r.ReadOnly != "" {
		lines = append(lines, r.ReadOnly)
	}
	before := "Before apply:"
	if r.Preview {
		before = "Before the preview is complete:"
	}
	lines = append(lines, "", before)
	for _, c := range m.checks() {
		lines = append(lines, "  "+c.text)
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
		return PlanOutcome{}, err
	}
	options := []Option{
		{Key: "items", Label: fmt.Sprintf("Items (%d)", len(r.Items))},
		{Key: "messages", Label: fmt.Sprintf("Messages (%d)", len(r.Messages))},
	}
	if r.Since > 0 {
		options = append(options, Option{Key: "changes", Label: fmt.Sprintf("Changes since v%d (%d)", r.Since, len(r.Changes))})
	}
	if r.Users != nil {
		needs := 0
		for _, u := range r.Users.Users {
			if u.NeedsReview {
				needs++
			}
		}
		options = append(options, Option{Key: "users", Label: fmt.Sprintf("User mappings (%d, %d need review)", len(r.Users.Users), needs)})
	}
	if m.count(WarningMessage) > 0 && !r.Preview {
		options = append(options, Option{Key: "warnings", Label: "Accept the warnings"})
	}
	const restore = "restore"
	for {
		// What was saved since the last question can have made apply the
		// next step: the model says so, as the front page of the screen
		// does.
		m = newPlanModel(Theme{}, r)
		offered := options
		if checks := m.checks(); r.ReadOnly == "" && !r.Preview && checks[len(checks)-1].tone == Note {
			offered = append(offered[:len(offered):len(offered)], Option{Key: NextApply, Label: "Apply this plan: " + m.callsWords()})
		}
		if r.Refused != "" && r.Restore != nil && r.ReadOnly == "" && !r.Preview {
			// Apply stops at the file, so it is not offered until then.
			offered = append(offered[:len(offered):len(offered)], Option{Key: restore, Label: "Write the acceptance file anew"})
		}
		if r.NoPlan == "" {
			offered = append(offered[:len(offered):len(offered)], Option{Key: NextPlan, Label: "Plan again"})
		}
		offered = append(offered[:len(offered):len(offered)], Option{Key: "leave", Label: "Leave"})
		which, err := ask.choose(ctx, "What do you want to see or do?", offered, "")
		switch {
		case err != nil || which == "leave":
			return PlanOutcome{}, canceled(err)
		case which == NextApply:
			return PlanOutcome{Next: which}, nil
		case which == NextPlan:
			options, plan, err := optionsByLine(ctx, ask, r)
			if err != nil {
				return PlanOutcome{}, canceled(err)
			}
			if plan {
				return PlanOutcome{Next: NextPlan, Plan: options}, nil
			}
			continue
		}
		var section []string
		switch which {
		case restore:
			reasons, err := r.Restore(ctx)
			if err != nil {
				section = []string{"Not written: " + oneLine(err.Error())}
				break
			}
			r.Messages, r.Refused, r.Missing = accepted(r.Messages, reasons), "", false
			section = []string{"Wrote the acceptance file anew."}
		case "items":
			section = planItemLines(r)
		case "messages":
			section = planMessageLines(r, m.messageCounts())
		case "changes":
			section = planChangeLines(r)
		case "users":
			if err := say(""); err != nil {
				return PlanOutcome{}, err
			}
			if section, err = decideByLine(ctx, ask, out, color, &r, m.usersLocked()); err != nil {
				return PlanOutcome{}, canceled(err)
			}
		case "warnings":
			if section, err = acceptByLine(ctx, ask, out, &r, m.locked()); err != nil {
				return PlanOutcome{}, canceled(err)
			}
		}
		if err := say(append(append([]string{""}, section...), "")...); err != nil {
			return PlanOutcome{}, err
		}
	}
}

// decideByLine goes through the plan's users with numbered questions and
// saves what is decided. It returns what the save came to, which is what
// the operator reads before the next question. The decisions that were
// saved are what the users have saved from then on, as on the screen. A
// plan nothing can be decided for lists its users with what is proposed.
func decideByLine(ctx context.Context, ask lineQuestions, out io.Writer, color bool, r *PlanReview, locked string) ([]string, error) {
	if locked != "" || r.SaveUsers == nil {
		lines := []string{locked}
		if locked == "" {
			lines[0] = "The decisions cannot be saved from here."
		}
		for _, u := range r.Users.Users {
			saved := "none"
			if u.Saved.Decision != "" {
				saved = u.words(u.Saved)
			}
			lines = append(lines, fmt.Sprintf("%s, %s. %s. Saved decision: %s", u.Email, u.Source, proposal(u), saved))
		}
		return lines, nil
	}
	choices, save, err := reviewByLine(ctx, ask, out, color, *r.Users)
	switch {
	case err != nil:
		return nil, err
	case !save:
		return []string{"Left the user mappings without saving: the decisions are as they were."}, nil
	}
	note, err := r.SaveUsers(ctx, choices)
	switch {
	case errors.As(err, new(Recorded)):
		// Recorded, with something left to do, which is what is said.
		note = capitalized(err.Error())
	case err != nil:
		return []string{"Not saved: " + oneLine(err.Error())}, nil
	}
	note = oneLine(note)
	users := *r.Users
	users.Users = append([]ReviewUser(nil), users.Users...)
	for i := range users.Users {
		users.Users[i].Saved = choices[i]
	}
	r.Users = &users
	return []string{note}, nil
}

// acceptByLine goes through the plan's warnings and asks, for each, why it
// is acceptable. A line that is typed is saved as its reason, and an empty
// one leaves the warning as it is. It returns what it ends with: how many
// warnings are left to accept. A plan nothing can be decided for lists its
// warnings and asks nothing.
func acceptByLine(ctx context.Context, ask lineQuestions, out io.Writer, r *PlanReview, locked string) ([]string, error) {
	say := func(lines ...string) error {
		_, err := io.WriteString(out, strings.Join(lines, "\n")+"\n")
		return err
	}
	if locked == "" && r.Accept == nil {
		locked = "A warning cannot be accepted from here."
	}
	// Each message is read as it is when its turn comes: a save reads
	// again what every warning is accepted with.
	for i := range r.Messages {
		msg := r.Messages[i]
		if msg.Class != WarningMessage {
			continue
		}
		lines := []string{"", fmt.Sprintf("Warning %s: %s", msg.ID, msg.Text)}
		if msg.Reason != "" {
			lines = append(lines, "Accepted, because: "+msg.Reason)
		}
		if err := say(lines...); err != nil {
			return nil, err
		}
		if locked == "" {
			reason, err := ask.line(ctx, "Why is this acceptable? (Enter leaves it as it is)")
			if err != nil {
				return nil, err
			}
			if reason = strings.TrimSpace(oneLine(reason)); reason != "" {
				reasons, err := r.Accept(ctx, msg.ID, reason)
				if err != nil {
					if err := say("Not saved: " + oneLine(err.Error())); err != nil {
						return nil, err
					}
				} else {
					// Every warning's, as the save read them again: those
					// still to come are asked about as they are now.
					r.Messages, r.Refused, r.Missing = accepted(r.Messages, reasons), "", false
					if err := say("Accepted " + msg.ID + "."); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if locked != "" {
		return []string{locked}, nil
	}
	left := 0
	for _, msg := range r.Messages {
		if msg.Class == WarningMessage && msg.Reason == "" {
			left++
		}
	}
	return []string{WarningMessage.quantity(left) + " left to accept."}, nil
}

// planItemLines are the plan's items for a reader who takes them a line at a
// time: each with its number in the plan, its action and what it does, and
// under it how it differs from the version before, what else the plan
// knows of it, and what is decided for its user, with what apply does with
// its call for that, as the screen says under an item.
func planItemLines(r PlanReview) []string {
	if len(r.Items) == 0 {
		return []string{"The plan has no items."}
	}
	// The model words what the screen does, from what r has saved by now.
	m := newPlanModel(Theme{}, r)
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
		for _, d := range append(slices.Clone(details), m.userLines(it, false)...) {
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
		if todo := r.todo(msg); todo != "" {
			lines = append(lines, "   "+todo)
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
