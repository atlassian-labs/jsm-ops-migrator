package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

const (
	droppedWarning = "teams/PT1/member_dropped"
	renamedWarning = "teams/PT1/renamed"
)

// plannedTwice is planned with a plan that raises two warnings.
func plannedTwice(t *testing.T) *loginSetup {
	t.Helper()
	s := newLoginSetup(t)
	s.steps = []engine.Step{&teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{},
		extraWarnings: []messages.Message{{Class: messages.Warning, Code: "renamed", Item: "teams/PT1", Text: "The team gets another name."}}}}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	if r := s.run("login", "--site", "acme", "--org-id", "org-1"); r.code != ExitOK {
		t.Fatalf("login: exit %d, %s", r.code, r.stderr)
	}
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	return s
}

// entry is a warning's entry in an acceptance file.
func entry(id, reason string) string {
	return "  - id: \"" + id + "\"\n    reason: \"" + reason + "\"\n"
}

// typedInto gives a warning a reason in the acceptance file, as an operator
// types one into it, and returns the file as it is then.
func typedInto(t *testing.T, file, id, reason string) []byte {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), entry(id, "")) != 1 {
		t.Fatalf("the file has no empty reason for %s:\n%s", id, data)
	}
	typed := []byte(strings.Replace(string(data), entry(id, ""), entry(id, reason), 1))
	if err := os.WriteFile(file, typed, 0o600); err != nil {
		t.Fatal(err)
	}
	return typed
}

// The engine records the decisions before it writes their receipt. A save
// whose receipt cannot be written says that they are recorded, since apply
// goes by them, and what is left to do: it does not say that nothing was
// saved. The review opened again has them, and saving them again writes
// the receipt.
func TestASaveThatRecordedTheDecisionsWithoutTheirReceiptSaysSo(t *testing.T) {
	m := newMappingSetup(t)
	receipt := m.artifact("plans", "v1", "mapping-approval.json")
	// A receipt that cannot be replaced, on every system: a folder that
	// holds something.
	if err := os.MkdirAll(filepath.Join(receipt, "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	m.terminal = true
	var note string
	var failed error
	m.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		choices := make([]tui.ReviewChoice, len(r.Users.Users))
		for i := range choices {
			choices[i] = tui.ReviewChoice{Decision: tui.Defer}
		}
		note, failed = r.SaveUsers(ctx, choices)
		return tui.PlanOutcome{}, nil
	}
	const recorded = "ecorded 4 mapping decisions for plan v1, and apply goes by them, but the save did not finish"
	r := m.run("review")
	if r.code != ExitError || !errors.As(failed, new(tui.Recorded)) || !strings.Contains(failed.Error(), "r"+recorded) ||
		!strings.Contains(failed.Error(), displayPath(receipt)) || !strings.Contains(failed.Error(), "save them again to write it") {
		t.Fatalf("exit %d, the save: %v\n%s", r.code, failed, r.stderr)
	}
	if !strings.Contains(r.stderr, "R"+recorded) || strings.Contains(r.stdout, "Recorded") {
		t.Errorf("the command said:\n%s\n%s", r.stderr, r.stdout)
	}
	deferred := func(us []tui.ReviewUser) bool {
		for _, u := range us {
			if u.Saved.Decision != tui.Defer {
				return false
			}
		}
		return len(us) == 4
	}
	if again := reviewOf(t, m.loginSetup); !deferred(again.Users.Users) {
		t.Errorf("the review opened again with %+v saved", savedChoices(again.Users.Users))
	}

	// Plan ends in the review, and a save there does not fail it. What
	// the save came to is said after plan's own result, and it is not that
	// nothing was saved.
	if r := m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(tui.Unstyled(r.stderr), "! R"+recorded) ||
		strings.Contains(r.stderr, "Not saved in the review") || strings.Contains(r.stderr, "Error:") {
		t.Errorf("plan with the same save in its review: exit %d, %s", r.code, r.stderr)
	}

	// The same decisions saved again, once the receipt can be written.
	if err := os.RemoveAll(receipt); err != nil {
		t.Fatal(err)
	}
	if r := m.run("review"); r.code != ExitOK || failed != nil || !strings.Contains(note, "Recorded 4 mapping decisions for plan v1") ||
		!strings.Contains(r.stdout, "Recorded 4 mapping decisions for plan v1") {
		t.Fatalf("saved again: exit %d, %q, %v, %s\n%s", r.code, note, failed, r.stderr, r.stdout)
	}
	if a, _ := m.receipt("v1"); len(a.Decisions) != 4 || a.Decisions[0] != decided("P1", "defer", "") {
		t.Errorf("the receipt: %+v", a)
	}
}

// The acceptance file is the operator's to type into, while the review is
// open too. A reason saved from the screen is written beside what the file
// holds then, and the screen is told what every warning is accepted with.
// A file that was changed into one apply refuses is left as it is.
func TestAReasonTypedIntoTheFileStaysWhenAnotherIsSavedFromTheReview(t *testing.T) {
	s := plannedTwice(t)
	s.terminal = true
	file := s.artifact("plans", "v1", review.AcceptanceTemplateFile)
	var reasons map[string]string
	var failed error
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		if len(r.Messages) != 2 || r.Messages[0].Reason != "" || r.Messages[1].Reason != "" {
			t.Errorf("the review opened with %+v", r.Messages)
		}
		typedInto(t, file, droppedWarning, "typed into the file")
		reasons, failed = r.Accept(ctx, renamedWarning, "typed on the screen")
		return tui.PlanOutcome{}, nil
	}
	want := map[string]string{droppedWarning: "typed into the file", renamedWarning: "typed on the screen"}
	if r := s.run("review"); r.code != ExitOK || failed != nil || !maps.Equal(reasons, want) {
		t.Fatalf("exit %d, reasons %q, %v, %s", r.code, reasons, failed, r.stderr)
	}
	data, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(data), entry(droppedWarning, "typed into the file")) || !strings.Contains(string(data), entry(renamedWarning, "typed on the screen")) {
		t.Fatalf("the acceptance file: %v\n%s", err, data)
	}

	// Someone gives a warning a second entry while the review is open:
	// apply refuses such a file. The review read one apply takes, so it
	// writes nothing over what was typed, and says what is wrong.
	var twice []byte
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		twice = append(bytes.Clone(data), entry(droppedWarning, "typed again")...)
		if err := os.WriteFile(file, twice, 0o600); err != nil {
			t.Fatal(err)
		}
		reasons, failed = r.Accept(ctx, renamedWarning, "changed on the screen")
		return tui.PlanOutcome{}, nil
	}
	r := s.run("review")
	if r.code != ExitError || failed == nil || reasons != nil ||
		!strings.Contains(failed.Error(), displayPath(file)+" changed since the review read it") || !strings.Contains(failed.Error(), `accepted twice: "`+droppedWarning+`"`) {
		t.Errorf("exit %d, reasons %q, %v", r.code, reasons, failed)
	}
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(after, twice) {
		t.Errorf("the file was written over: %v\n%s", err, after)
	}
}

// A reason the file holds was typed into it by hand, so it is cleaned as
// one typed on the screen is, of this workspace's credentials too, before
// it is shown. The next save writes it back as it was cleaned.
func TestAReasonTheFileHoldsIsCleanedOfTheWorkspacesCredentials(t *testing.T) {
	s := plannedTwice(t)
	token := "atl-canary-0123456789" // the Atlassian API token setCredentialsInEnv sets
	file := s.artifact("plans", "v1", review.AcceptanceTemplateFile)
	typedInto(t, file, droppedWarning, "approved with "+token+" by the owner")

	s.terminal = true
	var shown []tui.PlanMessage
	var reasons map[string]string
	var failed error
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		shown = r.Messages
		reasons, failed = r.Accept(ctx, renamedWarning, "known")
		return tui.PlanOutcome{}, nil
	}
	const cleaned = "approved with [redacted] by the owner"
	r := s.run("review")
	if r.code != ExitOK || failed != nil || len(shown) != 2 || shown[0].ID != droppedWarning || shown[0].Reason != cleaned || reasons[droppedWarning] != cleaned {
		t.Fatalf("exit %d, shown %+v, reasons %q, %v, %s", r.code, shown, reasons, failed, r.stderr)
	}
	data, err := os.ReadFile(file)
	if err != nil || strings.Contains(string(data), token) || !strings.Contains(string(data), entry(droppedWarning, cleaned)) {
		t.Errorf("the acceptance file after the save: %v\n%s", err, data)
	}
	noLeaks(t, s.dir, r)
}

// A file that apply refuses whatever reasons it is completed with accepts
// no warning in the review either: it says what apply would say, and a
// reason saved from it writes the file anew, which apply then takes.
func TestAFileApplyRefusesAcceptsNoWarningInTheReview(t *testing.T) {
	s, step := planned(t)
	file := s.artifact("plans", "v1", review.AcceptanceTemplateFile)
	data := typedInto(t, file, droppedWarning, "reviewed by hand")
	if err := os.WriteFile(file, append(data, entry(droppedWarning, "reviewed by hand")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := s.run("apply", "--version", "1", "--jsm-plan", "premium"); r.code != messages.ExitValidationFailed || !strings.Contains(r.stderr, `ccepted twice: "`+droppedWarning+`"`) {
		t.Fatalf("apply with a warning accepted twice: exit %d, %s", r.code, r.stderr)
	}

	const refused = `As it is, the acceptance file does not accept this plan: accepted twice: "` + droppedWarning + `". A reason saved here writes the file anew.`
	got := reviewOf(t, s)
	if len(got.Messages) != 1 || got.Messages[0].Reason != "" || got.Refused != refused || got.Accept == nil {
		t.Fatalf("the review of it: %+v, refused %q", got.Messages, got.Refused)
	}
	// An entry for what is no warning of the plan is refused the same way.
	if err := os.WriteFile(file, append(bytes.Clone(data), entry("teams/PT9/no_such_warning", "left over")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := reviewOf(t, s); got.Messages[0].Reason != "" || !strings.Contains(got.Refused, `not a warning of this plan: "teams/PT9/no_such_warning"`) {
		t.Errorf("the review of a file with an entry for no warning: %+v, refused %q", got.Messages, got.Refused)
	}

	s.terminal = true
	var reasons map[string]string
	var failed error
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		reasons, failed = r.Accept(ctx, droppedWarning, "Casey left the company")
		return tui.PlanOutcome{}, nil
	}
	if r := s.run("review"); r.code != ExitOK || failed != nil || reasons[droppedWarning] != "Casey left the company" {
		t.Fatalf("a reason saved from the review: exit %d, %q, %v, %s", r.code, reasons, failed, r.stderr)
	}
	if after, err := os.ReadFile(file); err != nil || strings.Count(string(after), "  - id: ") != 1 || !strings.Contains(string(after), entry(droppedWarning, "Casey left the company")) {
		t.Fatalf("the file written anew: %v\n%s", err, after)
	}
	if got := reviewOf(t, s); got.Refused != "" || got.Messages[0].Reason != "Casey left the company" {
		t.Errorf("the review after it: refused %q, %+v", got.Refused, got.Messages)
	}
	s.reviewPlan, s.choices = nil, []string{"yes"}
	if r := s.run("apply", "--jsm-plan", "premium"); r.code != ExitOK || len(step.calls) != 2 {
		t.Errorf("apply with the file written anew: exit %d, calls %v, %s", r.code, step.calls, r.stderr)
	}
}

// Ctrl+C calls a save off, and a reason whose save was called off before
// it was written is not saved.
func TestAReasonIsNotSavedOnceItsSaveWasCalledOff(t *testing.T) {
	s, _ := planned(t)
	file := s.artifact("plans", "v1", review.AcceptanceTemplateFile)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s.terminal = true
	var reasons map[string]string
	var failed error
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		off, cancel := context.WithCancel(ctx)
		cancel()
		reasons, failed = r.Accept(off, droppedWarning, "too late")
		return tui.PlanOutcome{}, nil
	}
	// A save that was called off did not fail: the operator left it.
	if r := s.run("review"); r.code != ExitOK || !errors.Is(failed, context.Canceled) || reasons != nil || strings.Contains(r.stdout, "Accepted") {
		t.Errorf("exit %d, reasons %q, %v\n%s", r.code, reasons, failed, r.stdout)
	}
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(after, before) {
		t.Errorf("the acceptance file after a save that was called off: %v\n%s", err, after)
	}
}
