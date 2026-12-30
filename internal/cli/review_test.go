package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/admin"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/jira"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/users"
)

// shownPlans stands in for the operator at the plan review of s: it leaves
// at once, and the returned list fills with what each review was opened
// with.
func shownPlans(s *loginSetup) *[]tui.PlanReview {
	shown := &[]tui.PlanReview{}
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		*shown = append(*shown, r)
		return tui.PlanOutcome{}, nil
	}
	return shown
}

// reviewOf runs review with args in a terminal and returns what the screen
// was opened with.
func reviewOf(t *testing.T, s *loginSetup, args ...string) tui.PlanReview {
	t.Helper()
	// Whoever stood at the screen before stands there again afterwards.
	defer func(before func(context.Context, io.Reader, io.Writer, bool, tui.PlanReview) (tui.PlanOutcome, error)) {
		s.reviewPlan = before
	}(s.reviewPlan)
	shown := shownPlans(s)
	s.terminal = true
	if r := s.run(append([]string{"review"}, args...)...); r.code != ExitOK || len(*shown) != 1 {
		t.Fatalf("review %v: exit %d, %d reviews opened, %s\n%s", args, r.code, len(*shown), r.stderr, r.stdout)
	}
	return (*shown)[0]
}

// The review shows what the review files hold of the latest plan: when it
// was made and from what, what stands between it and apply, its counts and
// every item in the plan's order.
func TestReviewShowsTheLatestPlan(t *testing.T) {
	// The review is compared whole, and it names the choices about
	// services its plan was made with: one that the shell go test runs in
	// sets would be among them.
	withoutSettingsAround(t)
	s, _ := planned(t)
	got := reviewOf(t, s)
	want := tui.PlanReview{
		Title:  "Plan v1 • acme.atlassian.net",
		Made:   "Made 27 Oct 2026 09:00 UTC from the PagerDuty read of 09:00 (complete) and the JSM read of 09:00 (complete).",
		Counts: [][]string{{"Step", "create", "update", "delete", "map", "skip", "manual", "verify"}, {"teams", "2", "0", "0", "0", "0", "0", "0"}},
		Items: []tui.PlanItem{
			{Key: "teams/PT1", Action: "create", Summary: "Create Platform", Calls: true, Details: []string{"Warning member_dropped: Casey is not migrated."}},
			{Key: "teams/PT2", Action: "create", Summary: "Create Payments", Calls: true},
		},
		Messages: []tui.PlanMessage{{
			Class: tui.WarningMessage, ID: "teams/PT1/member_dropped", Code: "member_dropped", About: "teams/PT1", Text: "Casey is not migrated.",
			Todo: "Apply runs only after this warning is accepted, with a reason.",
		}},
	}
	// Its warning can be accepted there. What saves it has no words to
	// compare.
	if got.Accept == nil {
		t.Error("the warning of the latest plan cannot be accepted")
	}
	got.Accept = nil
	if fmt.Sprintf("%#v", got) != fmt.Sprintf("%#v", want) {
		t.Errorf("got  %#v\nwant %#v", got, want)
	}

	// The command changes nothing, and it is not the next step's hint: the
	// menu's result names the plan it showed.
	shownPlans(s)
	r := s.run("review")
	if r.code != ExitOK || strings.Contains(r.stdout, "Error") || r.stderr != "" {
		t.Errorf("exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	noLeaks(t, s.dir, r)
}

func TestReviewRuleUpdateUsesCurrentJSMName(t *testing.T) {
	it := review.Item{Key: "contacts/P1/notification-rule/high", Action: review.Update,
		JSM: &review.Ref{Type: "notification_rule", ID: "staged"}, Payload: json.RawMessage(`{"name":"High urgency","order":0}`),
		Details: []string{"Removed JSM push contact after 3 min."},
	}
	// Previously saved plans have no delivery details and carry the same proposal name.
	for _, details := range [][]string{it.Details, nil} {
		it.Details = details
		p := review.Plan{Items: []review.Item{it}}
		got := reviewItems(p, review.Diff{}, nil)[0]
		want := []string{"Changes JSM notification_rule staged", "Sends: the current JSM rule name with the reviewed update."}
		if !slices.Equal(got.SummaryDetails, details) || !slices.Equal(got.Details, want) {
			t.Fatalf("got %v, want %v", got.Details, want)
		}
		if len(details) > 0 {
			d := review.Diff{From: 1, To: 2, Added: p.Items}
			if !strings.Contains(string(review.RenderPlan(p)), details[0]) || !strings.Contains(string(review.RenderDiff(d)), details[0]) ||
				!slices.Equal(reviewChanges(d)[0].Details, details) {
				t.Fatal("delivery details missing from a review surface")
			}
		}
	}
}

// linkedStep plans teams that wait for one another, one with what its call
// sends and one that changes a team JSM already has.
type linkedStep struct{ *teamStep }

func (s linkedStep) Plan(context.Context, engine.PlanInput) (engine.Planned, error) {
	body, err := json.Marshal(map[string]string{"name": "Platform"})
	if err != nil {
		return engine.Planned{}, err
	}
	p := engine.Planned{Items: []review.Item{
		{Key: "teams/PT1", Action: review.Create, Summary: "Create Platform", Payload: body},
		{Key: "teams/PT2", Action: review.Update, Summary: "Rename Payments", JSM: &review.Ref{Type: "team", ID: "j2"}, DependsOn: []string{"teams/PT1"}},
		{Key: "teams/PT3", Action: review.Map, Summary: "Map Search", PagerDuty: &review.Ref{Type: "team", ID: "PT3"}, JSM: &review.Ref{Type: "team", ID: "j3"}},
	}}
	for i := 4; i <= 10; i++ {
		p.Items = append(p.Items, review.Item{Key: fmt.Sprintf("teams/PT%d", i), Action: review.Create, Summary: "Create a team", DependsOn: []string{"teams/PT1", "teams/PT2"}})
	}
	return p, nil
}

// An item is shown with what plan.json alone holds of it: what its call
// sends, the object it changes or links to, what it waits for and what
// waits for it.
func TestReviewShowsWhatAnItemSendsAndWaitsFor(t *testing.T) {
	s := newLoginSetup(t)
	s.steps = []engine.Step{linkedStep{&teamStep{}}}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	s.run("login", "--site", "acme", "--org-id", "org-1")
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	items := reviewOf(t, s).Items
	if len(items) != 10 {
		t.Fatalf("%d items: %+v", len(items), items)
	}
	for i, want := range [][]string{
		{`Sends: {"name":"Platform"}`, "Needed by teams/PT2, teams/PT4, teams/PT5, teams/PT6, teams/PT7 and 3 more"},
		{"Changes JSM team j2", "After teams/PT1", "Needed by teams/PT4, teams/PT5, teams/PT6, teams/PT7, teams/PT8 and 2 more"},
		{"Links to JSM team j3"},
		{"After teams/PT1, teams/PT2"},
	} {
		if !slices.Equal(items[i].Details, want) {
			t.Errorf("%s: details %q, want %q", items[i].Key, items[i].Details, want)
		}
	}
	if items[1].Calls != true || items[2].Calls != false || items[2].Action != "map" {
		t.Errorf("an update makes a call and a map makes none: %+v, %+v", items[1], items[2])
	}
	// The details name the first of a long list. In full, the item names
	// them all: nothing the plan holds of it is left to its file.
	all := []string{`Sends: {"name":"Platform"}`, "Needed by teams/PT2, teams/PT4, teams/PT5, teams/PT6, teams/PT7, teams/PT8, teams/PT9, teams/PT10"}
	if !slices.Equal(items[0].Full, all) || items[2].Full != nil || items[3].Full != nil {
		t.Errorf("in full: %q, %q, %q, want %q and nothing more for the others", items[0].Full, items[2].Full, items[3].Full, all)
	}
}

// A plan is compared with the version before it, and an earlier version
// can be looked at, which says that nothing can be decided for it.
func TestReviewComparesAPlanWithTheVersionBefore(t *testing.T) {
	m := newMappingSetup(t)
	first := reviewOf(t, m.loginSetup)
	if first.Since != 0 || first.Changed != "" || first.ReadOnly != "" || first.Items[1].Since != "" || len(first.Changes) != 0 {
		t.Errorf("the first version: %+v", first)
	}

	// The directory now knows the second user: the next plan proposes that
	// account, and so differs.
	m.directory(
		record("known-1", "known@example.com", "active", "cloud-1"),
		record("found-2", "missing@example.com", "active", "cloud-1"),
		record("amb2", "ambiguous@example.com", "active", "cloud-1"),
		record("amb1", "ambiguous@example.com", "active", "cloud-2"),
		record("unknown-1", "unsure@example.com", "active", ""),
		record("gone-1", "unsure@example.com", "inactive", "cloud-1"),
	)
	m.plan(2)
	second := reviewOf(t, m.loginSetup)
	if second.Title != "Plan v2 • acme.atlassian.net" || second.Since != 1 || second.ReadOnly != "" || second.Reordered != "" ||
		second.Changed != "0 items added, 0 removed, 1 changed • 0 new messages, 0 no longer raised, 0 changed" {
		t.Errorf("the second version: title %q, since v%d, changed %q, read-only %q", second.Title, second.Since, second.Changed, second.ReadOnly)
	}
	for i, it := range second.Items {
		if want := map[int]string{1: "changed"}[i]; it.Since != want {
			t.Errorf("%s: since %q, want %q", it.Key, it.Since, want)
		}
	}
	wantChange := tui.PlanChange{Kind: "changed", What: "users/P2", Is: "manual", Text: "Active exact match with JSM access on the target site.",
		Details: []string{`Decision: "review_directory_miss", now "map_existing"`, `Account ID: "", now "found-2"`, `Site access: "", now "yes"`, "Also changed: its summary"}}
	if len(second.Changes) != 1 || fmt.Sprintf("%#v", second.Changes[0]) != fmt.Sprintf("%#v", wantChange) {
		t.Errorf("the changes:\ngot  %#v\nwant %#v", second.Changes, wantChange)
	}

	earlier := reviewOf(t, m.loginSetup, "--version", "1")
	if earlier.Title != "Plan v1 • acme.atlassian.net" || earlier.Since != 0 || earlier.ReadOnly != "Plan v1 is not the latest plan version." {
		t.Errorf("the earlier version: title %q, since v%d, read-only %q", earlier.Title, earlier.Since, earlier.ReadOnly)
	}

}

// The plan's users are part of what the review shows, each item with the
// user it is decided with. Their decisions can be saved for the plan apply
// would run next, and for no other.
func TestReviewShowsTheUsersOfThePlan(t *testing.T) {
	m := newMappingSetup(t)
	got := reviewOf(t, m.loginSetup)
	if got.Users == nil || len(got.Users.Users) != 4 || got.Users.Title != "Review user mappings: plan v1" || got.SaveUsers == nil || got.OpenUsers {
		t.Fatalf("the users of the latest plan: %+v, save %v", got.Users, got.SaveUsers != nil)
	}
	for i, it := range got.Items {
		if it.User != i+1 || got.Users.Users[i].Saved != (tui.ReviewChoice{}) {
			t.Errorf("%s is decided with user %d, saved %+v", it.Key, it.User, got.Users.Users[i].Saved)
		}
	}
	// The users are as plan review-mappings has them.
	m.reviewWith("q")
	if !slices.EqualFunc(m.seen[0], got.Users.Users, func(a, b tui.ReviewUser) bool { return fmt.Sprintf("%+v", a) == fmt.Sprintf("%+v", b) }) {
		t.Errorf("the users differ from those of plan review-mappings:\n%+v\n%+v", got.Users.Users, m.seen[0])
	}

	// An earlier version shows its users and takes no decision.
	m.directory(record("known-1", "known@example.com", "active", "cloud-1"))
	m.plan(2)
	if old := reviewOf(t, m.loginSetup, "--version", "1"); old.Users == nil || len(old.Users.Users) != 4 || old.SaveUsers != nil || old.ReadOnly == "" {
		t.Errorf("an earlier version: %d users, save %v, read-only %q", len(old.Users.Users), old.SaveUsers != nil, old.ReadOnly)
	}
}

// reviewWith runs review in a terminal with the operator's keys, on the
// real screen.
func (m *mappingSetup) reviewPlanWith(keys string) result {
	m.t.Helper()
	m.terminal, m.keys = true, []string{keys}
	r := m.run("review")
	if len(m.keys) != 0 {
		m.t.Fatalf("the review did not open: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	return r
}

// The user mappings are decided and saved on the review's screen, in its
// last section. The command says what was recorded once the screen is
// gone, and the next review opens with the saved decisions.
func TestReviewSavesTheUserMappingsFromItsScreen(t *testing.T) {
	m := newMappingSetup(t)
	// The users are the fifth section. The second user is skipped, and the
	// rest stay as proposed.
	r := m.reviewPlanWith("5" + keyDown + keyLeft + "p" + keyEnter)
	if r.code != ExitOK || !strings.Contains(r.stdout, `Recorded 4 mapping decisions for plan v1, approved by "admin-account". See `) ||
		strings.Contains(r.stdout, "Left the review") {
		t.Fatalf("exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	noLeaks(t, m.dir, r)
	// The check of who approves runs while the screen is up, and draws
	// nothing on it: what the command writes meanwhile waits for its end.
	enter, leave := strings.Index(r.stdout, enterFullScreen), strings.LastIndex(r.stdout, leaveFullScreen)
	if enter < 0 || leave < enter || strings.Contains(r.stdout[enter:leave], "pre-flight") || strings.Contains(r.stdout[enter:leave], "Recorded 4 mapping decisions for plan v1, approved by \"admin-account\". See ") {
		t.Errorf("the command wrote on the screen while it was up:\n%q", r.stdout)
	}
	a, _ := m.receipt("v1")
	want := []review.MappingDecision{decided("P1", "accept", "known-1"), decided("P2", "skip", ""), decided("P3", "defer", ""), decided("P4", "defer", "")}
	if a.ApprovedBy != "admin-account" || !slices.Equal(a.Decisions, want) {
		t.Errorf("the receipt: %+v", a)
	}
	// With the mappings saved, the next step is apply.
	if !strings.Contains(r.stdout, "run 'jsm-ops-migrator apply' to apply plan v1") {
		t.Errorf("the next step after the review:\n%s", r.stdout)
	}

	// Saved twice on one screen, the receipt is the last one, with the
	// first in its history.
	r = m.reviewPlanWith("5p" + keyEnter + keyRight + "p" + keyEnter)
	a, _ = m.receipt("v1")
	if r.code != ExitOK || len(a.History) != 1 || a.Decisions[0] != decided("P1", "defer", "") || !strings.Contains(r.stdout, "This receipt retains 1 previous approval(s) for this version.") {
		t.Errorf("saved twice: exit %d, receipt %+v\n%s", r.code, a, r.stdout)
	}
	opened := m.seen[len(m.seen)-1]
	if got := savedChoices(opened); !slices.Equal(got, []tui.ReviewChoice{{Decision: tui.Accept, Account: "known-1"}, {Decision: tui.Skip}, {Decision: tui.Defer}, {Decision: tui.Defer}}) {
		t.Errorf("the second review opened with %+v", got)
	}

	// Looking alone saves nothing and says nothing of a save.
	before, _ := m.receipt("v1")
	r = m.reviewPlanWith("5" + keyDown + "2")
	if after, _ := m.receipt("v1"); r.code != ExitOK || strings.Contains(r.stdout, "Recorded") || strings.Contains(r.stdout, "Left the review") || !after.ApprovedAt.Equal(before.ApprovedAt) {
		t.Errorf("a review that saved nothing: exit %d\n%s", r.code, r.stdout)
	}
}

// Anyone can read a plan. Who approves is checked when something is saved:
// an account that is no active organization admin is told so, on the
// screen and by the command, and nothing is recorded.
func TestReviewChecksWhoApprovesWhenItSaves(t *testing.T) {
	m := newMappingSetup(t)
	m.apis.ActiveOrgAdmin = false
	r := m.reviewPlanWith("5p" + keyEnter)
	if r.code != ExitError || !strings.Contains(r.stderr, "requires an active account with the organization admin role") || len(m.seen) != 1 {
		t.Fatalf("exit %d, reviews %d, %s", r.code, len(m.seen), r.stderr)
	}
	if _, err := os.Stat(m.artifact("plans", "v1", "mapping-approval.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a receipt was written for an account that cannot approve: %v", err)
	}
	// Leaving without a save is no error for that account.
	if r := m.reviewPlanWith("5" + keyDown); r.code != ExitOK || r.stderr != "" {
		t.Errorf("a review that saved nothing: exit %d, %s", r.code, r.stderr)
	}
	// plan review-mappings is for deciding, so it says so before it opens.
	m.terminal = true
	if r := m.run("plan", "review-mappings"); r.code != ExitError || len(m.seen) != 2 {
		t.Errorf("plan review-mappings: exit %d, reviews %d", r.code, len(m.seen))
	}
}

// A plan with a blocker is shown too: its blockers are what stands before
// apply, and they are not a reason to decide nothing else.
func TestReviewShowsAPlanWithABlocker(t *testing.T) {
	s := newLoginSetup(t)
	s.steps = []engine.Step{&teamStep{jsmReadErr: fmt.Errorf("GET /v1/teams: 403: %w", httperr.ErrForbidden)}}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	s.run("login", "--site", "acme", "--org-id", "org-1")
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != messages.ExitBlocked {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	got := reviewOf(t, s)
	want := []tui.PlanMessage{
		{Class: tui.BlockerMessage, ID: "teams_jsm_read", Code: "teams_jsm_read",
			Text: "The JSM read of teams is incomplete: GET /v1/teams: 403: the credential is not allowed to make this call. Fix the cause, then run plan again.",
			Todo: "Fix this, then plan again: apply runs no plan with a blocker."},
		{Class: tui.WarningMessage, ID: "teams/PT1/member_dropped", Code: "member_dropped", About: "teams/PT1", Text: "Casey is not migrated.",
			Todo: "Apply runs only after this warning is accepted, with a reason."},
	}
	if got.ReadOnly != "" || got.Users != nil || fmt.Sprintf("%#v", got.Messages) != fmt.Sprintf("%#v", want) {
		t.Errorf("read-only %q, users %v, messages\ngot  %#v\nwant %#v", got.ReadOnly, got.Users, got.Messages, want)
	}
}

// The review needs a plan to show and a terminal to show it on, and says
// which is missing.
func TestReviewSaysWhatItCannotShow(t *testing.T) {
	s, _ := planned(t)
	shown := shownPlans(s)
	s.terminal = true
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"review", "--version", "9"}, messages.ExitValidationFailed, "There is no plan v9 in this workspace"},
		{[]string{"review", "--version", "0"}, ExitUsage, "--version must be a positive plan version"},
		{[]string{"review", "--output", "json"}, ExitError, "The review needs a terminal and text output\nWithout them, read the review files under "},
		{[]string{"review", "--non-interactive"}, ExitError, "The review needs a terminal and text output"},
	} {
		if r := s.run(c.args...); r.code != c.code || !strings.Contains(r.stderr, c.want) || len(*shown) != 0 {
			t.Errorf("%v: exit %d, %d reviews opened, stderr %q", c.args, r.code, len(*shown), r.stderr)
		}
	}
	s.terminal = false
	if r := s.run("review"); r.code != ExitError || !strings.Contains(r.stderr, "The review needs a terminal and text output") || len(*shown) != 0 {
		t.Errorf("without a terminal: exit %d, stderr %q", r.code, r.stderr)
	}

	// A workspace nobody planned in has nothing to review yet.
	fresh := newLoginSetup(t)
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	fresh.run("login", "--site", "acme", "--org-id", "org-1")
	shown = shownPlans(fresh)
	fresh.terminal = true
	if r := fresh.run("review"); r.code != ExitError || !strings.Contains(tui.Unstyled(r.stderr), "There is no plan to review yet\n  Run 'jsm-ops-migrator plan' first") || len(*shown) != 0 {
		t.Errorf("no plan: exit %d, stderr %q", r.code, r.stderr)
	}
}

// onScreen stands the real review screen in for the operator of s, with
// these keys typed and then q, which waits for a save under way.
func onScreen(s *loginSetup, keys string) {
	s.reviewPlan = func(ctx context.Context, _ io.Reader, out io.Writer, color bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return tui.ReviewPlan(ctx, strings.NewReader(keys+"q"), out, color, r)
	}
}

// A warning is accepted on the review's screen, with a reason typed there.
// The reason is saved in the plan's acceptance file, which apply reads, so
// apply does not ask for it again and records it with the confirmation.
func TestReviewAcceptsAWarningAndApplyDoesNotAskAgain(t *testing.T) {
	s, step := planned(t)
	before := reviewOf(t, s)
	if len(before.Messages) != 1 || before.Messages[0].Reason != "" || before.Accept == nil {
		t.Fatalf("before: %+v, accept %v", before.Messages, before.Accept != nil)
	}

	// The messages are the third section: a on the warning, the reason,
	// Enter.
	s.terminal = true
	onScreen(s, "3aCasey left the company"+keyEnter)
	r := s.run("review")
	file := s.artifact("plans", "v1", review.AcceptanceTemplateFile)
	if r.code != ExitOK || !strings.Contains(r.stdout, "Accepted 1 warning of plan v1: apply reads the reasons from "+displayPath(file)+".") {
		t.Fatalf("exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	noLeaks(t, s.dir, r)
	data, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(data), "  - id: \"teams/PT1/member_dropped\"\n    reason: \"Casey left the company\"\n") {
		t.Fatalf("the acceptance file: %v\n%s", err, data)
	}
	if after := reviewOf(t, s); after.Messages[0].Reason != "Casey left the company" {
		t.Errorf("the next review opened with the reason %q", after.Messages[0].Reason)
	}

	// Apply finds the reason, so the one thing it asks is whether to apply.
	s.choices = []string{"yes"}
	r = s.run("apply", "--jsm-plan", "premium")
	if r.code != ExitOK || len(step.calls) != 2 || slices.ContainsFunc(s.asked, func(q string) bool { return strings.Contains(q, "Accept the") }) {
		t.Fatalf("apply: exit %d, calls %v, asked %q, %s", r.code, step.calls, s.asked, r.stderr)
	}
	conf, err := os.ReadFile(s.artifact("plans", "v1", review.ConfirmationFile))
	if err != nil || !strings.Contains(string(conf), "Reason: Casey left the company") {
		t.Errorf("confirmation.md: %v\n%s", err, conf)
	}
}

// A reason is cleaned before it is saved, of this workspace's credentials
// too: the acceptance file is read by whoever reviews the plan. What is
// left has to be a reason, and the warning has to be one the plan raises.
func TestAReasonSavedFromTheReviewNeverKeepsACredential(t *testing.T) {
	s, _ := planned(t)
	token := "atl-canary-0123456789" // the Atlassian API token planned() sets
	s.terminal = true
	var saved []string
	var errs []error
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		for _, c := range [][2]string{
			{"teams/PT1/member_dropped", "approved with " + token + "\nby the owner"},
			{"teams/PT1/member_dropped", " \t "},
			{"teams/PT2/member_dropped", "known"},
		} {
			reasons, err := r.Accept(ctx, c[0], c[1])
			saved, errs = append(saved, reasons[c[0]]), append(errs, err)
		}
		return tui.PlanOutcome{}, nil
	}
	r := s.run("review")
	// The last save is the one that counts for how the command ends.
	if r.code != ExitError || !strings.Contains(r.stderr, `Plan v1 raises no warning "teams/PT2/member_dropped"`) {
		t.Errorf("exit %d, %s", r.code, r.stderr)
	}
	if saved[0] != "approved with [redacted] by the owner" || errs[0] != nil || errs[1] == nil || !strings.Contains(errs[1].Error(), "that is no reason") {
		t.Errorf("saved %q, errors %v", saved, errs)
	}
	data, err := os.ReadFile(s.artifact("plans", "v1", review.AcceptanceTemplateFile))
	if err != nil || strings.Contains(string(data), token) || !strings.Contains(string(data), `reason: "approved with [redacted] by the owner"`) {
		t.Errorf("the acceptance file: %v\n%s", err, data)
	}
	noLeaks(t, s.dir, r)
}

// A reason is taken only for the plan apply would run next. A plan with a
// blocker and an earlier version show their warnings and take none, and a
// file that was filled in by hand is what the review opens with.
func TestReviewTakesReasonsOnlyForThePlanApplyWouldRun(t *testing.T) {
	s := newLoginSetup(t)
	s.steps = []engine.Step{&teamStep{jsmReadErr: fmt.Errorf("GET /v1/teams: 403: %w", httperr.ErrForbidden)}}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	s.run("login", "--site", "acme", "--org-id", "org-1")
	s.run("plan", "--jsm-plan", "premium")
	if blocked := reviewOf(t, s); blocked.Accept != nil || blocked.ReadOnly != "" {
		t.Errorf("a plan with a blocker: accept %v, read-only %q", blocked.Accept != nil, blocked.ReadOnly)
	}

	// The read works now: the next plan has no blocker and takes reasons.
	s.steps = []engine.Step{&teamStep{}}
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	// The operator filled the plan's own file in by hand, as before.
	filled, err := os.ReadFile(s.acceptanceFileFor(2, "reviewed by hand"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.artifact("plans", "v2", review.AcceptanceTemplateFile), filled, 0o600); err != nil {
		t.Fatal(err)
	}
	latest := reviewOf(t, s)
	if latest.Accept == nil || len(latest.Messages) != 1 || latest.Messages[0].Reason != "reviewed by hand" {
		t.Errorf("the latest plan: accept %v, messages %+v", latest.Accept != nil, latest.Messages)
	}
	if old := reviewOf(t, s, "--version", "1"); old.Accept != nil || old.ReadOnly == "" || old.Messages[1].Reason != "" {
		t.Errorf("an earlier version: accept %v, read-only %q, messages %+v", old.Accept != nil, old.ReadOnly, old.Messages)
	}
}

// A save that worked never makes up for one of another kind that did not:
// the users that were not saved are still the command's error after a
// warning was accepted. Of the same kind, the last save is the last word.
func TestAnAcceptedWarningDoesNotHideUsersThatWereNotSaved(t *testing.T) {
	s, _ := planned(t)
	s.terminal = true
	var errs []error
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		_, bad := r.Accept(ctx, "teams/PT1/member_dropped", " ")
		_, good := r.Accept(ctx, "teams/PT1/member_dropped", "known")
		errs = append(errs, bad, good)
		return tui.PlanOutcome{}, nil
	}
	if r := s.run("review"); r.code != ExitOK || errs[0] == nil || errs[1] != nil {
		t.Errorf("a reason refused, then one saved: exit %d, errors %v, %s", r.code, errs, r.stderr)
	}

	// A plan with users to decide and a warning to accept: the site has no
	// seat left for the invitation the plan proposes.
	m := newMappingSetup(t)
	m.site.Answer(http.MethodGet, "/ex/jira/cloud-1"+m.site.JiraPath("/applicationrole/jira-servicedesk"), http.StatusOK,
		map[string]any{"key": "jira-servicedesk", "remainingSeats": 0, "hasUnlimitedSeats": false})
	m.steps = []engine.Step{users.Step{
		PD: m.account.Client(), Admin: admin.New(m.site.Client()), Jira: jira.Gateway(m.site.Client(), "cloud-1"),
		OrgID: "org-1", CloudID: "cloud-1", Provisioning: "non-scim",
	}}
	m.terminal = false
	if r := m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "1 warning") {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	// The account cannot approve, so the users are not saved. The warning
	// is accepted after that, which needs no approver.
	m.apis.ActiveOrgAdmin = false
	m.terminal = true
	var notSaved, notAccepted error
	m.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		choices := make([]tui.ReviewChoice, len(r.Users.Users))
		for i := range choices {
			choices[i] = tui.ReviewChoice{Decision: tui.Defer}
		}
		_, notSaved = r.SaveUsers(ctx, choices)
		for _, msg := range r.Messages {
			if msg.Class == tui.WarningMessage {
				_, notAccepted = r.Accept(ctx, msg.ID, "seats are bought first")
			}
		}
		return tui.PlanOutcome{}, nil
	}
	r := m.run("review")
	if notSaved == nil || notAccepted != nil {
		t.Fatalf("the users: %v, the warning: %v", notSaved, notAccepted)
	}
	if r.code != ExitError || !strings.Contains(r.stderr, "Approval requires an active account with the organization admin role") ||
		!strings.Contains(r.stdout, "Accepted 1 warning of plan v2") {
		t.Errorf("exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
}

// A contact plan that writes is a plan apply would run next. The review
// takes the reason for its warning, which needs the contact step to tell
// that this build can run the plan, and apply does not ask for it again.
func TestAContactPlansWarningIsAcceptedInTheReview(t *testing.T) {
	s, _ := planned(t)
	step := &contactStep{teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
	s.contacts = step
	if r := s.run("plan", "--contacts", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "Plan v2: 1 call") {
		t.Fatalf("the contact plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	s.terminal = true
	var shown tui.PlanReview
	var accepted map[string]string
	var failed error
	s.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		shown = r
		if r.Accept != nil && len(r.Messages) == 1 {
			accepted, failed = r.Accept(ctx, r.Messages[0].ID, "the rule is checked after the run")
		}
		return tui.PlanOutcome{}, nil
	}
	if r := s.run("review"); r.code != ExitOK || shown.Preview || shown.ReadOnly != "" || failed != nil || len(accepted) != 1 {
		t.Fatalf("exit %d, preview %v, read-only %q, accepted %q, %v, %s", r.code, shown.Preview, shown.ReadOnly, accepted, failed, r.stderr)
	}
	if shown.Since != 0 || shown.Users != nil {
		t.Errorf("compared with v%d, users %v: a first contact plan has neither", shown.Since, shown.Users != nil)
	}
	s.asked, s.choices = nil, []string{"yes"}
	r := s.run("apply", "--jsm-plan", "premium")
	if r.code != ExitOK || !slices.Equal(step.calls, []string{"contacts/C1"}) {
		t.Fatalf("apply: exit %d, calls %v, %s\n%s", r.code, step.calls, r.stderr, r.stdout)
	}
	for _, heading := range s.asked {
		if strings.Contains(heading, "warning") {
			t.Errorf("apply asked for a reason the review took: %q", heading)
		}
	}
}
