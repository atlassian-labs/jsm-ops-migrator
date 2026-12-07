package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// loggedIn is a workspace that is logged in and plans with step.
func loggedIn(t *testing.T, step engine.Step) *loginSetup {
	t.Helper()
	s := newLoginSetup(t)
	s.steps = []engine.Step{step}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	if r := s.run("login", "--site", "acme", "--org-id", "org-1"); r.code != ExitOK {
		t.Fatalf("login: exit %d, %s", r.code, r.stderr)
	}
	return s
}

// quietStep plans what teamStep plans, without its warning.
type quietStep struct{ teamStep }

func (s *quietStep) Plan(ctx context.Context, in engine.PlanInput) (engine.Planned, error) {
	p, err := s.teamStep.Plan(ctx, in)
	p.Messages = nil
	return p, err
}

// An error about one plan version names the review of that version. By
// itself review opens the plan shown last, which after plan --contacts is
// another: the command the error names would show a plan without the
// blocker it speaks of.
func TestAnErrorAboutAPlanVersionNamesTheReviewOfThatVersion(t *testing.T) {
	s := loggedIn(t, &teamStep{jsmReadErr: fmt.Errorf("GET /v1/teams: 403: %w", httperr.ErrForbidden)})
	const blocked = "Plan v1 has 1 blocker to fix first\n'jsm-ops-migrator review --version 1' shows it, and so does "
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != messages.ExitBlocked || !strings.Contains(r.stderr, blocked) {
		t.Fatalf("the plan: exit %d, %s", r.code, r.stderr)
	}
	s.contacts = &teamStep{}
	if r := s.run("plan", "--contacts", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "Contact preview v2") {
		t.Fatalf("the contact preview: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	if r := s.run("apply", "--version", "1", "--jsm-plan", "premium"); r.code != messages.ExitBlocked || !strings.Contains(r.stderr, blocked) {
		t.Errorf("apply of the blocked plan: exit %d, %s", r.code, r.stderr)
	}
	if r := s.run("apply", "--version", "2", "--jsm-plan", "premium"); r.code != messages.ExitValidationFailed ||
		!strings.Contains(r.stderr, "which apply never runs\n'jsm-ops-migrator review --version 2' shows it, and so does ") {
		t.Errorf("apply of the preview: exit %d, %s", r.code, r.stderr)
	}
	// The command the first error names shows the plan with the blocker,
	// and review by itself shows the preview.
	if named := reviewOf(t, s, "--version", "1"); !strings.HasPrefix(named.Title, "Plan v1") || len(named.Messages) == 0 || named.Messages[0].Class != tui.BlockerMessage {
		t.Errorf("review --version 1 showed %q with %+v", named.Title, named.Messages)
	}
	if last := reviewOf(t, s); !strings.HasPrefix(last.Title, "Contact preview v2") {
		t.Errorf("review by itself showed %q", last.Title)
	}
}

// Plan refuses while a run is unfinished, so the review offers no new plan
// then, and a new plan that is asked for all the same saves none of its
// settings: resume goes by the ones the run's plan was made with.
func TestTheFormSavesNothingWhileARunIsUnfinished(t *testing.T) {
	s, step := planned(t)
	step.during = func(_ context.Context, key string) error {
		if key == "teams/PT1" {
			s.run("pause")
		}
		return nil
	}
	if r := s.run("apply", "--jsm-plan", "premium", "--accept-file", s.acceptanceFile("known")); r.code != messages.ExitPartial {
		t.Fatalf("the paused apply: exit %d, %s", r.code, r.stderr)
	}
	step.during = nil
	s.terminal = true
	var shown tui.PlanReview
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		shown = r
		return tui.PlanOutcome{Next: tui.NextPlan, Plan: tui.PlanOptions{Provisioning: "scim", Stakeholders: "P4"}}, nil
	}
	r := s.run("--jsm-plan", "premium", "review")
	if !strings.HasPrefix(shown.NoPlan, "A run is unfinished: ") || !strings.HasSuffix(shown.NoPlan, "run 'jsm-ops-migrator resume' to finish it first.") {
		t.Errorf("the review of a workspace with a paused run says of a new plan: %q", shown.NoPlan)
	}
	if r.code == ExitOK || !strings.Contains(r.stderr, "A run is unfinished") {
		t.Errorf("a new plan asked for all the same: exit %d, %s", r.code, r.stderr)
	}
	if cfg := s.config(); cfg.UserProvisioning != "" || cfg.IncludeStakeholders != "" {
		t.Errorf("config.yaml took the settings of a plan that was not made: %+v", cfg)
	}
	// Without a run to finish, a new plan is offered.
	s2, _ := planned(t)
	if free := reviewOf(t, s2); free.NoPlan != "" {
		t.Errorf("the review of a workspace without a run says of a new plan: %q", free.NoPlan)
	}
}

// The form for a new plan starts from what the plan on screen was made
// with, as its version records it: the flags of the plan among them, and
// the side that was read. What the workspace is set to by then says
// nothing of that plan. Only a flag of the review itself comes first.
func TestTheFormStartsFromWhatThePlanWasMadeWith(t *testing.T) {
	s := loggedIn(t, &teamStep{})
	s.terminal = true
	shown := shownPlans(s)
	// With flags alone: config.yaml takes nothing of them.
	flags := []string{"--jsm-plan", "premium", "--user-provisioning", "non-scim", "--include-stakeholders", "P4, P9"}
	if r := s.run(append(flags, "plan")...); r.code != ExitOK || len(*shown) != 1 {
		t.Fatalf("plan: exit %d, %d reviews opened, %s", r.code, len(*shown), r.stderr)
	}
	want := tui.PlanOptions{Provisioning: "non-scim", Stakeholders: "P4,P9"}
	if got := (*shown)[0]; got.Options != want || got.OptionsNote != "" {
		t.Errorf("the review plan ended in opened with %+v, %q", got.Options, got.OptionsNote)
	}
	// The side that was read is one of them, in the review of that plan.
	if r := s.run(append(flags, "plan", "--only", "jsm")...); r.code != ExitOK || len(*shown) != 2 || !strings.Contains(r.stdout, "is unchanged") {
		t.Fatalf("plan --only jsm: exit %d, %d reviews opened, %s\n%s", r.code, len(*shown), r.stderr, r.stdout)
	}
	want.Only = "jsm"
	if got := (*shown)[1].Options; got != want {
		t.Errorf("the review plan --only jsm ended in opened with %+v", got)
	}
	// Opened later, without a flag: the same, though the workspace has no
	// policy saved and the environment says another.
	if cfg := s.config(); cfg.UserProvisioning != "" || cfg.IncludeStakeholders != "" {
		t.Fatalf("config.yaml took the flags of a plan: %+v", cfg)
	}
	t.Setenv("JSM_OPS_MIGRATOR_USER_PROVISIONING", "scim")
	if later := reviewOf(t, s); later.Options != want {
		t.Errorf("the review opened later with %+v", later.Options)
	}
	// A flag of the review is what the operator says now.
	now := want
	now.Provisioning = ""
	if flagged := reviewOf(t, s, "--user-provisioning", ""); flagged.Options != now {
		t.Errorf("review --user-provisioning '' opened with %+v", flagged.Options)
	}
	t.Setenv("JSM_OPS_MIGRATOR_USER_PROVISIONING", "")

	// A version made before plans recorded it has no record: the form
	// starts from the workspace's settings, and says so.
	inState(t, s, `UPDATE plan_versions SET made_with = NULL`)
	old := reviewOf(t, s)
	if old.Options != (tui.PlanOptions{}) || old.OptionsNote != "Plan v1 did not record what it was made with, so the form starts from this workspace's settings as they are now: "+
		"check them before you plan." {
		t.Errorf("the review of a version without a record opened with %+v, %q", old.Options, old.OptionsNote)
	}
}

// A plan of the notification rules is repeated from its review: the form
// starts on that kind, and the plan made from it as it stands is one of the
// notification rules again, not of the contacts. From a plan of another
// kind the form starts none.
func TestAPlanOfTheNotificationRulesIsRepeatedFromItsReview(t *testing.T) {
	for _, kind := range []string{tui.KindRules, tui.KindActivateRules} {
		s, _ := planned(t)
		s.contacts = &contactStep{teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
		s.terminal = true
		var shown []tui.PlanReview
		s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
			shown = append(shown, r)
			if len(shown) == 1 {
				// With the settings as the form has them.
				return tui.PlanOutcome{Next: tui.NextPlan, Plan: r.Options}, nil
			}
			return tui.PlanOutcome{}, nil
		}
		r := s.run("--jsm-plan", "premium", "plan", "--"+kind)
		if r.code != ExitOK || len(shown) != 2 {
			t.Fatalf("plan --%s: exit %d, %d reviews opened, %s\n%s", kind, r.code, len(shown), r.stderr, r.stdout)
		}
		for i, got := range shown {
			if got.Options.Kind != kind || got.Options.Repeat != kind {
				t.Errorf("plan --%s: review %d opened with %+v", kind, i+1, got.Options)
			}
		}
		// It is still the plan shown last, and one of the same kind.
		if v := reviewOf(t, s); v.Options.Kind != kind {
			t.Errorf("after the plan made from the form, review opened with %+v", v.Options)
		}
	}

	// The plan of the migration offers no such kind, and a form that
	// asked for one would be refused: plan's own flag is the way.
	s, _ := planned(t)
	s.contacts = &contactStep{teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
	s.terminal = true
	shown := leavingForAPlan(s, tui.PlanOptions{Kind: tui.KindRules})
	r := s.run("--jsm-plan", "premium", "review")
	if r.code != ExitError || len(*shown) != 1 || (*shown)[0].Options.Repeat != "" ||
		!strings.Contains(r.stderr, "A plan of the notification rules is asked for with 'jsm-ops-migrator plan --notification-rules'") {
		t.Errorf("a plan of the notification rules from the migration's review: exit %d, %d reviews opened, %s", r.code, len(*shown), r.stderr)
	}
}

// Apply stops at a plan's acceptance file before it asks anything, for a
// plan without a warning too. A plan whose file is missing, or one apply
// refuses, is not ready: the menu sends the operator to Review, and the
// review writes the file anew, which planning again would need new
// decisions for.
func TestAPlanWithoutItsAcceptanceFileWaitsForTheReviewToWriteIt(t *testing.T) {
	step := &quietStep{teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
	s := loggedIn(t, step)
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "0 warnings") {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	file := s.artifact("plans", "v1", review.AcceptanceTemplateFile)
	written, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s.terminal = true
	menu := func() (string, string) {
		t.Helper()
		operator := &scriptedMenu{}
		s.menu = operator.menu
		if r := s.run(); len(operator.shown) != 1 {
			t.Fatalf("exit %d, menu shown %d times, %s", r.code, len(operator.shown), r.stderr)
		}
		s.menu = nil
		return strings.Join(operator.shown[0], "\n"), operator.selected[0]
	}
	if status, selected := menu(); !strings.Contains(status, "Plan v1 is ready: 2 changes\n  Choose Apply to run it") || selected != "apply" {
		t.Fatalf("the menu of a plan that is ready, on %q:\n%s", selected, status)
	}

	for _, c := range []struct {
		name, menu, refused string
		missing             bool
		file                []byte
	}{
		{"is missing", "but its acceptance file is missing", "As it is, the acceptance file is missing.", true, nil},
		{"is for another plan", "but apply would refuse its acceptance file",
			"As it is, the acceptance file does not accept this plan: it is for plan v2, not v1.", false,
			bytes.Replace(written, []byte("plan_version: 1"), []byte("plan_version: 2"), 1)},
	} {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if c.file != nil {
			if err := os.WriteFile(file, c.file, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		s.reviewPlan = nil
		if r := s.run("apply", "--version", "1", "--jsm-plan", "premium"); r.code != messages.ExitValidationFailed || len(step.calls) != 0 {
			t.Fatalf("apply of a plan whose acceptance file %s: exit %d, calls %v, %s", c.name, r.code, step.calls, r.stderr)
		}
		if status, selected := menu(); selected != "review" ||
			!strings.Contains(status, "Plan v1 is ready: 2 changes, "+c.menu+"\n  Choose Review to write the file anew, then Apply") {
			t.Errorf("the menu of a plan whose acceptance file %s, on %q:\n%s", c.name, selected, status)
		}
		got := reviewOf(t, s)
		if got.Refused != c.refused || got.Missing != c.missing || got.Restore == nil || got.Accept != nil {
			t.Fatalf("the review of a plan whose acceptance file %s: refused %q, missing %v, restore %v", c.name, got.Refused, got.Missing, got.Restore != nil)
		}
		// The review writes it anew, as plan wrote it.
		var failed error
		s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
			_, failed = r.Restore(ctx)
			return tui.PlanOutcome{}, nil
		}
		r := s.run("review")
		if r.code != ExitOK || failed != nil || !strings.Contains(r.stdout, "Wrote the acceptance file of plan v1 anew: "+displayPath(file)+".") {
			t.Fatalf("the review that wrote the file: exit %d, %v, %s\n%s", r.code, failed, r.stderr, r.stdout)
		}
		if after, err := os.ReadFile(file); err != nil || !bytes.Equal(after, written) {
			t.Errorf("the file written anew: %v\n%s", err, after)
		}
		if after := reviewOf(t, s); after.Refused != "" || after.Missing || after.Restore != nil {
			t.Errorf("the review after it: refused %q, missing %v, restore %v", after.Refused, after.Missing, after.Restore != nil)
		}
		if status, selected := menu(); selected != "apply" || strings.Contains(status, "acceptance file") {
			t.Errorf("the menu after it, on %q:\n%s", selected, status)
		}
	}

	// Apply takes the file the review wrote.
	s.reviewPlan, s.choices = nil, []string{"yes"}
	if r := s.run("apply", "--jsm-plan", "premium"); r.code != ExitOK || len(step.calls) != 2 {
		t.Errorf("apply after the review wrote the file: exit %d, calls %v, %s", r.code, step.calls, r.stderr)
	}
	// A plan that was applied needs no file: nothing is said of one.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if applied := reviewOf(t, s); applied.Refused != "" || applied.Missing || applied.Restore != nil {
		t.Errorf("the review of an applied plan without its file: refused %q, missing %v, restore %v", applied.Refused, applied.Missing, applied.Restore != nil)
	}
}

// A plan of the notification rules that the build before made did not
// record its kind: the upgrade leaves the new column of its version empty.
// Its form starts on no kind, and a new plan that is asked for without one
// is refused, so no plan of the contacts takes the place of the plan on
// screen. Chosen, the kind is planned again.
func TestAPlanThatDidNotRecordItsKindIsNotPlannedAgainAsTheContacts(t *testing.T) {
	for _, kind := range []string{tui.KindRules, tui.KindActivateRules} {
		s, _ := planned(t)
		s.contacts = &contactStep{teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
		if r := s.run("--jsm-plan", "premium", "plan", "--"+kind); r.code != ExitOK || !strings.Contains(r.stdout, "Plan v2: 1 call") {
			t.Fatalf("plan --%s: exit %d, %s\n%s", kind, r.code, r.stderr, r.stdout)
		}
		// As the migration leaves the versions made before it.
		inState(t, s, `UPDATE plan_versions SET made_with = NULL`)

		s.terminal = true
		var shown []tui.PlanReview
		chosen := tui.KindUnknown
		s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
			shown = append(shown, r)
			if len(shown) == 1 {
				with := r.Options
				with.Kind = chosen
				return tui.PlanOutcome{Next: tui.NextPlan, Plan: with}, nil
			}
			return tui.PlanOutcome{}, nil
		}
		// With the form as it stands: nothing is planned.
		r := s.run("--jsm-plan", "premium", "review", "--version", "2")
		if len(shown) != 1 || shown[0].Options.Kind != tui.KindUnknown || shown[0].Options.Repeat != tui.KindUnknown ||
			!strings.HasSuffix(shown[0].OptionsNote, "What to plan is yours to choose: it did not record that either.") {
			t.Fatalf("plan --%s, carried over: %d reviews opened, the first with %+v, %q", kind, len(shown), shown[0].Options, shown[0].OptionsNote)
		}
		if r.code != ExitError || !strings.Contains(r.stderr, "Choose what to plan") {
			t.Errorf("plan --%s, carried over, planned again without a kind: exit %d, %s", kind, r.code, r.stderr)
		}
		if _, err := os.Stat(s.artifact("plans", "v3")); !os.IsNotExist(err) {
			t.Errorf("plan --%s, carried over: a plan was made in its place: %v", kind, err)
		}
		// With the kind chosen: that kind is planned, and its plan records
		// it from then on.
		shown, chosen = nil, kind
		r = s.run("--jsm-plan", "premium", "review", "--version", "2")
		if r.code != ExitOK || len(shown) != 2 || shown[1].Options.Kind != kind || shown[1].Options.Repeat != kind {
			t.Errorf("plan --%s, carried over, planned again as chosen: exit %d, %d reviews opened, %s", kind, r.code, len(shown), r.stderr)
		}
	}
}
