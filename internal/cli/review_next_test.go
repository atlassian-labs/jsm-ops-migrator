package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// leavingFor stands in for the operator at every review of s: the nth one
// is left for nexts[n], and those after the last are just left. The
// returned list fills with what each review was opened with.
func leavingFor(s *loginSetup, nexts ...string) *[]tui.PlanReview {
	shown := &[]tui.PlanReview{}
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		*shown = append(*shown, r)
		if n := len(*shown) - 1; n < len(nexts) {
			return tui.PlanOutcome{Next: nexts[n]}, nil
		}
		return tui.PlanOutcome{}, nil
	}
	return shown
}

// In a terminal, plan ends in the review of the plan it made, so nobody
// has to open its files. Everywhere else it ends as before, and says where
// the files are and what to do with the CSV.
func TestPlanEndsInTheReviewOfWhatItPlanned(t *testing.T) {
	m := newMappingSetup(t)
	shown := leavingFor(m.loginSetup)

	// The users' directory changed: the plan is a new version.
	m.directory(record("known-1", "known@example.com", "active", "cloud-1"))
	m.terminal = true
	r := m.run("plan", "--jsm-plan", "premium")
	if r.code != ExitOK || len(*shown) != 1 {
		t.Fatalf("plan in a terminal: exit %d, %d reviews opened, %s\n%s", r.code, len(*shown), r.stderr, r.stdout)
	}
	got := (*shown)[0]
	if got.Title != "Plan v2 • acme.atlassian.net" || got.Since != 1 || got.Users == nil || got.SaveUsers == nil || got.OpenUsers {
		t.Errorf("the review plan opened: title %q, since v%d, users %v, save %v", got.Title, got.Since, got.Users != nil, got.SaveUsers != nil)
	}
	// The plan says what it made before the screen opens, and not what to
	// do with the CSV: the screen is where the users are decided.
	out := tui.Unstyled(r.stdout)
	if !strings.Contains(out, "Plan v2: 0 calls.") || !strings.Contains(out, "Review files: ") || strings.Contains(out, "mapping.csv") {
		t.Errorf("what plan printed in a terminal:\n%s", out)
	}
	noLeaks(t, m.dir, r)

	// An unchanged plan opens the review of the version it kept.
	if r = m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || len(*shown) != 2 || (*shown)[1].Title != got.Title ||
		!strings.Contains(r.stdout, "Plan v2 is unchanged") {
		t.Errorf("an unchanged plan: exit %d, %d reviews opened\n%s", r.code, len(*shown), r.stdout)
	}

	// Without a terminal, with --non-interactive and with JSON output there
	// is no screen: the files are the way, and plan says so.
	m.directory(record("known-1", "known@example.com", "active", "cloud-1"), record("found-2", "missing@example.com", "active", "cloud-1"))
	m.terminal = false
	if r = m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || len(*shown) != 2 ||
		!strings.Contains(r.stdout, "mapping.csv and enter one choice in review_decision for every user row. Then run 'jsm-ops-migrator plan approve-mappings'.") {
		t.Errorf("plan without a terminal: exit %d, %d reviews opened\n%s", r.code, len(*shown), r.stdout)
	}
	m.terminal = true
	for _, flag := range []string{"--non-interactive", "--output=json"} {
		if r = m.run("plan", "--jsm-plan", "premium", flag); r.code != ExitOK || len(*shown) != 2 {
			t.Errorf("plan %s: exit %d, %d reviews opened, %s", flag, r.code, len(*shown), r.stderr)
		}
	}
}

// How plan ends does not depend on what is done in its review. A plan with
// a blocker shows it there, and is blocked all the same.
func TestABlockedPlanIsStillBlockedAfterItsReview(t *testing.T) {
	s := newLoginSetup(t)
	s.steps = []engine.Step{&teamStep{jsmReadErr: fmt.Errorf("GET /v1/teams: 403: %w", httperr.ErrForbidden)}}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	s.run("login", "--site", "acme", "--org-id", "org-1")
	shown := leavingFor(s)
	s.terminal = true
	r := s.run("plan", "--jsm-plan", "premium")
	if r.code != messages.ExitBlocked || len(*shown) != 1 || !strings.Contains(tui.Unstyled(r.stderr), "Plan v1 has 1 blocker to fix first") {
		t.Fatalf("exit %d, %d reviews opened, %s", r.code, len(*shown), r.stderr)
	}
	if got := (*shown)[0]; got.Accept != nil || len(got.Messages) != 2 || got.Messages[0].Class != tui.BlockerMessage {
		t.Errorf("the review of a blocked plan: accept %v, messages %+v", got.Accept != nil, got.Messages)
	}
}

// The review is left for apply once nothing stands before it. Apply then
// runs as if it had been typed with the same global flags, and asks its
// own question before the first call.
func TestTheReviewIsLeftForApply(t *testing.T) {
	s, step := planned(t)
	shown := leavingFor(s, tui.NextApply)
	s.terminal = true
	// The warning was accepted in an earlier review.
	s.reviewPlan = func(inner func(context.Context, io.Reader, io.Writer, bool, tui.PlanReview) (tui.PlanOutcome, error)) func(context.Context, io.Reader, io.Writer, bool, tui.PlanReview) (tui.PlanOutcome, error) {
		return func(ctx context.Context, in io.Reader, out io.Writer, color bool, r tui.PlanReview) (tui.PlanOutcome, error) {
			if _, err := r.Accept(ctx, "teams/PT1/member_dropped", "Casey left the company"); err != nil {
				t.Errorf("accept: %v", err)
			}
			return inner(ctx, in, out, color, r)
		}
	}(s.reviewPlan)
	s.choices = []string{"yes"}
	r := s.run("--jsm-plan", "premium", "review")
	if r.code != ExitOK || len(*shown) != 1 || !slices.Equal(step.calls, []string{"teams/PT1", "teams/PT2"}) {
		t.Fatalf("exit %d, %d reviews opened, calls %v, %s\n%s", r.code, len(*shown), step.calls, r.stderr, r.stdout)
	}
	// What the review saved is said before apply starts, apply asked its
	// one question, and the reason is in the confirmation.
	out := tui.Unstyled(r.stdout)
	accepted, applied := strings.Index(out, "Accepted 1 warning of plan v1"), strings.Index(out, "2 of 2 items done")
	if accepted < 0 || applied < accepted || !slices.Equal(s.asked[len(s.asked)-1:], []string{"Apply plan v1 to acme.atlassian.net?"}) {
		t.Errorf("asked %q\n%s", s.asked, out)
	}
	conf, err := os.ReadFile(s.artifact("plans", "v1", review.ConfirmationFile))
	if err != nil || !strings.Contains(string(conf), "Reason: Casey left the company") {
		t.Errorf("confirmation.md: %v\n%s", err, conf)
	}
	noLeaks(t, s.dir, r)
}

// An operator who answers no to apply's question is back where the review
// left them: nothing was written, and nothing else runs.
func TestApplyAfterTheReviewStillAsks(t *testing.T) {
	s, step := planned(t)
	shown := leavingFor(s, tui.NextApply)
	s.terminal, s.choices = true, []string{"no"}
	s.answers = [][]string{{"known"}}
	r := s.run("--jsm-plan", "premium", "review")
	if r.code != ExitOK || len(*shown) != 1 || len(step.calls) != 0 || !strings.Contains(r.stdout, "Plan v1 was not applied: nothing was written.") {
		t.Errorf("exit %d, %d reviews opened, calls %v, %s\n%s", r.code, len(*shown), step.calls, r.stderr, r.stdout)
	}
}

// The review is left for a new plan with r, and that plan ends in its own
// review. A contact preview is left for a new preview.
func TestTheReviewIsLeftForANewPlan(t *testing.T) {
	s, _ := planned(t)
	shown := leavingFor(s, tui.NextPlan)
	s.terminal = true
	r := s.run("--jsm-plan", "premium", "review")
	if r.code != ExitOK || len(*shown) != 2 || !strings.Contains(r.stdout, "Plan v1 is unchanged") {
		t.Fatalf("exit %d, %d reviews opened, %s\n%s", r.code, len(*shown), r.stderr, r.stdout)
	}
	// Left for a new plan from the review that plan itself opened, the next
	// plan runs once the first has ended.
	shown = leavingFor(s, tui.NextPlan, tui.NextPlan)
	if r = s.run("--jsm-plan", "premium", "plan"); r.code != ExitOK || len(*shown) != 3 || strings.Count(r.stdout, "Plan v1 is unchanged") != 3 {
		t.Errorf("plan, plan again twice: exit %d, %d reviews opened, %s\n%s", r.code, len(*shown), r.stderr, r.stdout)
	}
}

// From the menu, what the operator asked for on the way out of the review
// runs before the menu comes back, and its result is what the menu shows.
func TestTheMenuRunsWhatTheReviewWasLeftFor(t *testing.T) {
	s, step := planned(t)
	leavingFor(s, tui.NextApply)
	operator := &scriptedMenu{choices: []string{"review"}}
	s.menu = operator.menu
	s.terminal, s.choices, s.answers = true, []string{"yes"}, [][]string{{"known"}}
	r := s.run("--jsm-plan", "premium")
	if r.code != ExitOK || len(operator.shown) != 2 || !slices.Equal(step.calls, []string{"teams/PT1", "teams/PT2"}) {
		t.Fatalf("exit %d, menu shown %d times, calls %v, %s", r.code, len(operator.shown), step.calls, r.stderr)
	}
	if after := strings.Join(operator.shown[1], "\n"); !strings.Contains(after, "\n\nApply finished\n  Run ") || strings.Contains(after, "Review finished") {
		t.Errorf("the menu after the review was left for apply:\n%s", after)
	}
}

// plan review-mappings opens the same screen, so what it is left for runs
// too, whether or not anything was saved there.
func TestTheUsersReviewIsLeftForWhatWasAskedFor(t *testing.T) {
	m := newMappingSetup(t)
	shown := leavingFor(m.loginSetup, tui.NextPlan)
	m.terminal = true
	r := m.run("--jsm-plan", "premium", "plan", "review-mappings")
	if r.code != ExitOK || len(*shown) != 2 || !(*shown)[0].OpenUsers || (*shown)[1].OpenUsers ||
		!strings.Contains(r.stdout, "Plan v1 is unchanged") || strings.Contains(r.stdout, "Left the review without saving") {
		t.Errorf("left for a new plan: exit %d, %d reviews opened, %s\n%s", r.code, len(*shown), r.stderr, r.stdout)
	}
	// Left for nothing, it says that nothing was saved, as before.
	shown = leavingFor(m.loginSetup)
	if r = m.run("plan", "review-mappings"); r.code != ExitOK || len(*shown) != 1 || !strings.Contains(r.stdout, "Left the review without saving: the decisions are as they were.") {
		t.Errorf("just left: exit %d, %d reviews opened\n%s", r.code, len(*shown), r.stdout)
	}
}

// savingAs stands in for an operator of s who saves the users as proposed
// in every review, accepts the warnings where there are any, and leaves
// for next.
func savingAs(s *loginSetup, next string) {
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		if r.SaveUsers != nil {
			choices := make([]tui.ReviewChoice, len(r.Users.Users))
			for i := range choices {
				choices[i] = tui.ReviewChoice{Decision: tui.Defer}
			}
			_, _ = r.SaveUsers(ctx, choices)
		}
		if r.Accept != nil {
			for _, msg := range r.Messages {
				if msg.Class == tui.WarningMessage {
					_, _ = r.Accept(ctx, msg.ID, "known")
				}
			}
		}
		return tui.PlanOutcome{Next: next}, nil
	}
}

// A save that fails in the review plan ends in is said, and is not the
// plan's error: plan exits as it would without the screen. In review
// itself it is the command's error, unless the operator left for something
// else, which then runs.
func TestASaveThatFailsInPlansReviewIsNotThePlansError(t *testing.T) {
	m := newMappingSetup(t)
	m.apis.ActiveOrgAdmin = false
	savingAs(m.loginSetup, "")
	m.terminal = true
	r := m.run("plan", "--jsm-plan", "premium")
	if r.code != ExitOK || !strings.Contains(tui.Unstyled(r.stderr), "! Not saved in the review: Approval requires an active account with the organization admin role") ||
		strings.Contains(r.stderr, "Error:") {
		t.Errorf("plan: exit %d, %s", r.code, r.stderr)
	}
	// The menu shows the plan's result with what was not saved.
	operator := &scriptedMenu{choices: []string{"plan"}}
	m.menu = operator.menu
	if r = m.run("--jsm-plan", "premium"); len(operator.shown) != 2 {
		t.Fatalf("exit %d, menu shown %d times, %s", r.code, len(operator.shown), r.stderr)
	}
	if after := strings.Join(operator.shown[1], "\n"); !strings.Contains(after, "\n\nPlan finished\n  Plan v1 is unchanged") ||
		!strings.Contains(after, "\n  Not saved in the review: Approval requires an active account with the organization admin role") {
		t.Errorf("the menu after the plan:\n%s", after)
	}
	m.menu = nil

	// In review it is the error, and exit 1.
	if r = m.run("review"); r.code != ExitError || !strings.Contains(r.stderr, "Approval requires an active account with the organization admin role") {
		t.Errorf("review: exit %d, %s", r.code, r.stderr)
	}
	// Left for a new plan, the plan runs, and the failure is said first.
	shown := 0
	inner := m.reviewPlan
	savingAs(m.loginSetup, tui.NextPlan)
	first := m.reviewPlan
	m.reviewPlan = func(ctx context.Context, in io.Reader, out io.Writer, color bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		if shown++; shown == 1 {
			return first(ctx, in, out, color, r)
		}
		return tui.PlanOutcome{}, nil
	}
	if r = m.run("--jsm-plan", "premium", "review"); r.code != ExitOK || shown != 2 || !strings.Contains(r.stderr, "Not saved in the review: ") || !strings.Contains(r.stdout, "Plan v1 is unchanged") {
		t.Errorf("review left for a new plan: exit %d, %d reviews opened, %s\n%s", r.code, shown, r.stderr, r.stdout)
	}
	m.reviewPlan = inner
}

// After a contact preview, apply by itself takes the preview, which it
// never runs. The review tells apply which version was reviewed, so the
// plan that is still to apply is the one applied.
func TestApplyAfterTheReviewRunsTheVersionThatWasReviewed(t *testing.T) {
	s, step := planned(t)
	s.contacts = &teamStep{}
	if r := s.run("plan", "--contacts", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "Contact preview v2") {
		t.Fatalf("the preview: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	// Review by itself opens what was shown last, the preview, which takes
	// no decision and offers no apply.
	if preview := reviewOf(t, s); !preview.Preview || preview.Accept != nil || preview.ReadOnly == "" {
		t.Errorf("review after a preview: %+v", preview)
	}
	savingAs(s, tui.NextApply)
	s.terminal, s.choices = true, []string{"yes"}
	r := s.run("--jsm-plan", "premium", "review", "--version", "1")
	if r.code != ExitOK || !slices.Equal(step.calls, []string{"teams/PT1", "teams/PT2"}) {
		t.Errorf("exit %d, calls %v, %s\n%s", r.code, step.calls, r.stderr, r.stdout)
	}
}

// A contact plan that writes is left for apply as any plan is: apply is
// told its version and runs it with the contact step. The form for a new
// plan starts from it as a plan of the contacts.
func TestAContactPlanIsAppliedFromItsReview(t *testing.T) {
	s, _ := planned(t)
	step := &contactStep{teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
	s.contacts = step
	s.terminal, s.choices = true, []string{"yes"}
	var shown []tui.PlanReview
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		shown = append(shown, r)
		if len(shown) > 1 || r.Accept == nil || len(r.Messages) != 1 {
			return tui.PlanOutcome{}, nil
		}
		if _, err := r.Accept(ctx, r.Messages[0].ID, "the rule is checked after the run"); err != nil {
			return tui.PlanOutcome{}, err
		}
		return tui.PlanOutcome{Next: tui.NextApply}, nil
	}
	r := s.run("--jsm-plan", "premium", "plan", "--contacts")
	if r.code != ExitOK || !slices.Equal(step.calls, []string{"contacts/C1"}) {
		t.Fatalf("exit %d, calls %v, %s\n%s", r.code, step.calls, r.stderr, r.stdout)
	}
	if len(shown) != 1 || shown[0].Preview || shown[0].ReadOnly != "" || shown[0].Options.Kind != tui.KindContacts {
		t.Errorf("the reviews: %d, the first: preview %v, read-only %q, a plan of %q",
			len(shown), shown[0].Preview, shown[0].ReadOnly, shown[0].Options.Kind)
	}
}

// leavingForAPlan stands in for the operator of s: the first review is
// left for a new plan with these settings, and every later one is just
// left. The returned list fills with what each review was opened with.
func leavingForAPlan(s *loginSetup, with tui.PlanOptions) *[]tui.PlanReview {
	shown := &[]tui.PlanReview{}
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		*shown = append(*shown, r)
		if len(*shown) == 1 {
			return tui.PlanOutcome{Next: tui.NextPlan, Plan: with}, nil
		}
		return tui.PlanOutcome{}, nil
	}
	return shown
}

// A new plan is made with the settings chosen in the review: who grants
// access and the stakeholders, which are saved for the workspace because
// apply needs them too, and which side is read again.
func TestANewPlanIsMadeWithTheSettingsChosenInTheReview(t *testing.T) {
	s, _ := planned(t)
	s.terminal = true
	shown := leavingForAPlan(s, tui.PlanOptions{Provisioning: "non-scim", Stakeholders: "P4,P9", Only: "jsm"})
	r := s.run("--jsm-plan", "premium", "review")
	if r.code != ExitOK || len(*shown) != 2 {
		t.Fatalf("exit %d, %d reviews opened, %s\n%s", r.code, len(*shown), r.stderr, r.stdout)
	}
	// The review opened with what its plan was made with, which was
	// nothing.
	if first := (*shown)[0]; first.Options != (tui.PlanOptions{}) || first.OptionsNote != "" {
		t.Errorf("the first review opened with %+v, %q", first.Options, first.OptionsNote)
	}
	// The plan that followed ran with the settings, read JSM alone, and
	// its own review opens with them, the side that was read among them.
	if s.env.Config.UserProvisioning != "non-scim" || s.env.Config.IncludeStakeholders != "P4,P9" ||
		!strings.Contains(r.stdout, "Using the PagerDuty read of ") || !strings.Contains(r.stdout, "Read JSM: complete") {
		t.Errorf("the plan ran with %q and %q\n%s", s.env.Config.UserProvisioning, s.env.Config.IncludeStakeholders, r.stdout)
	}
	if second := (*shown)[1]; second.Options != (tui.PlanOptions{Provisioning: "non-scim", Stakeholders: "P4,P9", Only: "jsm"}) {
		t.Errorf("the review of the new plan opened with %+v", second.Options)
	}
	// They are the workspace's from then on, for a plan and an apply typed
	// later, and the site saved before is still there.
	if cfg := s.config(); cfg.UserProvisioning != "non-scim" || cfg.IncludeStakeholders != "P4,P9" || cfg.Site != "acme.atlassian.net" || cfg.CloudID == "" {
		t.Errorf("config.yaml: %+v", cfg)
	}
	s.terminal = false
	if r = s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || s.env.Config.UserProvisioning != "non-scim" {
		t.Errorf("a plan typed later: exit %d, ran with %q", r.code, s.env.Config.UserProvisioning)
	}

	// A preview is asked for the same way. This build of the tests has no
	// step for one, and says so: the flag reached plan.
	s.terminal = true
	leavingForAPlan(s, tui.PlanOptions{Provisioning: "non-scim", Stakeholders: "P4,P9", Kind: tui.KindContacts})
	if r = s.run("--jsm-plan", "premium", "review"); r.code != ExitError || !strings.Contains(r.stderr, "Contact planning is unavailable in this build") {
		t.Errorf("a preview: exit %d, %s", r.code, r.stderr)
	}
	// Settings no plan takes are refused before anything is saved.
	for _, bad := range []tui.PlanOptions{{Provisioning: "manual"}, {Only: "both"}} {
		shown = leavingForAPlan(s, bad)
		if r = s.run("--jsm-plan", "premium", "review"); r.code != ExitError || len(*shown) != 1 || s.config().UserProvisioning != "non-scim" {
			t.Errorf("%+v: exit %d, %d reviews opened, config %+v, %s", bad, r.code, len(*shown), s.config(), r.stderr)
		}
	}
}

// What the form says wins over the environment for the plan made from it,
// and the form says that the environment wins in the commands typed later.
// It opens with what the plan on screen was made with, which the
// environment set since says nothing of.
func TestTheSettingsChosenInTheReviewWinOverTheEnvironment(t *testing.T) {
	s, _ := planned(t)
	t.Setenv("JSM_OPS_MIGRATOR_USER_PROVISIONING", "scim")
	s.terminal = true
	shown := leavingForAPlan(s, tui.PlanOptions{})
	r := s.run("--jsm-plan", "premium", "review")
	if r.code != ExitOK || len(*shown) != 2 {
		t.Fatalf("exit %d, %d reviews opened, %s", r.code, len(*shown), r.stderr)
	}
	first := (*shown)[0]
	if first.Options.Provisioning != "" || first.OptionsNote != "JSM_OPS_MIGRATOR_USER_PROVISIONING is set in the environment, which wins over config.yaml: "+
		"the plan made here uses what the form says, and commands typed later use the environment." {
		t.Errorf("the review opened with %+v, %q", first.Options, first.OptionsNote)
	}
	// Review only was left as it was: the plan that followed ran without
	// a policy.
	if s.env.Config.UserProvisioning != "" || (*shown)[1].Options.Provisioning != "" {
		t.Errorf("the plan ran with %q, and its review opened with %+v", s.env.Config.UserProvisioning, (*shown)[1].Options)
	}
}

// What the form gave the new plan stays with what that plan's review is
// left for, typed or from the menu: apply runs with the policy the plan
// was made with, whatever the environment says.
func TestApplyAfterANewPlanKeepsThePlansSettings(t *testing.T) {
	for _, fromMenu := range []bool{false, true} {
		s, step := planned(t)
		t.Setenv("JSM_OPS_MIGRATOR_USER_PROVISIONING", "scim")
		shown := 0
		s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
			if shown++; shown == 1 {
				return tui.PlanOutcome{Next: tui.NextPlan, Plan: tui.PlanOptions{Provisioning: "non-scim"}}, nil
			}
			if _, err := r.Accept(ctx, "teams/PT1/member_dropped", "known"); err != nil {
				t.Errorf("accept: %v", err)
			}
			return tui.PlanOutcome{Next: tui.NextApply}, nil
		}
		s.terminal, s.choices = true, []string{"yes"}
		args := []string{"--jsm-plan", "premium", "review"}
		if fromMenu {
			operator := &scriptedMenu{choices: []string{"review"}}
			s.menu = operator.menu
			args = args[:2]
		}
		r := s.run(args...)
		if r.code != ExitOK || shown != 2 || len(step.calls) != 2 || s.env.Command != "apply" || s.env.Config.UserProvisioning != "non-scim" {
			t.Errorf("from the menu %v: exit %d, %d reviews opened, calls %v, %s ran with %q, %s", fromMenu, r.code, shown, step.calls, s.env.Command, s.env.Config.UserProvisioning, r.stderr)
		}
	}
}

// A setting this run was given with a flag is not the workspace's: left as
// it was in the form, it is not written to config.yaml, and the plan made
// from the form still runs with it.
func TestTheFormSavesOnlyWhatWasChangedInIt(t *testing.T) {
	s, _ := planned(t)
	cfg := s.config()
	cfg.UserProvisioning, cfg.IncludeStakeholders = "non-scim", "P4"
	ws, err := store.OpenWorkspace(s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(ws, cfg); err != nil {
		t.Fatal(err)
	}
	// The plan on screen is one made with them.
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	s.terminal = true
	// The flag says scim for this run. The form opens with it, and only the
	// side to read is changed.
	var opened tui.PlanOptions
	shown := 0
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		if shown++; shown == 1 {
			opened = r.Options
			with := r.Options
			with.Only = "jsm"
			return tui.PlanOutcome{Next: tui.NextPlan, Plan: with}, nil
		}
		return tui.PlanOutcome{}, nil
	}
	r := s.run("--jsm-plan", "premium", "--user-provisioning", "scim", "review")
	if r.code != ExitOK || shown != 2 || opened != (tui.PlanOptions{Provisioning: "scim", Stakeholders: "P4"}) || s.env.Config.UserProvisioning != "scim" {
		t.Fatalf("exit %d, %d reviews opened, the form opened with %+v, the plan ran with %q, %s", r.code, shown, opened, s.env.Config.UserProvisioning, r.stderr)
	}
	if got := s.config(); got.UserProvisioning != "non-scim" || got.IncludeStakeholders != "P4" {
		t.Errorf("config.yaml took over the flag of one run: %+v", got)
	}
	// Changed in the form, the stakeholders are saved, and the policy the
	// form did not touch still is not.
	shown = 0
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		if shown++; shown == 1 {
			with := r.Options
			with.Stakeholders = "P4,P9"
			return tui.PlanOutcome{Next: tui.NextPlan, Plan: with}, nil
		}
		return tui.PlanOutcome{}, nil
	}
	if r = s.run("--jsm-plan", "premium", "--user-provisioning", "scim", "review"); r.code != ExitOK {
		t.Fatalf("exit %d, %s", r.code, r.stderr)
	}
	if got := s.config(); got.UserProvisioning != "non-scim" || got.IncludeStakeholders != "P4,P9" {
		t.Errorf("config.yaml after the stakeholders were changed: %+v", got)
	}
}

// The menu counts the warnings that have a reason as the review shows
// them. A file apply would refuse accepts none there either, so the menu
// sends the operator to Review, where each warning says what is wrong with
// the file, and not to an Apply that would refuse it.
func TestTheMenuCountsTheWarningsAsTheReviewShowsThem(t *testing.T) {
	s, _ := planned(t)
	s.terminal = true
	file := s.artifact("plans", "v1", review.AcceptanceTemplateFile)
	menu := func() (string, string) {
		t.Helper()
		operator := &scriptedMenu{}
		s.menu = operator.menu
		if r := s.run(); len(operator.shown) != 1 {
			t.Fatalf("exit %d, menu shown %d times, %s", r.code, len(operator.shown), r.stderr)
		}
		return strings.Join(operator.shown[0], "\n"), operator.selected[0]
	}
	const toAccept = "Plan v1 is ready: 2 changes, 1 warning to accept\n  Choose Review to read it and accept its warning, then Apply"
	if status, selected := menu(); !strings.Contains(status, toAccept) || selected != "review" {
		t.Fatalf("before a reason is given, on %q:\n%s", selected, status)
	}

	// With a reason in the file, apply is next.
	accepted := typedInto(t, file, droppedWarning, "Casey left the company")
	if status, selected := menu(); strings.Contains(status, "to accept") || !strings.Contains(status, "Plan v1 is ready: 2 changes\n") || selected != "apply" {
		t.Errorf("with the warning accepted in the file, on %q:\n%s", selected, status)
	}

	// The same reason given twice, and beside an entry for what is no
	// warning of the plan: apply refuses both files, whatever they say.
	for name, more := range map[string]string{
		"with the warning listed twice":            entry(droppedWarning, "Casey left the company"),
		"with an entry for no warning of the plan": entry("teams/PT9/no_such_warning", "left over"),
	} {
		if err := os.WriteFile(file, append(bytes.Clone(accepted), more...), 0o600); err != nil {
			t.Fatal(err)
		}
		if status, selected := menu(); !strings.Contains(status, toAccept) || selected != "review" {
			t.Errorf("a file %s, on %q:\n%s", name, selected, status)
		}
		if got := reviewOf(t, s); got.Messages[0].Reason != "" || got.Refused == "" {
			t.Errorf("the review of a file %s: %+v, refused %q", name, got.Messages[0], got.Refused)
		}
	}
	// So does a file for another plan.
	if err := os.WriteFile(file, bytes.Replace(accepted, []byte("plan_version: 1"), []byte("plan_version: 2"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if status, selected := menu(); !strings.Contains(status, toAccept) || selected != "review" {
		t.Errorf("a file for another plan, on %q:\n%s", selected, status)
	}
}
