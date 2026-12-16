package accountroles

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// knownUsers stands in for the users step: it keeps the PagerDuty users the
// way that step does, and links each one that has an account, as that step
// does once it has verified the account.
type knownUsers struct {
	users    []user
	accounts map[string]string
	// refused are the users whose check declines in this run, as the users
	// step's does when the directory no longer gives the reviewed account.
	refused map[string]bool
	// reviewOnly plans every user for review, as the users step does in a
	// plan without a provisioning policy.
	reviewOnly bool
}

func (*knownUsers) Name() string { return usersStep }

func (k *knownUsers) Read(_ context.Context, side review.Side, w *discover.Writer) error {
	if side != review.PagerDuty {
		return nil
	}
	for _, u := range k.users {
		if err := w.Put(userKind, u.ID, u); err != nil {
			return err
		}
	}
	return nil
}

func (k *knownUsers) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	var p run.Planned
	for _, u := range k.users {
		it := review.Item{Key: usersStep + "/" + u.ID, Action: review.Manual, Summary: "Not verified.", PagerDuty: &review.Ref{Type: userKind, ID: u.ID}}
		if account := k.accounts[u.ID]; account != "" && !k.reviewOnly {
			it.Action, it.Summary, it.JSM = review.Map, "Verified.", &review.Ref{Type: userKind, ID: account}
		}
		if k.refused[u.ID] {
			it.Action, it.Summary, it.JSM = review.Verify, "Checked again.", nil
		}
		p.Items = append(p.Items, it)
	}
	return p, nil
}

func (*knownUsers) Apply(_ context.Context, it review.Item, _ run.Results) (run.Outcome, error) {
	if it.Action != review.Verify {
		return run.Outcome{}, errors.New("the stand-in makes no call")
	}
	return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.ManualTask, Code: "identity_changed", Text: "The reviewed login changed."}}}, nil
}

func (*knownUsers) Lookup(context.Context, review.Item, run.Results, *discover.Snapshot) (run.Lookup, error) {
	return run.Lookup{}, nil
}

// world is a workspace with a fake site, the stand-in users step and the
// account roles step.
type world struct {
	t     *testing.T
	site  *jsmfake.Fake
	users *knownUsers
	e     *run.Engine
	now   time.Time
	// decisions are the reviewer's decisions by PagerDuty user; a user
	// without one is accepted.
	decisions map[string]string
}

func newWorld(t *testing.T, assign bool, users ...user) *world {
	t.Helper()
	w := &world{t: t, users: &knownUsers{users: users, accounts: map[string]string{}}, now: time.Now()}
	w.site = jsmfake.New(t, jsmfake.Account{CloudID: "cloud-1", Email: "admin@example.org", Token: "token"})
	ws, err := store.OpenWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), ws, testkit.NewMemoryKeyProvider(), store.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	w.e = &run.Engine{
		Store: st, Workspace: ws,
		Steps: []run.Step{w.users, Step{Ops: ops.New(w.site.Client(), "cloud-1"), Assign: assign, UsersVerified: true}},
		Accounts: map[review.Side]review.MigrationAccount{
			review.PagerDuty: {ID: "example.pagerduty.com"},
			review.JSM:       {ID: "cloud-1", OrgID: "org-1"},
		},
		Now: func() time.Time { return w.now },
	}
	return w
}

// verifiesUsers says whether the next plans verify users, as a plan with a
// provisioning policy does. The role step is told as the command tells it.
func (w *world) verifiesUsers(yes bool) {
	w.users.reviewOnly = !yes
	s := w.e.Steps[1].(Step)
	s.UsersVerified = yes
	w.e.Steps[1] = s
}

func person(id, role string) user {
	pending := false
	return user{ID: id, Role: role, Pending: &pending}
}

// plan reads both sides and plans, as the plan command does.
func (w *world) plan() *run.PlanVersion {
	w.t.Helper()
	source, err := w.e.Read(w.t.Context(), review.PagerDuty)
	if err != nil {
		w.t.Fatal(err)
	}
	target, err := w.e.Read(w.t.Context(), review.JSM)
	if err != nil {
		w.t.Fatal(err)
	}
	result, err := w.e.Plan(w.t.Context(), source, target)
	if err != nil {
		w.t.Fatal(err)
	}
	return result.Version
}

// apply plans, records the reviewer's decisions and applies the plan, and
// returns the record of the run.
func (w *world) apply() review.Run {
	w.t.Helper()
	v := w.plan()
	var decisions []review.MappingDecision
	for _, u := range w.users.users {
		d := review.MappingDecision{PagerDutyID: u.ID, Decision: "accept"}
		if chosen := w.decisions[u.ID]; chosen != "" {
			d.Decision = chosen
		}
		decisions = append(decisions, d)
	}
	if _, err := w.e.SaveMappingApproval(w.t.Context(), v, "operator", decisions); err != nil {
		w.t.Fatal(err)
	}
	res, err := w.e.Apply(w.t.Context(), v, review.Confirmation{
		PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: w.now,
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return res.Record
}

// verify links the users to their accounts, as a run of the users step does.
func (w *world) verify(accounts map[string]string) {
	w.t.Helper()
	w.users.accounts = accounts
	w.apply()
}

func (w *world) assignPath() string { return w.site.OpsPath(assignPath) }

// assignments are the bodies of the assignments the site was sent.
func (w *world) assignments() []assignRequest {
	w.t.Helper()
	var sent []assignRequest
	for _, r := range w.site.Requests() {
		if r.Method != http.MethodPost || r.Path != w.assignPath() {
			continue
		}
		var body assignRequest
		if err := json.Unmarshal(r.Body, &body); err != nil {
			w.t.Fatal(err)
		}
		sent = append(sent, body)
	}
	return sent
}

// roleLinks is how many users a run has recorded the Admin role for.
func (w *world) roleLinks() int {
	w.t.Helper()
	var n int
	if err := w.e.Store.DB().QueryRowContext(w.t.Context(), `SELECT count(*) FROM mappings WHERE jsm_type = ?`, roleRef).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func itemOf(t *testing.T, p review.Plan, userID string) review.Item {
	t.Helper()
	i := slices.IndexFunc(p.Items, func(it review.Item) bool { return it.Key == itemKey(userID) })
	if i < 0 {
		t.Fatalf("plan v%d has no role item for user %s", p.Version, userID)
	}
	return p.Items[i]
}

func entryOf(t *testing.T, r review.Run, userID string) review.Entry {
	t.Helper()
	i := slices.IndexFunc(r.Entries, func(e review.Entry) bool { return e.Key == itemKey(userID) })
	if i < 0 {
		t.Fatalf("run %s has no entry for user %s", r.ID, userID)
	}
	return r.Entries[i]
}

// codesOf are the classes and codes of the messages about the user's item,
// or about the step when userID is empty.
func codesOf(msgs []messages.Message, userID string) string {
	item := ""
	if userID != "" {
		item = itemKey(userID)
	}
	var codes []string
	for _, m := range msgs {
		if m.Item == item && (item != "" || strings.HasPrefix(m.Code, stepName)) {
			codes = append(codes, string(m.Class)+":"+m.Code)
		}
	}
	slices.Sort(codes)
	return strings.Join(codes, ",")
}

// Without the setting the step reports and assigns nothing: every Account
// Owner and Global Admin is an item for the operator, and each role that
// stays User is said once, whatever the number of users.
func TestThePlanReportsRolesAndAssignsNoneByDefault(t *testing.T) {
	pending := true
	w := newWorld(t, false,
		person("P1", roleOwner), person("P2", roleAdmin), person("P3", roleManager), person("P4", roleManager),
		person("P5", roleObserver), person("P6", roleRestricted), person("P7", "limited_user"), person("P8", "read_only_user"),
		user{ID: "P9", Role: roleAdmin, Pending: &pending}, user{ID: "P10", Role: roleAdmin})
	w.verify(map[string]string{"P1": "A1", "P2": "A2"})
	p := w.plan().Plan

	for id, says := range map[string]string{"P1": "PagerDuty Account Owner. JSM Operations has no Owner role", "P2": "PagerDuty Global Admin. This plan reports roles"} {
		it := itemOf(t, p, id)
		if it.Action != review.Manual || it.JSM != nil || !strings.HasPrefix(it.Summary, says) || !strings.Contains(it.Summary, "--account-roles assign") {
			t.Errorf("%s: %+v", id, it)
		}
	}
	for _, id := range []string{"P3", "P5", "P6", "P7", "P8", "P9", "P10"} {
		if slices.ContainsFunc(p.Items, func(it review.Item) bool { return it.Key == itemKey(id) }) {
			t.Errorf("%s has a role item", id)
		}
	}
	want := "information:account_roles_observers,information:account_roles_restricted_access,manual_task:account_roles_by_hand,manual_task:account_roles_managers"
	if got := codesOf(p.Messages, ""); got != want {
		t.Errorf("the step's messages: %s", got)
	}
	for _, m := range p.Messages {
		switch m.Code {
		case "account_roles_by_hand":
			if !strings.HasPrefix(m.Text, "2 PagerDuty admins are left") {
				t.Errorf("by hand: %s", m.Text)
			}
		case "account_roles_managers":
			if !strings.HasPrefix(m.Text, "2 users have the PagerDuty role Manager") {
				t.Errorf("managers: %s", m.Text)
			}
		case "account_roles_observers":
			if !strings.HasPrefix(m.Text, "1 user has the PagerDuty role Observer") {
				t.Errorf("observers: %s", m.Text)
			}
		}
	}
	if sent := w.assignments(); len(sent) != 0 {
		t.Errorf("the site was sent %d assignments", len(sent))
	}
}

// With the setting, an admin gets the role once a run has verified their
// account: the plan names that account, apply sends one assignment for it,
// and the next plan links the user instead of assigning again.
func TestAnAdminWithAVerifiedAccountIsGivenTheRoleOnce(t *testing.T) {
	w := newWorld(t, true, person("P1", roleOwner), person("P2", roleAdmin), person("P3", roleManager))
	first := w.plan().Plan
	for _, id := range []string{"P1", "P2"} {
		if it := itemOf(t, first, id); it.Action != review.Manual || it.JSM != nil || !strings.Contains(it.Summary, "No run has verified an Atlassian account") {
			t.Errorf("%s before its account is verified: %+v", id, it)
		}
	}

	w.verify(map[string]string{"P1": "A1", "P3": "A3"})
	w.site.Answer(http.MethodPost, w.assignPath(), http.StatusOK, map[string]any{"id": "Admin", "name": "Admin", "message": "Assigned"})
	v := w.plan()
	it := itemOf(t, v.Plan, "P1")
	if it.Action != review.Update || it.JSM == nil || *it.JSM != (review.Ref{Type: roleRef, ID: "A1"}) || len(it.Payload) != 0 ||
		it.ApprovalFor != "P1" || !slices.Equal(it.DependsOn, []string{"users/P1"}) {
		t.Errorf("P1 once verified: %+v", it)
	}
	if it := itemOf(t, v.Plan, "P2"); it.Action != review.Manual {
		t.Errorf("P2, still not verified: %+v", it)
	}
	if got := codesOf(v.Plan.Messages, ""); got != "manual_task:account_roles_managers" {
		t.Errorf("the step's messages: %s", got)
	}

	record := w.apply()
	if entry := entryOf(t, record, "P1"); entry.Action != review.Update || entry.State != review.Done || entry.JSM == nil || entry.JSM.ID != "A1" || entry.Status != http.StatusOK {
		t.Errorf("P1 in the run: %+v", entry)
	}
	if sent := w.assignments(); len(sent) != 1 || sent[0] != (assignRequest{AccountID: "A1", RoleID: "Admin"}) {
		t.Errorf("the site was sent %+v", sent)
	}

	next := itemOf(t, w.plan().Plan, "P1")
	if next.Action != review.Map || next.JSM == nil || *next.JSM != (review.Ref{Type: roleRef, ID: "A1"}) || !strings.Contains(next.Summary, "An earlier run gave") {
		t.Errorf("P1 in the next plan: %+v", next)
	}
	w.apply()
	if sent := w.assignments(); len(sent) != 1 {
		t.Errorf("the site was sent %d assignments in all", len(sent))
	}

	// The link of the users step is still that step's: the steps that read
	// it look for the users item that made it.
	var item string
	if err := w.e.Store.DB().QueryRowContext(t.Context(),
		`SELECT item_key FROM mappings WHERE pagerduty_type = 'user' AND pagerduty_id = 'P1' AND jsm_type = 'user'`).Scan(&item); err != nil || item != "users/P1" {
		t.Errorf("the user link of P1 is made by %q: %v", item, err)
	}
}

// A user linked to another account since the role was given is assigned
// again: the link of the role names the account it was given to.
func TestARoleGivenToAnotherAccountIsNotTakenForThisOne(t *testing.T) {
	w := newWorld(t, true, person("P1", roleAdmin))
	w.site.Answer(http.MethodPost, w.assignPath(), http.StatusOK, map[string]any{})
	w.verify(map[string]string{"P1": "A1"})
	w.apply()
	w.verify(map[string]string{"P1": "A9"})
	if it := itemOf(t, w.plan().Plan, "P1"); it.Action != review.Update || it.JSM == nil || it.JSM.ID != "A9" {
		t.Errorf("P1 after its account changed: %+v", it)
	}
}

// A plan without a provisioning policy verifies no users, so no run of it
// could give the role. Each admin stays an item for the operator that names
// the setting to plan with, and a role already given is still linked.
func TestAPlanThatVerifiesNoUsersProposesNoRole(t *testing.T) {
	w := newWorld(t, true, person("P1", roleOwner), person("P2", roleAdmin), person("P3", roleAdmin))
	w.site.Answer(http.MethodPost, w.assignPath(), http.StatusOK, map[string]any{})
	w.verify(map[string]string{"P1": "A1", "P3": "A3"})
	w.decisions = map[string]string{"P1": "defer"}
	w.apply()
	w.decisions = nil
	if sent := w.assignments(); len(sent) != 1 || sent[0].AccountID != "A3" {
		t.Fatalf("before the plan without a policy, the site was sent %+v", sent)
	}

	w.verifiesUsers(false)
	p := w.plan().Plan
	for _, id := range []string{"P1", "P2"} {
		it := itemOf(t, p, id)
		if it.Action != review.Manual || it.JSM != nil || it.ApprovalFor != "" || len(it.DependsOn) != 0 ||
			!strings.Contains(it.Summary, "This plan verifies no users") || !strings.Contains(it.Summary, "--user-provisioning scim or non-scim") {
			t.Errorf("%s in a plan that verifies no users: %+v", id, it)
		}
	}
	if it := itemOf(t, p, "P3"); it.Action != review.Map || it.JSM == nil || it.JSM.ID != "A3" {
		t.Errorf("P3, who has the role: %+v", it)
	}
	record := w.apply()
	for _, id := range []string{"P1", "P2"} {
		if entry := entryOf(t, record, id); entry.Action != review.Manual || entry.State == review.Declined || len(entry.Messages) != 0 {
			t.Errorf("%s in the run: %+v", id, entry)
		}
	}
	if sent := w.assignments(); len(sent) != 1 {
		t.Errorf("the site was sent %d assignments in all", len(sent))
	}
	if n := w.roleLinks(); n != 1 {
		t.Errorf("%d users have a recorded role, want only P3", n)
	}

	// With the policy again, the plan names the account an earlier run verified.
	w.verifiesUsers(true)
	p = w.plan().Plan
	if it := itemOf(t, p, "P1"); it.Action != review.Update || it.JSM == nil || it.JSM.ID != "A1" {
		t.Errorf("P1 in a plan that verifies users: %+v", it)
	}
	if it := itemOf(t, p, "P2"); it.Action != review.Manual || !strings.Contains(it.Summary, "No run has verified an Atlassian account") {
		t.Errorf("P2 in a plan that verifies users: %+v", it)
	}
}

// The reviewer's skip or defer of a user holds for the user's role too: no
// assignment is sent and no role is recorded, so a later plan proposes it again.
func TestASkippedOrDeferredAdminIsNotGivenTheRole(t *testing.T) {
	for _, decision := range []string{"skip", "defer"} {
		t.Run(decision, func(t *testing.T) {
			w := newWorld(t, true, person("P1", roleAdmin), person("P2", roleOwner))
			w.site.Answer(http.MethodPost, w.assignPath(), http.StatusOK, map[string]any{})
			w.verify(map[string]string{"P1": "A1", "P2": "A2"})
			w.decisions = map[string]string{"P1": decision}
			record := w.apply()
			if entry := entryOf(t, record, "P1"); entry.Action != review.Skip || entry.State != review.Done || entry.JSM != nil || entry.Status != 0 {
				t.Errorf("P1 in the run: %+v", entry)
			}
			if entry := entryOf(t, record, "P2"); entry.Action != review.Update || entry.State != review.Done {
				t.Errorf("P2, who was accepted: %+v", entry)
			}
			if sent := w.assignments(); len(sent) != 1 || sent[0].AccountID != "A2" {
				t.Errorf("the site was sent %+v", sent)
			}
			if n := w.roleLinks(); n != 1 {
				t.Errorf("%d users have a recorded role, want only P2", n)
			}
			if next := itemOf(t, w.plan().Plan, "P1"); next.Action != review.Update {
				t.Errorf("P1 in the next plan: %+v", next)
			}
		})
	}
}

// The plan names the account an earlier run verified, and the role goes to
// it only if this run verifies that same account. Otherwise nothing is sent
// or recorded, and the next plan names the account the user then has.
func TestTheRoleIsGivenOnlyToTheAccountThisRunVerifies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accounts map[string]string
		refused  bool
		next     string
	}{
		{"this run verifies another account", map[string]string{"P1": "A9"}, false, "A9"},
		{"this run's check declines", map[string]string{"P1": "A1"}, true, "A1"},
		{"this run does not check the user", nil, false, "A1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t, true, person("P1", roleAdmin))
			w.site.Answer(http.MethodPost, w.assignPath(), http.StatusOK, map[string]any{})
			w.verify(map[string]string{"P1": "A1"})
			w.users.accounts, w.users.refused = tc.accounts, map[string]bool{"P1": tc.refused}
			if it := itemOf(t, w.plan().Plan, "P1"); it.Action != review.Update || it.JSM.ID != "A1" {
				t.Fatalf("the plan: %+v", it)
			}
			entry := entryOf(t, w.apply(), "P1")
			if entry.State != review.Declined || len(entry.Messages) != 1 || entry.Messages[0].Code != "account_not_verified" ||
				entry.Messages[0].Class != messages.ManualTask {
				t.Errorf("P1 in the run: %+v", entry)
			}
			if sent := w.assignments(); len(sent) != 0 {
				t.Errorf("the site was sent %+v", sent)
			}
			if n := w.roleLinks(); n != 0 {
				t.Errorf("%d users have a recorded role", n)
			}
			w.users.refused = nil
			if next := itemOf(t, w.plan().Plan, "P1"); next.Action != review.Update || next.JSM.ID != tc.next {
				t.Errorf("the next plan: %+v", next)
			}
		})
	}
}

// What JSM refuses is told apart by its status and by what its answer is
// about, never quoted. An account that is an admin through Atlassian
// Administration has the role already, so its item ends done.
func TestRefusalsAreExplainedInTheStepsWords(t *testing.T) {
	refusal := func(text string) map[string]any {
		return map[string]any{"errors": []map[string]any{{"title": text}}}
	}
	for _, tc := range []struct {
		name   string
		status int
		body   any
		state  review.EntryState
		codes  string
		says   string
	}{
		{"an admin through Atlassian Administration", 422, refusal("You can change admin roles only through Atlassian Administration."),
			review.Done, "information:admin_already", "nothing was changed"},
		{"a site that does not take Admin", 403, refusal("You can assign admin roles only through Atlassian Administration."),
			review.Failed, "manual_task:admin_not_assignable", "does not take the Admin role"},
		{"a token that may not assign roles", 403, refusal("You're not authorized to do operations for Custom User Roles."),
			review.Failed, "manual_task:roles_not_allowed", "must be an Operations admin"},
		{"an account without an Operations user", 404, refusal("The user you are trying to assign does not exist."),
			review.Failed, "manual_task:operations_user_missing", "no user for this account"},
		{"another refusal", 422, refusal("Something else."), review.Failed, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t, true, person("P1", roleAdmin))
			w.verify(map[string]string{"P1": "A1"})
			w.site.Answer(http.MethodPost, w.assignPath(), tc.status, tc.body)
			entry := entryOf(t, w.apply(), "P1")
			if entry.State != tc.state || entry.Status != tc.status {
				t.Fatalf("the entry: %+v", entry)
			}
			var codes []string
			for _, m := range entry.Messages {
				if m.Code == "call_failed" {
					continue
				}
				codes = append(codes, string(m.Class)+":"+m.Code)
				if !strings.Contains(m.Text, tc.says) || strings.Contains(m.Text, "You ") {
					t.Errorf("the message: %s", m.Text)
				}
			}
			if got := strings.Join(codes, ","); got != tc.codes {
				t.Errorf("the entry's messages: %s", got)
			}
			next := itemOf(t, w.plan().Plan, "P1")
			if done := tc.state == review.Done; (next.Action == review.Map) != done || (next.Action == review.Update) == done {
				t.Errorf("the next plan: %+v", next)
			}
		})
	}
}

// JSM Operations cannot say which role a user has, so an assignment it did
// not answer is sent again by resume once it is old enough, and the user is
// not left for the operator to look up.
func TestAnUnansweredAssignmentIsSentAgain(t *testing.T) {
	w := newWorld(t, true, person("P1", roleAdmin))
	w.verify(map[string]string{"P1": "A1"})
	w.site.Answer(http.MethodPost, w.assignPath(), http.StatusOK, map[string]any{})
	w.site.Fail(http.MethodPost, w.assignPath(), jsmfake.Fault{Status: http.StatusBadGateway})
	entry := entryOf(t, w.apply(), "P1")
	if entry.State != review.Unknown || len(entry.Messages) != 1 || entry.Messages[0].Code != "outcome_unknown" ||
		!strings.Contains(entry.Messages[0].Text, "JSM has no call that reads it") {
		t.Fatalf("P1 after the call JSM did not answer: %+v", entry)
	}
	if sent := w.assignments(); len(sent) != 1 {
		t.Fatalf("the site was sent %d assignments", len(sent))
	}

	w.now = w.now.Add(time.Hour)
	res, err := w.e.Resume(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	entry = entryOf(t, res.Record, "P1")
	if entry.State != review.Done || entry.JSM == nil || entry.JSM.ID != "A1" {
		t.Errorf("P1 after resume: %+v", entry)
	}
	// No role was read, so the entry must not say that a lookup found anything.
	if len(entry.Messages) != 1 || entry.Messages[0].Code != "sent_again_unread" || strings.Contains(entry.Messages[0].Text, "lookup") {
		t.Errorf("P1's messages after resume: %+v", entry.Messages)
	}
	if sent := w.assignments(); len(sent) != 2 || sent[1] != (assignRequest{AccountID: "A1", RoleID: "Admin"}) {
		t.Errorf("the site was sent %+v", sent)
	}
}

// A site that never answers gets the assignment as often as the engine
// allows. The item then fails, still saying that the outcome is not known.
func TestAnAssignmentThatIsNeverAnsweredEndsUnknownToTheLast(t *testing.T) {
	w := newWorld(t, true, person("P1", roleAdmin))
	w.verify(map[string]string{"P1": "A1"})
	unanswered := jsmfake.Fault{Status: http.StatusBadGateway}
	w.site.Fail(http.MethodPost, w.assignPath(), unanswered, unanswered, unanswered)
	w.apply()
	var res run.RunResult
	for range 3 {
		w.now = w.now.Add(time.Hour)
		var err error
		if res, err = w.e.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	entry := entryOf(t, res.Record, "P1")
	if res.Info.State != review.Completed || entry.State != review.Failed || len(entry.Messages) != 1 ||
		entry.Messages[0].Code != "not_sent_again_unread" || !strings.Contains(entry.Messages[0].Text, "still not known") ||
		strings.Contains(entry.Messages[0].Text, "lookup") {
		t.Errorf("run %s, P1: %+v", res.Info.State, entry)
	}
	if sent := w.assignments(); len(sent) != 3 {
		t.Errorf("the site was sent %d assignments, want 3", len(sent))
	}
	if n := w.roleLinks(); n != 0 {
		t.Errorf("%d users have a recorded role", n)
	}
}

// An item that is not an assignment of this step's is never sent.
func TestAnItemThatIsNotAnAssignmentIsRefused(t *testing.T) {
	w := newWorld(t, true)
	s := Step{Ops: ops.New(w.site.Client(), "cloud-1")}
	for _, it := range []review.Item{
		{Key: itemKey("P1"), Action: review.Update},
		{Key: itemKey("P1"), Action: review.Update, JSM: &review.Ref{Type: userKind, ID: "A1"}},
		{Key: itemKey("P1"), Action: review.Create, JSM: &review.Ref{Type: roleRef, ID: "A1"}},
		{Key: itemKey("P1"), Action: review.Update, JSM: &review.Ref{Type: roleRef, ID: "A1/../A2"}},
		// Nothing would check the account in this run, or the reviewer's decision.
		{Key: itemKey("P1"), Action: review.Update, JSM: &review.Ref{Type: roleRef, ID: "A1"}, PagerDuty: &review.Ref{Type: userKind, ID: "P1"}, ApprovalFor: "P1"},
		{Key: itemKey("P1"), Action: review.Update, JSM: &review.Ref{Type: roleRef, ID: "A1"}, PagerDuty: &review.Ref{Type: userKind, ID: "P1"}, DependsOn: []string{"users/P1"}},
		{Key: itemKey("P1"), Action: review.Update, JSM: &review.Ref{Type: roleRef, ID: "A1"}, PagerDuty: &review.Ref{Type: userKind, ID: "P1"}, ApprovalFor: "P1", DependsOn: []string{"users/P2"}},
	} {
		if _, err := s.Apply(t.Context(), it, nil); !errors.Is(err, errInvalid) {
			t.Errorf("apply of %+v: %v", it, err)
		}
		if _, err := s.Lookup(t.Context(), it, nil, nil); !errors.Is(err, errInvalid) {
			t.Errorf("lookup of %+v: %v", it, err)
		}
	}
	if sent := w.site.Requests(); len(sent) != 0 {
		t.Errorf("the site was sent %d requests", len(sent))
	}
}
