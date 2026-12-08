package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// accessibleReview goes through the users one by one with numbered
// questions that never redraw the screen. A user the admin does not go
// through keeps the decision the screen would start it on. One reader takes every answer: a
// reader of its own for each question could take the lines of the next.
// A canceled command leaves the review at the question it is on, as it
// leaves the screen.
func accessibleReview(ctx context.Context, in io.Reader, out io.Writer, color bool, r Review) ([]ReviewChoice, bool, error) {
	return reviewByLine(ctx, lineQuestions{in: answersOf(in), out: out}, out, color, r)
}

// reviewByLine is accessibleReview with the questions of whoever asks: a
// review that is one part of a longer exchange takes its answers from the
// reader the questions before it had.
func reviewByLine(ctx context.Context, ask lineQuestions, out io.Writer, color bool, r Review) ([]ReviewChoice, bool, error) {
	say := func(lines ...string) error {
		_, err := io.WriteString(out, strings.Join(lines, "\n")+"\n")
		return err
	}
	choices := make([]ReviewChoice, len(r.Users))
	words := r.words()
	needs, reviewed := 0, false
	for i, u := range r.Users {
		choices[i] = startChoice(u)
		reviewed = reviewed || u.Saved.Decision != ""
		if u.NeedsReview {
			needs++
		}
	}
	if err := say(heading(r.Title, color), fmt.Sprintf("%s, %d need review.", plural(len(r.Users), words.Noun), needs), ""); err != nil {
		return nil, false, err
	}
	scope, selected := []Option{{Key: "all", Label: "All " + plural(len(r.Users), words.Noun)}, {Key: "none", Label: "None: go to the preview"}}, "all"
	if needs > 0 {
		scope = append([]Option{{Key: "review", Label: fmt.Sprintf("Only the %d %s need review", needs, words.who())}}, scope...)
		selected = "review"
	}
	which, err := ask.choose(ctx, "Which "+words.Noun+"s do you want to go through?", scope, selected)
	if err != nil {
		return nil, false, canceled(err)
	}
	for i, u := range r.Users {
		if which == "none" || (which == "review" && !u.NeedsReview) {
			continue
		}
		lines := []string{"", fmt.Sprintf("%s %d of %d: %s", strings.ToUpper(words.Noun[:1])+words.Noun[1:], i+1, len(r.Users), u.Email), u.Source, proposal(u, words.Target)}
		if u.Reason != "" {
			lines = append(lines, u.Reason)
		}
		// Each answer is a choice, known by its place among the answers:
		// two accounts can read the same.
		var options []Option
		var answers []ReviewChoice
		offer := func(label string, c ReviewChoice) {
			options = append(options, Option{Key: strconv.Itoa(len(answers)), Label: label})
			answers = append(answers, c)
		}
		if u.Acceptable {
			offer(strings.TrimSpace("Accept "+u.Account), ReviewChoice{Decision: Accept, Account: u.AccountID})
		}
		for _, c := range u.Candidates {
			line := "Candidate " + c.Account + ": " + c.Facts
			if c.Problem != "" {
				line += ". Cannot be chosen: " + c.Problem
			} else {
				offer("Accept "+c.Account, ReviewChoice{Decision: Accept, Account: c.ID})
			}
			lines = append(lines, line)
		}
		offer("Defer: leave unresolved", ReviewChoice{Decision: Defer})
		offer("Skip: leave out of this plan", ReviewChoice{Decision: Skip})
		if err := say(lines...); err != nil {
			return nil, false, err
		}
		answer, err := ask.choose(ctx, "Decision", options, strconv.Itoa(slices.Index(answers, choices[i])))
		if err != nil {
			return nil, false, canceled(err)
		}
		if n, err := strconv.Atoi(answer); err == nil && n >= 0 && n < len(answers) {
			choices[i] = answers[n]
		}
	}

	lines := []string{"", r.Saving, ""}
	lines = append(lines, summaryLines(r.Users, choices)...)
	lines = append(lines, authorizedLines(r.Users, choices)...)
	heading := "To save:"
	if reviewed {
		heading = "Changed since the last save:"
	}
	lines = append(lines, heading)
	lines = append(lines, changeLines(r.Users, choices, 0)...)
	if err := say(lines...); err != nil {
		return nil, false, err
	}
	save, err := ask.choose(ctx, "Save these decisions?", []Option{{Key: "save", Label: "Save"}, {Key: "leave", Label: "Leave without saving"}}, "")
	if err != nil || save != "save" {
		return nil, false, canceled(err)
	}
	return choices, true, nil
}

// canceled turns leaving a question into leaving the review, which is not
// an error.
func canceled(err error) error {
	if errors.Is(err, ErrCanceled) {
		return nil
	}
	return err
}
