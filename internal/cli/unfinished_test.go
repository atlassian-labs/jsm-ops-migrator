package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// A run the operator paused did not fail, and neither did one that waits. It
// still exits as a partial run, so a script sees that work is left, but it
// is not announced as an error: on a terminal its last lines carry the mark
// of something left to do, and nowhere do they start with "Error:".
func TestAPausedRunIsNotReportedAsAnError(t *testing.T) {
	asATerminal(t)
	s, step := planned(t)
	step.during = func(_ context.Context, key string) error {
		if key == "teams/PT1" {
			s.run("pause")
		}
		return nil
	}
	s.terminal, s.choices = true, []string{"yes"}
	r := s.run("apply", "--jsm-plan", "premium", "--accept-file", s.acceptanceFile("known"))
	step.during = nil
	stderr := tui.Unstyled(r.stderr)
	if r.code != messages.ExitPartial || strings.Contains(stderr, "Error:") ||
		!strings.Contains(stderr, tui.MarkCaution+" Run ") || !strings.Contains(stderr, " was paused after 1 of 2 items\n  Run 'jsm-ops-migrator resume' to finish it") {
		t.Errorf("a paused apply on a terminal: exit %d, stderr:\n%s", r.code, stderr)
	}
	if strings.Contains(stderr, tui.MarkBad) {
		t.Errorf("the mark of a failure on a run that was paused:\n%s", stderr)
	}

	// Without a terminal the lines are the same, without a mark.
	s, step = planned(t)
	step.during = func(_ context.Context, key string) error {
		if key == "teams/PT1" {
			s.run("pause")
		}
		return nil
	}
	r = s.run("apply", "--jsm-plan", "premium", "--accept-file", s.acceptanceFile("known"))
	if r.code != messages.ExitPartial || !strings.HasPrefix(r.stderr, "Run ") || strings.Contains(r.stderr, "Error:") ||
		!strings.Contains(r.stderr, " was paused after 1 of 2 items\nRun 'jsm-ops-migrator resume' to finish it\n") {
		t.Errorf("a paused apply without a terminal: exit %d, stderr %q", r.code, r.stderr)
	}
}

// A run that is over with items that failed is still an error.
func TestARunWithFailuresIsStillAnError(t *testing.T) {
	asATerminal(t)
	s, step := planned(t)
	step.fail["teams/PT1"] = fmt.Errorf("POST /v1/teams: 409: %w", httperr.ErrConflict)
	s.terminal, s.choices = true, []string{"yes"}
	r := s.run("apply", "--jsm-plan", "premium", "--accept-file", s.acceptanceFile("known"))
	if stderr := tui.Unstyled(r.stderr); r.code != messages.ExitPartial || !strings.Contains(stderr, tui.MarkBad+" Error: 1 of 2 items are not done") {
		t.Errorf("exit %d, stderr:\n%s", r.code, stderr)
	}
}

// The menu's block about the last action says that a paused run stopped,
// not that the action failed.
func TestTheMenuSaysAPausedRunStopped(t *testing.T) {
	stopped := lastResult("apply", messages.ExitPartial, true, nil, []string{"Run r-1 was paused after 1 of 2 items", "Run 'jsm-ops-migrator resume' to finish it"}, "")
	if stopped[0] != (tui.Line{Text: "Apply stopped", Tone: tui.Caution}) || len(stopped) != 3 || stopped[1].Text != "Run r-1 was paused after 1 of 2 items" {
		t.Errorf("a paused apply: %+v", stopped)
	}
	failed := lastResult("apply", messages.ExitPartial, false, nil, []string{"1 of 2 items are not done"}, "")
	if failed[0] != (tui.Line{Text: "Apply failed", Tone: tui.Bad}) || failed[1].Text != "Error: 1 of 2 items are not done" {
		t.Errorf("an apply with failures: %+v", failed)
	}
}

// pause is dressed as the other commands are on a terminal: a mark for what
// it did, the run under the words of its first line, and no hint after it,
// because its own lines already name the command that goes on with the run.
func TestPauseOnATerminal(t *testing.T) {
	asATerminal(t)
	s, step := planned(t)
	var asked string
	step.during = func(_ context.Context, key string) error {
		if key == "teams/PT1" {
			s.terminal = true
			asked = tui.Unstyled(s.run("pause").stdout)
			s.terminal = false
		}
		return nil
	}
	if r := s.run("apply", "--jsm-plan", "premium", "--accept-file", s.acceptanceFile("known")); r.code != messages.ExitPartial {
		t.Fatalf("apply: exit %d, stderr %q", r.code, r.stderr)
	}
	step.during = nil
	if !strings.HasPrefix(asked, tui.MarkGood+" Asked run ") || !strings.Contains(asked, "\n  A call that waits on JSM") ||
		!strings.Contains(asked, "Then run 'jsm-ops-migrator resume' to continue.") || strings.Contains(asked, "Next:") {
		t.Errorf("pause during an apply:\n%s", asked)
	}

	s.terminal = true
	r := s.run("pause")
	got := tui.Unstyled(r.stdout)
	if r.code != ExitOK || !strings.HasPrefix(got, tui.MarkSkipped+" No apply is running, so there is nothing to pause.\n  Run ") ||
		!strings.Contains(got, " is paused after 1 of 2 items; run 'jsm-ops-migrator resume' to continue it.\n") {
		t.Errorf("pause with the run paused: exit %d\n%s", r.code, got)
	}
	if strings.Contains(got, "Next:") || strings.Count(got, "jsm-ops-migrator resume") != 1 {
		t.Errorf("pause names the next command more than once:\n%s", got)
	}

	// Without a terminal its lines are as they were: no mark, no margin.
	s.terminal = false
	if r := s.run("pause"); !strings.HasPrefix(r.stdout, "No apply is running, so there is nothing to pause.\nRun ") {
		t.Errorf("pause without a terminal:\n%s", r.stdout)
	}
}

// A run that stops is only an ordinary stop when no write is unresolved. One
// that failed, or one whose outcome is not known, keeps the run an error
// whatever stopped it, and an unknown outcome keeps the advice to look it up
// first: the write may have taken effect.
func TestAStopWithAnUnresolvedWriteIsStillAnError(t *testing.T) {
	const resume = "jsm-ops-migrator resume"
	for name, c := range map[string]struct {
		state      review.RunState
		counts     runCounts
		unfinished bool
		want       string
	}{
		"paused, nothing failed":                       {review.Paused, runCounts{Total: 3, Done: 1, Pending: 2}, true, "was paused after 1 of 3 items"},
		"waiting for an item":                          {review.Interrupted, runCounts{Total: 3, Done: 2, Pending: 1}, true, "was interrupted after 2 of 3 items"},
		"paused after the operator skipped an item":    {review.Paused, runCounts{Total: 3, Done: 1, Declined: 1, Pending: 1}, true, "was paused after 2 of 3 items"},
		"paused after an item failed":                  {review.Paused, runCounts{Total: 3, Failed: 1, Pending: 2}, false, "was paused after 1 of 3 items"},
		"interrupted after an item failed":             {review.Interrupted, runCounts{Total: 3, Done: 1, Failed: 1, Pending: 1}, false, "was interrupted after 2 of 3 items"},
		"an unknown create with a dependent pending":   {review.Interrupted, runCounts{Total: 3, Done: 1, Unknown: 1, Pending: 1}, false, "to look them up before anything else"},
		"paused with an unknown create":                {review.Paused, runCounts{Total: 3, Done: 1, Unknown: 1, Pending: 1}, false, "to look them up before anything else"},
		"interrupted with nothing but unknown creates": {review.Interrupted, runCounts{Total: 3, Done: 2, Unknown: 1}, false, "to look them up before anything else"},
	} {
		err := runError(&runOutput{ID: "r-1", State: c.state, Counts: &c.counts}, resume)
		if code, ok := messages.ExitCodeOf(err); !ok || code != messages.ExitPartial {
			t.Errorf("%s: exit code %d, %v, want ExitPartial", name, code, ok)
		}
		if got := messages.IsUnfinished(err); got != c.unfinished || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), resume) {
			t.Errorf("%s: an ordinary stop: %v, want %v; the error: %v", name, got, c.unfinished, err)
		}
	}
}

// An item that failed before a pause took effect: the run is paused, and
// its last lines are still those of an error.
func TestAPausedRunWithAFailureIsReportedAsAnError(t *testing.T) {
	asATerminal(t)
	s, step := planned(t)
	step.fail["teams/PT1"] = fmt.Errorf("POST /v1/teams: 409: %w", httperr.ErrConflict)
	step.during = func(_ context.Context, key string) error {
		if key == "teams/PT1" {
			s.run("pause")
		}
		return nil
	}
	r := s.run("apply", "--jsm-plan", "premium", "--accept-file", s.acceptanceFile("known"))
	if r.code != messages.ExitPartial || !strings.Contains(r.stderr, "\nError: Run ") || !strings.Contains(r.stderr, " was paused after 1 of 2 items") {
		t.Errorf("exit %d, stderr %q", r.code, r.stderr)
	}
}

// A command that could not write its result did not end as a pause does.
func TestAStopWhoseResultWasNotWrittenIsRenderedAsAnError(t *testing.T) {
	stop := messages.Unfinished(errors.New("run r-1 was paused after 1 of 2 items; run 'jsm-ops-migrator resume' to finish it"))
	var out bytes.Buffer
	renderError(nil, &out, tui.NewTheme(false, false), true, errors.Join(stop, errors.New("write /dev/stdout: file already closed")))
	if !strings.HasPrefix(out.String(), "Error: ") || !strings.Contains(out.String(), "file already closed") {
		t.Errorf("a stop joined with a write error is rendered as:\n%s", out.String())
	}
	out.Reset()
	renderError(nil, &out, tui.NewTheme(false, false), true, stop)
	if strings.Contains(out.String(), "Error:") {
		t.Errorf("the stop alone is rendered as:\n%s", out.String())
	}
}

// With a plan that is ready and no run to go on with, pause names no command
// in its own line, so the hint about the next step still follows it.
func TestPauseWithNothingToResumeKeepsItsHint(t *testing.T) {
	asATerminal(t)
	s, _ := planned(t)
	s.terminal = true
	got := tui.Unstyled(s.run("pause").stdout)
	if !strings.HasPrefix(got, tui.MarkSkipped+" No apply is running, so there is nothing to pause.\n") ||
		!strings.Contains(got, "Next: run 'jsm-ops-migrator review' to accept the 1 warning of plan v1, then run 'jsm-ops-migrator apply'") {
		t.Errorf("pause with a ready plan and no run:\n%s", got)
	}
}
