package cli

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/admin"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/jira"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/users"
)

// inState runs one statement on the workspace's state.db, as a test sets
// up what an earlier binary or another build's read would have left.
func inState(t *testing.T, s *loginSetup, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(s.dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(context.Background(), statement); err != nil {
		t.Fatal(err)
	}
}

// schemaOf is the schema version state.db is at.
func schemaOf(t *testing.T, s *loginSetup) int {
	t.Helper()
	ws, err := store.OpenWorkspace(s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenReadOnly(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version int
	if err := db.QueryRowContext(context.Background(), `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

// contactStep stands in for the step plan --contacts plans with: one
// contact to create, with a warning to accept before apply.
type contactStep struct{ teamStep }

func (s *contactStep) Name() string { return "contacts" }

func (s *contactStep) Plan(context.Context, engine.PlanInput) (engine.Planned, error) {
	pd := review.Ref{Type: "contact_method", ID: "C1"}
	return engine.Planned{
		Items: []review.Item{{Key: "contacts/C1", Action: review.Create, Summary: "Create the email contact", PagerDuty: &pd}},
		Messages: []messages.Message{{
			Class: messages.Warning, Code: "default_contact_step", Item: "contacts/C1",
			Text: "JSM may add a notification step to the default rule when the contact is created.",
		}},
	}, nil
}

// Apply by itself takes the plan that was shown last. After plan
// --contacts that is the contact plan, while the migration plan is still
// the one to apply in its own history: its review names its version in the
// command, on the screen and once the screen is gone, and the hint about
// the other plan is left out.
func TestReviewNamesTheVersionToApply(t *testing.T) {
	s, _ := planned(t)
	s.contacts = &contactStep{teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
	if r := s.run("plan", "--contacts", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "Plan v2: 1 call") {
		t.Fatalf("the contact plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	shown := shownPlans(s)
	s.terminal = true
	r := s.run("review", "--version", "1")
	if r.code != ExitOK || len(*shown) != 1 {
		t.Fatalf("exit %d, %d reviews, %s", r.code, len(*shown), r.stderr)
	}
	if first := (*shown)[0]; first.ReadOnly != "" {
		t.Errorf("the migration plan: read-only %q", first.ReadOnly)
	}
	out := strings.Join(strings.Fields(tui.Unstyled(r.stdout)), " ")
	if !strings.Contains(out, "Apply by itself takes plan v2, which was shown last. To apply plan v1, run 'jsm-ops-migrator apply --version 1'.") ||
		strings.Contains(out, "Next:") {
		t.Errorf("after the review of v1:\n%s", r.stdout)
	}

	// The plan shown last needs no such line, and keeps its hint.
	r = s.run("review")
	if last := (*shown)[1]; r.code != ExitOK || last.ReadOnly != "" {
		t.Errorf("exit %d, the contact plan: read-only %q", r.code, last.ReadOnly)
	}
	if out := tui.Unstyled(r.stdout); strings.Contains(out, "Apply by itself") || !strings.Contains(out, "Next:") {
		t.Errorf("after the review of the plan shown last:\n%s", r.stdout)
	}
}

// Review changes nothing, the schema of state.db included: a workspace an
// earlier binary wrote last stays one that binary can open. The command
// says which one upgrades it.
func TestReviewDoesNotUpgradeTheWorkspace(t *testing.T) {
	s, _ := planned(t)
	// As the binary before the latest migration left it.
	inState(t, s, `DELETE FROM schema_migrations WHERE version = (SELECT max(version) FROM schema_migrations)`)
	earlier := schemaOf(t, s)
	shown := shownPlans(s)
	s.terminal = true
	r := s.run("review")
	stderr := tui.Unstyled(r.stderr)
	if r.code != ExitError || len(*shown) != 0 || !strings.Contains(stderr, "Review does not upgrade a workspace") ||
		!strings.Contains(stderr, "Run 'jsm-ops-migrator plan', which upgrades it") || !strings.Contains(stderr, "is not upgraded yet") {
		t.Errorf("exit %d, %d reviews, stderr %q", r.code, len(*shown), r.stderr)
	}
	if now := schemaOf(t, s); now != earlier {
		t.Errorf("state.db went from schema %d to %d", earlier, now)
	}
}

// The plan says which site it was made for: the cloudId of its JSM read.
// The site this run is set to says nothing of it, and the hostname is
// shown only while config.yaml has it saved with that cloudId.
func TestReviewNamesTheSiteThePlanWasMadeFor(t *testing.T) {
	s, _ := planned(t)
	if got := reviewOf(t, s, "--site", "other").Title; got != "Plan v1 • acme.atlassian.net" {
		t.Errorf("with another site given for this run: %q", got)
	}
	// A later login saved another site.
	ws, err := store.OpenWorkspace(s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := LoadConfigFile(ws)
	if err != nil {
		t.Fatal(err)
	}
	saved.Site, saved.CloudID = "other.atlassian.net", "cloud-9"
	if err := SaveConfig(ws, saved); err != nil {
		t.Fatal(err)
	}
	if got := reviewOf(t, s).Title; got != "Plan v1 • JSM cloudId cloud-1" {
		t.Errorf("with another site saved since: %q", got)
	}
}

// Apply refuses a plan whose JSM read other steps or read formats made,
// once it has built its steps. The review says so without them, as the
// menu's status does, and offers no apply for it.
func TestReviewSaysWhenThisBuildCannotRunThePlan(t *testing.T) {
	s, _ := planned(t)
	if got := reviewOf(t, s); got.ReadOnly != "" {
		t.Fatalf("the steps' own plan: %q", got.ReadOnly)
	}
	inState(t, s, `UPDATE snapshot_reads SET readers = 'teams@9'`)
	if got := reviewOf(t, s).ReadOnly; got != "Plan v1 uses a JSM snapshot from different steps or read formats; run plan again." {
		t.Errorf("a read in another format: %q", got)
	}
}

// The user mappings saved for a plan decide which of its calls apply
// makes: none for a user they defer or skip. The review marks the calls
// that wait for a user and gives the screen what is saved for each, so it
// counts the items as apply will take them, also after a save made there.
func TestReviewLeavesOutTheCallsOfUsersThatWereNotAccepted(t *testing.T) {
	m := newMappingSetup(t)
	// The admin invites: the plan proposes calls that wait for a decision.
	m.site.Answer(http.MethodGet, "/ex/jira/cloud-1"+m.site.JiraPath("/applicationrole/jira-servicedesk"), http.StatusOK,
		map[string]any{"key": "jira-servicedesk", "remainingSeats": 5, "hasUnlimitedSeats": false})
	m.steps = []engine.Step{users.Step{
		PD: m.account.Client(), Admin: admin.New(m.site.Client()), Jira: jira.Gateway(m.site.Client(), "cloud-1"),
		OrgID: "org-1", CloudID: "cloud-1", Provisioning: "non-scim",
	}}
	m.terminal = false
	if r := m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	// What waits for a user's decision, before any is saved.
	first := reviewOf(t, m.loginSetup)
	var waiting []string
	for _, it := range first.Items {
		if !it.Waits {
			continue
		}
		waiting = append(waiting, it.Key)
		if !it.Calls || it.User < 1 || it.User > len(first.Users.Users) || first.Users.Users[it.User-1].Saved.Decision != "" {
			t.Errorf("%s before anything is saved: %+v", it.Key, it)
		}
	}
	if !slices.Equal(waiting, []string{"users/P1", "users/access/P2", "users/P2"}) {
		t.Fatalf("the calls that wait for a user's decision: %q", waiting)
	}

	// The decisions are saved from the screen, and the review opened again
	// has them as what is saved for each user.
	decide := func(decision func(tui.ReviewUser) tui.ReviewChoice) tui.PlanReview {
		t.Helper()
		var failed error
		m.terminal = true
		m.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
			choices := make([]tui.ReviewChoice, len(r.Users.Users))
			for i, u := range r.Users.Users {
				choices[i] = decision(u)
			}
			_, failed = r.SaveUsers(ctx, choices)
			return tui.PlanOutcome{}, nil
		}
		if r := m.run("review"); r.code != ExitOK || failed != nil {
			t.Fatalf("saving the decisions: exit %d, %v, %s\n%s", r.code, failed, r.stderr, r.stdout)
		}
		return reviewOf(t, m.loginSetup)
	}
	deferred := decide(func(tui.ReviewUser) tui.ReviewChoice { return tui.ReviewChoice{Decision: tui.Defer} })
	for _, it := range deferred.Items {
		if it.Waits && deferred.Users.Users[it.User-1].Saved.Decision != tui.Defer {
			t.Errorf("%s after every user was deferred: its user is saved as %+v", it.Key, deferred.Users.Users[it.User-1].Saved)
		}
	}
	accepted := decide(func(u tui.ReviewUser) tui.ReviewChoice {
		if u.Acceptable {
			return tui.ReviewChoice{Decision: tui.Accept, Account: u.AccountID}
		}
		return tui.ReviewChoice{Decision: tui.Defer}
	})
	running := 0
	for _, it := range accepted.Items {
		if it.Waits && accepted.Users.Users[it.User-1].Saved.Decision == tui.Accept {
			running++
		}
	}
	if running == 0 {
		t.Error("no call runs after its user was accepted")
	}
}

// Nothing reviews the user mappings of a plan made before mapping.csv had
// a place for the decisions: neither the review nor plan review-mappings
// saves them, and apply waits for them. The review says that a new plan is
// needed, as the menu does. Mappings that were saved for such a plan are
// the ones apply runs it with: it stays a plan to apply, and its user
// mappings stay as they are.
func TestReviewSendsAPlanWithAnOlderMappingExportToPlan(t *testing.T) {
	const fixed = "The user mappings of this plan cannot be changed: an earlier version of jsm-ops-migrator made it. Plan again to decide them for a new one."
	saved := func(r tui.PlanReview) string {
		of := map[string]int{}
		for _, u := range r.Users.Users {
			of[u.Saved.Decision]++
		}
		return fmt.Sprintf("%d accept, %d defer, %d skip, %d undecided", of[tui.Accept], of[tui.Defer], of[tui.Skip], of[""])
	}
	m := newMappingSetup(t)
	if got := reviewOf(t, m.loginSetup); got.ReadOnly != "" || got.UsersReadOnly != "" || got.SaveUsers == nil || saved(got) != "0 accept, 0 defer, 0 skip, 4 undecided" {
		t.Fatalf("a plan of this version: read-only %q, users %q, saved %s", got.ReadOnly, got.UsersReadOnly, saved(got))
	}
	// As an earlier version left the plan.
	inState(t, m.loginSetup, `UPDATE plan_versions SET requires_mapping_review = NULL`)
	got := reviewOf(t, m.loginSetup)
	if got.ReadOnly != "This plan was made by an earlier version of jsm-ops-migrator, and its user mappings cannot be reviewed: run plan again to make a new one." ||
		got.UsersReadOnly != fixed || got.SaveUsers != nil || got.Accept != nil {
		t.Errorf("an older export: read-only %q, users %q, saves %v", got.ReadOnly, got.UsersReadOnly, got.SaveUsers != nil)
	}
	// The command that decides them refuses the plan as well.
	m.terminal = true
	if r := m.run("plan", "review-mappings"); r.code != messages.ExitValidationFailed || !strings.Contains(tui.Unstyled(r.stderr), "Run plan again") {
		t.Errorf("plan review-mappings: exit %d, %s", r.code, r.stderr)
	}

	inState(t, m.loginSetup, `UPDATE plan_versions SET requires_mapping_review = 1`)
	if r := m.reviewWith("p" + keyEnter); r.code != ExitOK {
		t.Fatalf("saving the mappings: exit %d, %s", r.code, r.stderr)
	}
	inState(t, m.loginSetup, `UPDATE plan_versions SET requires_mapping_review = NULL`)
	if got := reviewOf(t, m.loginSetup); got.ReadOnly != "" || got.UsersReadOnly != fixed || got.SaveUsers != nil ||
		saved(got) != "1 accept, 3 defer, 0 skip, 0 undecided" {
		t.Errorf("an older export with saved mappings: read-only %q, users %q, saves %v, saved %s", got.ReadOnly, got.UsersReadOnly, got.SaveUsers != nil, saved(got))
	}
}

// turnedStep plans the teams of teamStep the other way round once it is
// turned.
type turnedStep struct {
	*teamStep
	turned bool
}

func (s *turnedStep) Plan(ctx context.Context, in engine.PlanInput) (engine.Planned, error) {
	p, err := s.teamStep.Plan(ctx, in)
	if s.turned {
		slices.Reverse(p.Items)
	}
	return p, err
}

// A plan that holds what the version before held, in another order, is not
// a plan that did not change. No entry of the changes says so, so the
// review names what is in another order beside them.
func TestReviewSaysWhenOnlyTheOrderChanged(t *testing.T) {
	s := newLoginSetup(t)
	step := &turnedStep{teamStep: &teamStep{}}
	s.steps = []engine.Step{step}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	s.run("login", "--site", "acme", "--org-id", "org-1")
	for _, turned := range []bool{false, true} {
		step.turned = turned
		if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
			t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
		}
	}
	got := reviewOf(t, s)
	if got.Title != "Plan v2 • acme.atlassian.net" || got.Since != 1 || len(got.Changes) != 0 || got.Reordered != "the items" ||
		got.Changed != "0 items added, 0 removed, 0 changed • 0 new messages, 0 no longer raised, 0 changed • the items are in another order" {
		t.Errorf("title %q, since v%d, %d changes, reordered %q, changed %q", got.Title, got.Since, len(got.Changes), got.Reordered, got.Changed)
	}
	if got.Items[0].Key != "teams/PT2" || got.Items[0].Since != "" || got.Items[1].Since != "" {
		t.Errorf("the items: %+v", got.Items)
	}
}

// A contact run has no step that writes escalations, so it does not ask the
// site for its global escalations: a token that is enough for the contact
// calls would fail a check that says nothing about them.
func TestAContactRunDoesNotCheckGlobalEscalations(t *testing.T) {
	s := loggedIn(t, &teamStep{})
	s.contacts = &teamStep{}
	const probe = "api global_escalations cloud-1"
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	if !slices.Contains(s.apis.Calls(), probe) {
		t.Fatalf("a plan of the migration did not check them: %v", s.apis.Calls())
	}
	before := len(s.apis.Calls())
	if r := s.run("plan", "--contacts", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan --contacts: exit %d, %s", r.code, r.stderr)
	}
	if asked := s.apis.Calls()[before:]; slices.Contains(asked, probe) {
		t.Errorf("the contact plan checked them: %v", asked)
	}
}
