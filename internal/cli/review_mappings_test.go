package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/admin"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/jira"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/users"
)

// The keys an admin presses in the review, as a terminal sends them. Esc is
// not among them: in a stream of bytes it would read as the start of the
// key after it.
const (
	keyDown  = "\x1b[B"
	keyLeft  = "\x1b[D"
	keyRight = "\x1b[C"
	keyEnter = "\r"
)

// mappingSetup is a workspace whose plan proposes user mappings: the users
// step reads a fake PagerDuty account and a fake Atlassian directory with
// the real clients, and the review screen is the real one, with the admin's
// keys scripted. plan review-mappings opens it on the users, so the keys of
// a review that starts there are the users' keys.
type mappingSetup struct {
	*loginSetup
	account *pdfake.Fake
	site    *jsmfake.Fake
	// keys are what the admin types in each review, in order, and seen is
	// the users each review was opened with.
	keys []string
	seen [][]tui.ReviewUser
}

const directorySearch = "/v2/orgs/org-1/directories/-/users/search"

func person(id, email string) map[string]any {
	return map[string]any{"id": id, "email": email, "role": "user", "invitation_sent": false}
}

// record is one directory record. access is the site the account has JSM
// on, and empty leaves the directory silent about its access.
func record(account, email, status, access string) map[string]any {
	r := map[string]any{"accountId": account, "email": email, "accountStatus": status, "membershipStatus": "active"}
	if access != "" {
		r["productAccess"] = []any{map[string]string{"id": "ari:cloud:jira-servicedesk::site/" + access}}
	}
	return r
}

func (m *mappingSetup) directory(records ...map[string]any) {
	data := make([]any, len(records))
	for i, r := range records {
		data[i] = r
	}
	m.site.Answer(http.MethodPost, m.site.AdminPath(directorySearch), http.StatusOK, map[string]any{"data": data})
}

// newMappingSetup logs in and plans four users: one with one active
// account, one the directory does not know, one whose email matched two
// accounts that can both be chosen, and one whose two records can neither
// be chosen.
func newMappingSetup(t *testing.T) *mappingSetup {
	t.Helper()
	t.Setenv("ACCESSIBLE", "")
	m := &mappingSetup{loginSetup: newLoginSetup(t)}
	// The org admin the checks find is the account the credentials are of.
	m.apis.AccountID, m.apis.ActiveOrgAdmin = "admin-account", true
	m.account = pdfake.New(t, "pd-canary-0123456789")
	m.account.List("/users", "users", []any{
		person("P1", "known@example.com"), person("P2", "missing@example.com"),
		person("P3", "ambiguous@example.com"), person("P4", "unsure@example.com"),
	})
	m.site = jsmfake.New(t, jsmfake.Account{
		Site: "acme.atlassian.net", CloudID: "cloud-1", OrgID: "org-1",
		Email: "operator@example.com", Token: "atl-canary-0123456789", OrgKey: "org-canary-0123456789",
	})
	m.directory(
		record("known-1", "known@example.com", "active", "cloud-1"),
		record("amb2", "ambiguous@example.com", "active", "cloud-1"),
		record("amb1", "ambiguous@example.com", "active", "cloud-2"),
		record("unknown-1", "unsure@example.com", "active", ""),
		record("gone-1", "unsure@example.com", "inactive", "cloud-1"),
	)
	m.steps = []engine.Step{users.Step{PD: m.account.Client(), Admin: admin.New(m.site.Client()), OrgID: "org-1", CloudID: "cloud-1"}}
	m.reviewPlan = func(ctx context.Context, _ io.Reader, out io.Writer, color bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		var users []tui.ReviewUser
		if r.Users != nil {
			users = r.Users.Users
		}
		m.seen = append(m.seen, users)
		if len(m.keys) == 0 {
			return tui.PlanOutcome{}, errors.New("unexpected review: " + r.Title)
		}
		keys := m.keys[0]
		m.keys = m.keys[1:]
		// The screen stays up after a save, so the admin leaves it once
		// the keys are through: a q typed during a save waits for its end.
		// Where the terminal gets lines only, the questions end by
		// themselves.
		if !tui.LinesOnly() {
			keys += "q"
		}
		// Keys that do not end the review would wait for more forever.
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return tui.ReviewPlan(ctx, strings.NewReader(keys), out, color, r)
	}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	if r := m.run("login", "--site", "acme", "--org-id", "org-1"); r.code != ExitOK {
		t.Fatalf("login: exit %d, %s", r.code, r.stderr)
	}
	m.plan(1)
	return m
}

// plan makes the plan version it is expected to.
func (m *mappingSetup) plan(version int) {
	m.t.Helper()
	m.terminal = false
	r := m.run("plan", "--jsm-plan", "premium")
	if want := "Plan v" + string(rune('0'+version)) + ": 0 calls"; r.code != ExitOK || !strings.Contains(r.stdout, want) {
		m.t.Fatalf("plan: exit %d, want %q, %s\n%s", r.code, want, r.stderr, r.stdout)
	}
	m.terminal = true
}

// reviewWith runs the review in a terminal with the admin's keys.
func (m *mappingSetup) reviewWith(keys string) result {
	m.t.Helper()
	m.terminal, m.keys = true, []string{keys}
	r := m.run("plan", "review-mappings")
	if len(m.keys) != 0 {
		m.t.Fatalf("the review did not open: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	return r
}

// receipt is the saved approval of a plan version, and the file as it is.
func (m *mappingSetup) receipt(version string) (engine.MappingApproval, []byte) {
	m.t.Helper()
	data, err := os.ReadFile(m.artifact("plans", version, "mapping-approval.json"))
	if err != nil {
		m.t.Fatal(err)
	}
	var a engine.MappingApproval
	if err := json.Unmarshal(data, &a); err != nil {
		m.t.Fatal(err)
	}
	return a, data
}

func decided(user, decision, account string) review.MappingDecision {
	return review.MappingDecision{PagerDutyID: user, Decision: decision, AccountID: account}
}

func savedChoices(us []tui.ReviewUser) []tui.ReviewChoice {
	out := make([]tui.ReviewChoice, len(us))
	for i, u := range us {
		out[i] = u.Saved
	}
	return out
}

// The review opens the saved plan with every user, the proposal and the
// reason, and for an ambiguous email the records that matched it. The admin
// keeps the accept one user starts with, skips another, chooses one of two
// candidates, and saves: the receipt names the chosen account.
func TestReviewMappingsChoosesACandidateAndSaves(t *testing.T) {
	m := newMappingSetup(t)
	plan, err := os.ReadFile(m.artifact("plans", "v1", review.PlanFile))
	for _, s := range []string{`"account_id": "amb1"`, `"account_id": "amb2"`, `"decision": "propose_access"`, `"account_id": "unknown-1"`, `"decision": "review_inactive"`} {
		if err != nil || !bytes.Contains(plan, []byte(s)) {
			t.Fatalf("plan.json must keep what tells the candidates apart, misses %s: %v\n%s", s, err, plan)
		}
	}

	// The first user keeps the accept it starts with. The second is turned
	// to skip. Turning the third to accept opens its two candidates, and
	// the second is chosen. Neither of the fourth's can be chosen, so it
	// stays on the defer it starts with.
	r := m.reviewWith(keyDown + keyRight + keyDown + keyLeft + keyDown + keyEnter + keyDown + keyEnter + keyEnter + keyLeft + "p" + keyEnter)
	if r.code != ExitOK || !strings.Contains(r.stdout, `Recorded 4 mapping decisions for plan v1, approved by "admin-account".`) {
		t.Fatalf("exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	// With the mappings reviewed, the next step is apply.
	if !strings.Contains(tui.Unstyled(r.stdout), "→ Next: run 'jsm-ops-migrator apply' to apply plan v1") {
		t.Errorf("the next step after the review:\n%s", r.stdout)
	}
	noLeaks(t, m.dir, r)

	a, _ := m.receipt("v1")
	want := []review.MappingDecision{decided("P1", "accept", "known-1"), decided("P2", "skip", ""), decided("P3", "accept", "amb2"), decided("P4", "defer", "")}
	if a.PlanVersion != 1 || a.ApprovedBy != "admin-account" || !slices.Equal(a.Decisions, want) || len(a.History) != 0 {
		t.Errorf("the receipt: %+v", a)
	}

	us := m.seen[0]
	if len(us) != 4 || savedChoices(us)[0] != (tui.ReviewChoice{}) {
		t.Fatalf("the review opened with %+v", us)
	}
	for i, wantUser := range []tui.ReviewUser{
		{Email: "known@example.com", Source: "PagerDuty user P1, role user", Proposed: "map_existing",
			Reason: "Active exact match with JSM access on the target site.", Account: "known-1", AccountID: "known-1", Access: "yes", Acceptable: true},
		{Email: "missing@example.com", Source: "PagerDuty user P2, role user", Proposed: "review_directory_miss", Access: "unknown", NeedsReview: true},
		{Email: "ambiguous@example.com", Source: "PagerDuty user P3, role user", Proposed: "review_ambiguous",
			Reason: "Conflicting directory records for this exact email.", Access: "unknown", NeedsReview: true,
			Candidates: []tui.ReviewCandidate{
				{ID: "amb1", Account: "amb1", Facts: "account active, organization membership active, JSM access no"},
				{ID: "amb2", Account: "amb2", Facts: "account active, organization membership active, JSM access yes"},
			}},
		{Email: "unsure@example.com", Source: "PagerDuty user P4, role user", Proposed: "review_ambiguous",
			Reason: "Conflicting directory records for this exact email.", Access: "unknown", NeedsReview: true,
			Candidates: []tui.ReviewCandidate{
				{ID: "gone-1", Account: "gone-1", Facts: "account inactive, organization membership active, JSM access yes",
					Problem: "The directory did not confirm an active account."},
				// The directory said nothing about this account's access.
				{ID: "unknown-1", Account: "unknown-1", Facts: "account active, organization membership active, JSM access unknown",
					Problem: "Active exact match; target-site JSM access is unknown."},
			}},
	} {
		got := us[i]
		if i == 1 {
			// The reason of a miss is long; its start is enough.
			if !strings.HasPrefix(got.Reason, "No user in your Atlassian organization") {
				t.Errorf("user %d: reason %q", i, got.Reason)
			}
			got.Reason = ""
		}
		if got.Email != wantUser.Email || got.Source != wantUser.Source || got.Proposed != wantUser.Proposed || got.Reason != wantUser.Reason ||
			got.Account != wantUser.Account || got.AccountID != wantUser.AccountID || got.Access != wantUser.Access || got.Acceptable != wantUser.Acceptable ||
			got.NeedsReview != wantUser.NeedsReview || !slices.Equal(got.Candidates, wantUser.Candidates) {
			t.Errorf("user %d:\n got  %+v\n want %+v", i, got, wantUser)
		}
	}
}

// Opening the review again shows what was saved. Leaving discards what is
// not saved, and leaving a user unresolved is saved as a deferral, with the
// earlier approval kept in the receipt.
func TestReviewMappingsReopensDefersAndCancels(t *testing.T) {
	m := newMappingSetup(t)
	if r := m.reviewWith(keyDown + keyDown + keyEnter + keyDown + keyEnter + "p" + keyEnter); r.code != ExitOK {
		t.Fatalf("the first review: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	first, firstFile := m.receipt("v1")
	saved := []tui.ReviewChoice{{Decision: tui.Accept, Account: "known-1"}, {Decision: tui.Defer}, {Decision: tui.Accept, Account: "amb2"}, {Decision: tui.Defer}}

	// Reopened, and left with nothing changed.
	r := m.reviewWith("q")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Left the review without saving") {
		t.Fatalf("a review left: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	if got := savedChoices(m.seen[1]); !slices.Equal(got, saved) {
		t.Errorf("the review reopened with %+v, want %+v", got, saved)
	}

	// Canceled: the first user's decision is turned on, then the admin
	// leaves and confirms. The change is gone and the receipt is as it was.
	if r := m.reviewWith(keyRight + "qy"); r.code != ExitOK || !strings.Contains(r.stdout, "Left the review without saving") {
		t.Fatalf("a review canceled: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	m.reviewWith("q")
	if got := savedChoices(m.seen[3]); !slices.Equal(got, saved) {
		t.Errorf("after a canceled review it reopened with %+v, want %+v", got, saved)
	}
	if _, file := m.receipt("v1"); !bytes.Equal(file, firstFile) {
		t.Errorf("a canceled review changed the receipt:\n%s", file)
	}

	// Deferred: the ambiguous user's candidates open on the chosen one, and
	// the admin leaves the user unresolved instead.
	m.wait(time.Minute)
	if r := m.reviewWith(keyDown + keyDown + keyEnter + keyDown + keyEnter + "p" + keyEnter); r.code != ExitOK ||
		!strings.Contains(r.stdout, "This receipt retains 1 previous approval(s) for this version.") {
		t.Fatalf("a review that defers: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	a, file := m.receipt("v1")
	want := []review.MappingDecision{decided("P1", "accept", "known-1"), decided("P2", "defer", ""), decided("P3", "defer", ""), decided("P4", "defer", "")}
	if !slices.Equal(a.Decisions, want) || len(a.History) != 1 || !slices.Equal(a.History[0].Decisions, first.Decisions) || bytes.Contains(file, []byte("amb1")) {
		t.Errorf("the receipt after the deferral: %+v", a)
	}
	m.reviewWith("q")
	if got := savedChoices(m.seen[5]); got[2] != (tui.ReviewChoice{Decision: tui.Defer}) {
		t.Errorf("the deferral reopened as %+v", got[2])
	}
}

// A review is of the plan it was saved for. When an email's candidates or a
// PagerDuty login email change, plan writes a new version, which opens
// without the earlier choices and must be reviewed before apply.
func TestChangedCandidatesOrEmailNeedAFreshReview(t *testing.T) {
	m := newMappingSetup(t)
	if r := m.reviewWith(keyDown + keyDown + keyEnter + keyDown + keyEnter + "p" + keyEnter); r.code != ExitOK {
		t.Fatalf("the first review: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	needsReview := func(version string) {
		t.Helper()
		m.terminal = false
		r := m.run("apply", "--jsm-plan", "premium", "--accept-file", m.artifact("plans", version, review.AcceptanceTemplateFile))
		if r.code != ExitAwaitingInput || !strings.Contains(r.stderr, "needs reviewed user mappings") || !strings.Contains(r.stderr, "Run 'jsm-ops-migrator review --version "+strings.TrimPrefix(version, "v")+"' in a terminal") {
			t.Fatalf("apply of %s before its review: exit %d, %s", version, r.code, r.stderr)
		}
		if _, err := os.Stat(m.artifact("plans", version, "mapping-approval.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s has a receipt before its review: %v", version, err)
		}
	}

	// The chosen account is no longer among the candidates.
	m.directory(
		record("known-1", "known@example.com", "active", "cloud-1"),
		record("amb1", "ambiguous@example.com", "active", "cloud-2"),
		record("amb3", "ambiguous@example.com", "active", "cloud-1"),
		record("unknown-1", "unsure@example.com", "active", ""),
		record("gone-1", "unsure@example.com", "inactive", "cloud-1"),
	)
	m.plan(2)
	needsReview("v2")
	r := m.reviewWith("q")
	if r.code != ExitOK || !slices.Equal(savedChoices(m.seen[1]), make([]tui.ReviewChoice, 4)) {
		t.Fatalf("the review of v2 opened with choices: exit %d, %+v", r.code, savedChoices(m.seen[1]))
	}
	// The review is still the next step, which the admin just left: no
	// hint says so again.
	if strings.Contains(r.stdout, "Next:") {
		t.Errorf("a review left unsaved:\n%s", r.stdout)
	}
	if got := m.seen[1][2].Candidates; len(got) != 2 || got[0].Account != "amb1" || got[1].Account != "amb3" {
		t.Errorf("the candidates of v2: %+v", got)
	}
	if r := m.reviewWith(keyDown + keyDown + keyEnter + keyDown + keyEnter + "p" + keyEnter); r.code != ExitOK {
		t.Fatalf("the review of v2: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	if a, _ := m.receipt("v2"); a.PlanVersion != 2 || a.Decisions[2] != (review.MappingDecision{PagerDutyID: "P3", Decision: "accept", AccountID: "amb3"}) {
		t.Errorf("the receipt of v2: %+v", a)
	}

	// A PagerDuty login email changed.
	m.account.List("/users", "users", []any{
		person("P1", "renamed@example.com"), person("P2", "missing@example.com"),
		person("P3", "ambiguous@example.com"), person("P4", "unsure@example.com"),
	})
	m.plan(3)
	needsReview("v3")
	m.reviewWith("q")
	if got := m.seen[3]; got[0].Email != "renamed@example.com" || got[0].Acceptable || got[0].Account != "" ||
		!slices.Equal(savedChoices(got), make([]tui.ReviewChoice, 4)) {
		t.Errorf("the review of v3 opened with %+v", got)
	}
}

// The review needs a terminal. Without one it says so and names the CSV
// workflow, which stays available and can replace what a review saved.
func TestReviewMappingsNeedsATerminalAndKeepsTheCSV(t *testing.T) {
	m := newMappingSetup(t)
	m.terminal = false
	for _, args := range [][]string{{"plan", "review-mappings"}, {"plan", "review-mappings", "--non-interactive"}} {
		r := m.run(args...)
		if r.code != ExitError || !strings.Contains(r.stderr, "The review needs a terminal and text output") ||
			!strings.Contains(r.stderr, "plan approve-mappings") || len(m.seen) != 0 {
			t.Fatalf("%v: exit %d, %s", args, r.code, r.stderr)
		}
	}
	m.terminal = true
	if r := m.run("plan", "review-mappings", "--output", "json"); r.code != ExitError || len(m.seen) != 0 {
		t.Fatalf("with JSON output: exit %d, %s", r.code, r.stderr)
	}
	if r := m.reviewWith(keyDown + keyDown + keyEnter + keyEnter + "p" + keyEnter); r.code != ExitOK {
		t.Fatalf("the review: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}

	// The CSV of the same plan, with every user deferred.
	export, err := os.ReadFile(m.artifact("plans", "v1", review.MappingFile))
	if err != nil {
		t.Fatal(err)
	}
	reviewed := m.artifact("reviewed.csv")
	edited := strings.NewReplacer("Replace with accept / defer / skip", "defer", "Replace with defer / skip", "defer").Replace(string(export))
	if err := os.WriteFile(reviewed, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	m.terminal = false
	m.wait(time.Minute)
	r := m.run("plan", "approve-mappings", "--version", "1", "--csv", reviewed)
	if r.code != ExitOK || !strings.Contains(r.stdout, "Recorded 4 mapping decisions for plan v1") {
		t.Fatalf("approve-mappings: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	a, _ := m.receipt("v1")
	if len(a.History) != 1 || a.History[0].Decisions[2].AccountID != "amb1" || a.Decisions[2] != (review.MappingDecision{PagerDutyID: "P3", Decision: "defer"}) {
		t.Errorf("the receipt after the CSV: %+v", a)
	}
}

// The menu points at the review while the plan's mappings are not approved,
// with the cursor on it. Review opens the same screen, and its result is
// what the menu shows next, with apply as the step after it. Saved as it
// opened, the review records the decisions it starts with: an accept of the
// account the plan proposes, and a defer for everyone else.
func TestTheMenuOffersTheReview(t *testing.T) {
	m := newMappingSetup(t)
	operator := &scriptedMenu{choices: []string{"review"}}
	m.menu = operator.menu
	// From the menu the review opens on its front page: 5 is the users.
	m.terminal, m.keys = true, []string{"5p" + keyEnter}
	if r := m.run(); r.code != ExitOK || len(operator.shown) != 2 || len(m.keys) != 0 {
		t.Fatalf("exit %d, menu shown %d times, %s", r.code, len(operator.shown), r.stderr)
	}
	before, after := strings.Join(operator.shown[0], "\n"), strings.Join(operator.shown[1], "\n")
	if !strings.Contains(before, "Plan v1 needs mapping approval\n  Choose Review to decide the user mappings") || operator.selected[0] != "review" {
		t.Errorf("before the review, on %q:\n%s", operator.selected[0], before)
	}
	if !strings.Contains(after, "Plan v1 is ready") || !strings.HasSuffix(after, "\n\nReview finished\n  Recorded 4 mapping decisions for plan v1") || operator.selected[1] != "apply" {
		t.Errorf("after the review, on %q:\n%s", operator.selected[1], after)
	}
	want := []review.MappingDecision{decided("P1", "accept", "known-1"), decided("P2", "defer", ""), decided("P3", "defer", ""), decided("P4", "defer", "")}
	if a, _ := m.receipt("v1"); !slices.Equal(a.Decisions, want) {
		t.Errorf("the receipt: %+v", a)
	}
}

// A save that fails is what the menu shows, not a result that was never
// reached. The decisions were recorded before the receipt was written, so
// the menu says that they are and that their receipt is still to write,
// the review opens with them, and saving them again as they are writes the
// receipt.
func TestASaveThatFailsIsShownAndSavingAgainWritesTheReceipt(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder its owner cannot write to")
	}
	m := newMappingSetup(t)
	folder := m.artifact("plans", "v1")
	if err := os.Chmod(folder, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) })
	operator := &scriptedMenu{choices: []string{"review"}}
	m.menu = operator.menu
	m.terminal, m.keys = true, []string{"5p" + keyEnter}
	if r := m.run(); len(operator.shown) != 2 || len(m.keys) != 0 {
		t.Fatalf("exit %d, menu shown %d times, %s", r.code, len(operator.shown), r.stderr)
	}
	after := strings.Join(operator.shown[1], "\n")
	if !strings.Contains(after, "\n\nReview failed\n  Error: Recorded 4 mapping decisions for plan v1, and apply goes by them, but the save did not finish") ||
		!strings.Contains(after, "mapping-approval.json") || !strings.Contains(after, "\n  Save them again to write it\n") {
		t.Errorf("the menu after a save that failed:\n%s", after)
	}
	if _, err := os.Stat(m.artifact("plans", "v1", "mapping-approval.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a receipt was written into a folder that cannot be written to: %v", err)
	}

	if err := os.Chmod(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	m.menu = nil
	r := m.reviewWith("p" + keyEnter)
	if r.code != ExitOK || !strings.Contains(r.stdout, "Recorded 4 mapping decisions for plan v1") {
		t.Fatalf("saved again: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	want := []tui.ReviewChoice{{Decision: tui.Accept, Account: "known-1"}, {Decision: tui.Defer}, {Decision: tui.Defer}, {Decision: tui.Defer}}
	if got := savedChoices(m.seen[1]); !slices.Equal(got, want) {
		t.Errorf("the review opened with %+v, want the decisions recorded before the receipt failed", got)
	}
	if a, _ := m.receipt("v1"); len(a.Decisions) != 4 || a.Decisions[0] != decided("P1", "accept", "known-1") || len(a.History) != 0 {
		t.Errorf("the receipt: %+v", a)
	}
}

// A proposal to invite a login by email names no account. It can be
// accepted all the same, so the review starts it on accept and does not
// count it as one that needs review, and the decision it gives back is an
// accept without an account.
func TestAnInvitationIsAcceptedWithoutAnAccount(t *testing.T) {
	asATerminal(t)
	user := func(id string) *review.Ref { return &review.Ref{Type: "user", ID: id} }
	p := review.Plan{Version: 1, Items: []review.Item{
		{Key: "users/access/P1", Action: review.Create, ApprovalFor: "P1", Summary: "If approved, invite this login by email."},
		{Key: "users/P1", Action: review.Verify, ApprovalFor: "P1", DependsOn: []string{"users/access/P1"}, PagerDuty: user("P1"),
			Summary:     "If approved, invite this login by email for JSM access.",
			UserMapping: &review.UserMapping{Email: "new@example.com", Role: "user", Decision: "propose_invite"}},
		{Key: "users/P2", Action: review.Manual, PagerDuty: user("P2"), Summary: "Have the identity provider provision JSM access.",
			UserMapping: &review.UserMapping{Email: "managed@example.com", Role: "user", Decision: "identity_provider"}},
	}}
	us, ids := reviewUsers(p, nil, "jsm-ops-migrator plan")
	if len(us) != 2 || !slices.Equal(ids, []string{"P1", "P2"}) {
		t.Fatalf("users %+v, ids %v", us, ids)
	}
	if u := us[0]; u.Proposed != "propose_invite" || !u.Acceptable || u.Account != "" || u.AccountID != "" || u.NeedsReview {
		t.Errorf("the invitation: %+v", u)
	}
	if u := us[1]; u.Acceptable || !u.NeedsReview {
		t.Errorf("a user for the identity provider: %+v", u)
	}
	// The screen, saved as it opens: accept for the invitation, defer for
	// the other.
	choices, saved, err := tui.ReviewMappings(t.Context(), strings.NewReader("p"+keyEnter), io.Discard, false, tui.Review{Title: "Review", Users: us})
	if err != nil || !saved || !slices.Equal(choices, []tui.ReviewChoice{{Decision: tui.Accept}, {Decision: tui.Defer}}) {
		t.Fatalf("choices %+v, saved %v, err %v", choices, saved, err)
	}
	decisions := []review.MappingDecision{decided(ids[0], choices[0].Decision, choices[0].Account), decided(ids[1], choices[1].Decision, choices[1].Account)}
	if got, err := review.CheckMappingDecisions(p, decisions); err != nil || !slices.Equal(got, decisions) {
		t.Errorf("the decisions %+v: %v", got, err)
	}
}

// In a plan whose users the identity provider provisions, an account that
// still needs JSM access is not the admin's to accept: not as the only match
// of its email, and not among the candidates of an ambiguous one either. The
// review shows such a candidate with what to do next and does not let it be
// chosen, and a decision that names it all the same is refused.
func TestASCIMPlanLeavesACandidateWithoutAccessToTheIdentityProvider(t *testing.T) {
	m := newMappingSetup(t)
	// The only match of P2 is now the kind of account that is the first
	// candidate of P3: active, with JSM on another site only.
	m.account.List("/users", "users", []any{
		person("P1", "known@example.com"), person("P2", "alone@example.com"),
		person("P3", "ambiguous@example.com"), person("P4", "unsure@example.com"),
	})
	m.directory(
		record("known-1", "known@example.com", "active", "cloud-1"),
		record("alone-1", "alone@example.com", "active", "cloud-2"),
		record("amb2", "ambiguous@example.com", "active", "cloud-1"),
		record("amb1", "ambiguous@example.com", "active", "cloud-2"),
		record("unknown-1", "unsure@example.com", "active", ""),
		record("gone-1", "unsure@example.com", "inactive", "cloud-1"),
	)
	m.steps = []engine.Step{users.Step{PD: m.account.Client(), Admin: admin.New(m.site.Client()), OrgID: "org-1", CloudID: "cloud-1", Provisioning: "scim"}}
	m.terminal = false
	if r := m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "Plan v2: 1 call") {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}

	// The admin opens the candidates of P3, where the cursor starts on the
	// first that can be chosen, and takes that one.
	if r := m.reviewWith(keyDown + keyDown + keyEnter + keyEnter + "p" + keyEnter); r.code != ExitOK {
		t.Fatalf("the review: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	const next = "Have the identity provider provision JSM access, then plan again."
	us := m.seen[0]
	if u := us[1]; u.Proposed != "identity_provider" || u.Reason != next || u.Acceptable || !u.NeedsReview {
		t.Errorf("the only match of an email, without JSM access: %+v", u)
	}
	wantCandidates := []tui.ReviewCandidate{
		{ID: "amb1", Account: "amb1", Facts: "account active, organization membership active, JSM access no", Problem: next},
		{ID: "amb2", Account: "amb2", Facts: "account active, organization membership active, JSM access yes"},
	}
	if !slices.Equal(us[2].Candidates, wantCandidates) {
		t.Errorf("the candidates:\n got  %+v\n want %+v", us[2].Candidates, wantCandidates)
	}
	want := []review.MappingDecision{decided("P1", "accept", "known-1"), decided("P2", "defer", ""), decided("P3", "accept", "amb2"), decided("P4", "defer", "")}
	a, first := m.receipt("v2")
	if !slices.Equal(a.Decisions, want) || bytes.Contains(first, []byte("amb1")) {
		t.Errorf("the receipt: %+v", a.Decisions)
	}

	// A decision is checked against the plan whatever screen it came from.
	m.reviewPlan = func(ctx context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		_, _ = r.SaveUsers(ctx, []tui.ReviewChoice{{Decision: tui.Accept, Account: "known-1"}, {Decision: tui.Defer}, {Decision: tui.Accept, Account: "amb1"}, {Decision: tui.Defer}})
		return tui.PlanOutcome{}, nil
	}
	m.terminal = true
	r := m.run("plan", "review-mappings")
	if r.code != messages.ExitValidationFailed || !strings.Contains(r.stderr, `PagerDuty user "P3" has no such account to accept`) {
		t.Errorf("an accept of the account without access: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	if _, file := m.receipt("v2"); !bytes.Equal(file, first) {
		t.Errorf("the refused decision changed the receipt:\n%s", file)
	}
}

// A plan for an organization that invites directly has calls that wait for
// the admin's approval. The review is told which accepts authorize one, an
// invitation for a login the directory does not know and an access grant
// for an account without JSM on this site, so its preview can count them
// apart from the accounts that are only mapped.
func TestTheReviewIsToldWhatAnAcceptAuthorizes(t *testing.T) {
	m := newMappingSetup(t)
	m.directory(
		record("known-1", "known@example.com", "active", "cloud-1"),
		record("other-1", "ambiguous@example.com", "active", "cloud-2"),
		record("unknown-1", "unsure@example.com", "active", ""),
	)
	m.site.Answer(http.MethodGet, "/ex/jira/cloud-1"+m.site.JiraPath("/applicationrole/jira-servicedesk"), http.StatusOK,
		map[string]any{"key": "jira-servicedesk", "remainingSeats": 5, "hasUnlimitedSeats": false})
	m.steps = []engine.Step{users.Step{
		PD: m.account.Client(), Admin: admin.New(m.site.Client()), Jira: jira.Gateway(m.site.Client(), "cloud-1"),
		OrgID: "org-1", CloudID: "cloud-1", Provisioning: "non-scim",
	}}
	m.terminal = false
	if r := m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "Plan v2: ") {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	// Saved as the review opens: every accept is the one it starts with.
	if r := m.reviewWith("p" + keyEnter); r.code != ExitOK {
		t.Fatalf("exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	us := m.seen[0]
	if len(us) != 4 {
		t.Fatalf("the review opened with %+v", us)
	}
	for i, want := range []struct{ proposed, authorizes string }{
		{"map_existing", ""}, {"propose_invite", "invitation"}, {"propose_access", "access grant"}, {"review_access", ""},
	} {
		if u := us[i]; u.Proposed != want.proposed || u.Authorizes != want.authorizes || u.Acceptable != (i < 3) || u.NeedsReview != (i == 3) {
			t.Errorf("user %d: %+v", i, u)
		}
	}
	a, _ := m.receipt("v2")
	want := []review.MappingDecision{decided("P1", "accept", "known-1"), decided("P2", "accept", ""), decided("P3", "accept", "other-1"), decided("P4", "defer", "")}
	if !slices.Equal(a.Decisions, want) {
		t.Errorf("the receipt: %+v", a.Decisions)
	}
}

// olderRead is the users step of the build before this one: it reads in the
// format before.
type olderRead struct{ users.Step }

func (s olderRead) ReadVersion() int { return s.Step.ReadVersion() - 1 }

// A plan with calls that another build made, from a read in its own format,
// is one this build cannot apply: apply asks for a new plan, and the new
// plan's users need a review of their own. So nobody is asked to review the
// old one. The review refuses it before it checks who approves and before it
// opens, a reviewed CSV is refused the same way, apply says so before it asks
// for a review, and the menu sends the operator to Plan. The new plan's
// review opens.
func TestAPlanToMakeAgainIsRefusedBeforeTheReviewOpens(t *testing.T) {
	m := newMappingSetup(t)
	m.directory(
		record("known-1", "known@example.com", "active", "cloud-1"),
		record("other-1", "ambiguous@example.com", "active", "cloud-2"),
		record("unknown-1", "unsure@example.com", "active", ""),
	)
	m.site.Answer(http.MethodGet, "/ex/jira/cloud-1"+m.site.JiraPath("/applicationrole/jira-servicedesk"), http.StatusOK,
		map[string]any{"key": "jira-servicedesk", "remainingSeats": 5, "hasUnlimitedSeats": false})
	step := users.Step{
		PD: m.account.Client(), Admin: admin.New(m.site.Client()), Jira: jira.Gateway(m.site.Client(), "cloud-1"),
		OrgID: "org-1", CloudID: "cloud-1", Provisioning: "non-scim",
	}
	plan := func(version string) {
		t.Helper()
		m.terminal = false
		if r := m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || !strings.Contains(r.stdout, "Plan "+version+": ") || strings.Contains(r.stdout, ": 0 calls") {
			t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
		}
	}
	// The build before plans, and this one takes the workspace over.
	m.steps = []engine.Step{olderRead{step}}
	plan("v2")
	m.steps = []engine.Step{step}

	refused := func(what string, r result) {
		t.Helper()
		said := tui.Unstyled(r.stderr)
		if r.code != messages.ExitValidationFailed || !strings.Contains(said, "Plan v2 uses a JSM snapshot from different steps or read formats\n") ||
			!strings.Contains(said, "Run plan again\n") || strings.Contains(said, "needs reviewed user mappings") {
			t.Errorf("%s: exit %d, %s\n%s", what, r.code, r.stderr, r.stdout)
		}
	}
	checks := len(m.sites)
	m.terminal, m.keys = true, []string{"p" + keyEnter}
	refused("the review", m.run("plan", "review-mappings"))
	if len(m.seen) != 0 || len(m.keys) != 1 || len(m.sites) != checks {
		t.Errorf("the review opened %d times, with %d sets of clients built for checks", len(m.seen), len(m.sites)-checks)
	}
	m.keys = nil

	export, err := os.ReadFile(m.artifact("plans", "v2", review.MappingFile))
	if err != nil {
		t.Fatal(err)
	}
	reviewed := m.artifact("reviewed.csv")
	edited := strings.NewReplacer("Replace with accept / defer / skip", "defer", "Replace with defer / skip", "defer").Replace(string(export))
	if err := os.WriteFile(reviewed, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	m.terminal = false
	refused("the CSV", m.run("plan", "approve-mappings", "--version", "2", "--csv", reviewed))
	if len(m.sites) != checks {
		t.Errorf("the CSV: %d sets of clients built for checks", len(m.sites)-checks)
	}
	if _, err := os.Stat(m.artifact("plans", "v2", "mapping-approval.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a receipt for the plan to make again: %v", err)
	}
	refused("apply", m.run("apply", "--jsm-plan", "premium", "--accept-file", m.artifact("plans", "v2", review.AcceptanceTemplateFile)))
	refused("apply without a confirmation", m.run("apply", "--jsm-plan", "premium"))

	operator := &scriptedMenu{}
	m.menu, m.terminal = operator.menu, true
	if r := m.run(); r.code != ExitOK || len(operator.shown) != 1 {
		t.Fatalf("the menu: exit %d, shown %d times, %s", r.code, len(operator.shown), r.stderr)
	}
	status := strings.Join(operator.shown[0], "\n")
	if !strings.Contains(status, "Plan v2 was made by another version of jsm-ops-migrator, and this one cannot apply it\n  Choose Plan to read again and build a new plan") ||
		strings.Contains(status, "Review") || operator.selected[0] != "plan" {
		t.Errorf("the menu, on %q:\n%s", operator.selected[0], status)
	}
	m.menu = nil

	// The plan this build makes is one it can apply, so its review opens.
	plan("v3")
	if r := m.reviewWith("p" + keyEnter); r.code != ExitOK || len(m.seen) != 1 || !strings.Contains(r.stdout, "Recorded 4 mapping decisions for plan v3") {
		t.Fatalf("the review of the new plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	operator = &scriptedMenu{}
	m.menu, m.terminal = operator.menu, true
	if r := m.run(); r.code != ExitOK || len(operator.shown) != 1 || !strings.Contains(strings.Join(operator.shown[0], "\n"), "Plan v3 is ready") || operator.selected[0] != "apply" {
		t.Errorf("the menu after the new plan's review, on %q: exit %d\n%s", operator.selected, r.code, strings.Join(operator.shown[0], "\n"))
	}
}

// The status of a plan to make again sends the operator to Plan, in the menu
// and in the hint after a command, whatever else the plan waits for. A plan
// that was applied is done, and one with blockers has its own reason to be
// made again.
func TestThePlanToMakeAgainIsTheNextStep(t *testing.T) {
	state := func(f func(*MenuState)) MenuState {
		s := MenuState{Exists: true, Site: "acme.atlassian.net", OrgID: "o1",
			Plan: &PlanStatus{Version: 3, Changes: 2, UnusableRead: true, Dir: "/w/artifacts/plans/v3"}}
		f(&s)
		return s
	}
	const status = "Plan v3 was made by another version of jsm-ops-migrator, and this one cannot apply it\n  Choose Plan to read again and build a new plan"
	const hint = "run 'jsm-ops-migrator plan' to build a new plan: plan v3 was made by another version of jsm-ops-migrator"
	for _, c := range []struct {
		name          string
		state         MenuState
		status        string
		selected      string
		command, hint string
	}{
		{"ready otherwise", state(func(*MenuState) {}), status, "plan", "plan", hint},
		{"waiting for a mapping review", state(func(s *MenuState) { s.Plan.NeedsMappingApproval = true }), status, "plan", "plan", hint},
		{"with an older mapping export", state(func(s *MenuState) { s.Plan.LegacyMappingExport = true }), status, "plan", "plan", hint},
		{"with a folder named", state(func(s *MenuState) { s.Workspace = "/c d/w" }), status, "plan", "plan",
			`run 'jsm-ops-migrator --workspace "/c d/w" plan' to build a new plan: plan v3 was made by another version of jsm-ops-migrator`},
		{"with blockers", state(func(s *MenuState) { s.Plan.Blockers = 1 }), "Plan v3 has 1 blocker to fix first", "plan", "plan", "fix what "},
		{"applied", state(func(s *MenuState) { s.Run = &RunStatus{PlanVersion: 3, State: RunCompleted, Written: 2, Total: 2} }),
			"Plan v3 applied: 2 written, 0 failed", "plan", "", ""},
		{"paused", state(func(s *MenuState) { s.Run = &RunStatus{PlanVersion: 3, State: RunPaused, Written: 1, Total: 2} }),
			"Apply of plan v3 was paused after 1 of 2 writes", "resume", "resume", "run 'jsm-ops-migrator resume' to continue where it stopped"},
	} {
		lines, selected := describeMenu(c.state)
		if got := strings.Join(plainLines(lines), "\n"); !strings.Contains(got, c.status) || selected != c.selected {
			t.Errorf("%s: the menu is on %q:\n%s", c.name, selected, got)
		}
		if command, got := nextStep(c.state); command != c.command || !strings.HasPrefix(got, c.hint) || (c.hint == "") != (got == "") {
			t.Errorf("%s: the next step is %q, %q", c.name, command, got)
		}
	}
}

// Only an active organization admin approves, in the terminal as from a
// CSV, and is told so before the review opens.
func TestReviewMappingsChecksTheApproverFirst(t *testing.T) {
	m := newMappingSetup(t)
	m.apis.ActiveOrgAdmin = false
	m.terminal = true
	r := m.run("plan", "review-mappings")
	if r.code != ExitError || !strings.Contains(r.stderr, "requires an active account with the organization admin role") || len(m.seen) != 0 {
		t.Fatalf("exit %d, reviews %d, %s", r.code, len(m.seen), r.stderr)
	}
}

// Without a plan, or with one that proposes no user mappings, there is
// nothing to review.
func TestReviewMappingsWithoutUserMappings(t *testing.T) {
	s := newLoginSetup(t)
	s.steps = []engine.Step{&teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
	s.reviewPlan = func(context.Context, io.Reader, io.Writer, bool, tui.PlanReview) (tui.PlanOutcome, error) {
		return tui.PlanOutcome{}, errors.New("unexpected review")
	}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	if r := s.run("login", "--site", "acme", "--org-id", "org-1"); r.code != ExitOK {
		t.Fatalf("login: exit %d, %s", r.code, r.stderr)
	}
	s.terminal = true
	if r := s.run("plan", "review-mappings"); r.code != ExitError || !strings.Contains(r.stderr, "There is no plan to review yet") {
		t.Fatalf("without a plan: exit %d, %s", r.code, r.stderr)
	}
	s.terminal = false
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	s.terminal = true
	if r := s.run("plan", "review-mappings"); r.code != ExitOK || !strings.Contains(r.stdout, "Plan v1 has no user mappings to review.") {
		t.Fatalf("a plan without users: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
}
