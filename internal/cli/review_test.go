package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// shownPlans stands in for the operator at the plan review of s: it leaves
// at once, and the returned list fills with what each review was opened
// with.
func shownPlans(s *loginSetup) *[]tui.PlanReview {
	shown := &[]tui.PlanReview{}
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) error {
		*shown = append(*shown, r)
		return nil
	}
	return shown
}

// reviewOf runs review with args in a terminal and returns what the screen
// was opened with.
func reviewOf(t *testing.T, s *loginSetup, args ...string) tui.PlanReview {
	t.Helper()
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
	s, _ := planned(t)
	got := reviewOf(t, s)
	want := tui.PlanReview{
		Title:  "Plan v1 • acme.atlassian.net",
		Made:   "Made 27 Oct 2026 09:00 UTC from the PagerDuty read of 09:00 (complete) and the JSM read of 09:00 (complete).",
		Apply:  "jsm-ops-migrator apply --version 1",
		Counts: [][]string{{"Step", "create", "update", "map", "skip", "manual", "verify"}, {"teams", "2", "0", "0", "0", "0", "0"}},
		Items: []tui.PlanItem{
			{Key: "teams/PT1", Action: "create", Summary: "Create Platform", Calls: true, Details: []string{"Warning member_dropped: Casey is not migrated."}},
			{Key: "teams/PT2", Action: "create", Summary: "Create Payments", Calls: true},
		},
		Messages: []tui.PlanMessage{{
			Class: tui.WarningMessage, ID: "teams/PT1/member_dropped", Code: "member_dropped", About: "teams/PT1", Text: "Casey is not migrated.",
			Todo: "Apply runs only after this warning is accepted, with a reason.",
		}},
	}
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
	if first.Since != 0 || first.Changed != "" || first.ReadOnly != "" || first.Items[1].Since != "" || len(first.Changes) != 0 ||
		first.Mappings == nil || *first.Mappings != (tui.Line{Text: "User mappings: not saved yet, 3 need review", Tone: tui.Note}) {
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
	if second.Mappings.Text != "User mappings: not saved yet, 2 need review" {
		t.Errorf("the user mappings: %+v", second.Mappings)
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

	// Saved decisions are counted where the review of them was asked for.
	m.reviewWith("p" + keyEnter)
	if saved := reviewOf(t, m.loginSetup); *saved.Mappings != (tui.Line{Text: "User mappings saved: 2 accept, 2 defer, 0 skip", Tone: tui.Good}) {
		t.Errorf("after the mappings were saved: %+v", saved.Mappings)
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
	if got.ReadOnly != "" || got.Mappings != nil || fmt.Sprintf("%#v", got.Messages) != fmt.Sprintf("%#v", want) {
		t.Errorf("read-only %q, mappings %v, messages\ngot  %#v\nwant %#v", got.ReadOnly, got.Mappings, got.Messages, want)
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
