package escalations

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// The links of earlier runs reach a plan only through an engine, so these
// tests plan and apply with a real one, in a workspace of their own.

// engine runs the steps in before, which stand in for the steps this one
// builds on, and then the world's step as it is now.
func (w *world) engine(before ...run.Step) *run.Engine {
	w.t.Helper()
	ws, err := store.OpenWorkspace(w.t.TempDir(), true)
	if err != nil {
		w.t.Fatal(err)
	}
	st, err := store.Open(w.t.Context(), ws, testkit.NewMemoryKeyProvider(), store.OpenCreate)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = st.Close() })
	return &run.Engine{
		Store: st, Workspace: ws, Steps: append(before, w.step),
		Accounts: map[review.Side]review.MigrationAccount{
			review.PagerDuty: {ID: "example.pagerduty.com"},
			review.JSM:       {ID: "cloud-1", OrgID: "org-1"},
		},
	}
}

// planWith reads both sides and plans, as the plan command does.
func planWith(t *testing.T, e *run.Engine) review.Plan {
	t.Helper()
	return versionWith(t, e).Plan
}

func versionWith(t *testing.T, e *run.Engine) *run.PlanVersion {
	t.Helper()
	source, err := e.Read(t.Context(), review.PagerDuty)
	if err != nil {
		t.Fatal(err)
	}
	target, err := e.Read(t.Context(), review.JSM)
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.Plan(t.Context(), source, target)
	if err != nil {
		t.Fatal(err)
	}
	return result.Version
}

// applyWith plans and applies the plan, and returns the record of the run.
func applyWith(t *testing.T, e *run.Engine) review.Run {
	t.Helper()
	v := versionWith(t, e)
	res, err := e.Apply(t.Context(), v, review.Confirmation{
		PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.Record
}

func itemOf(t *testing.T, p review.Plan, policyID string) review.Item {
	t.Helper()
	i := slices.IndexFunc(p.Items, func(it review.Item) bool { return it.Key == itemKey(policyID) })
	if i < 0 {
		t.Fatalf("plan v%d has no item for policy %s", p.Version, policyID)
	}
	return p.Items[i]
}

func entryOf(t *testing.T, r review.Run, policyID string) review.Entry {
	t.Helper()
	i := slices.IndexFunc(r.Entries, func(e review.Entry) bool { return e.Key == itemKey(policyID) })
	if i < 0 {
		t.Fatalf("run %s has no entry for policy %s", r.ID, policyID)
	}
	return r.Entries[i]
}

// A policy with a PagerDuty team goes to the Atlassian team an earlier run
// linked that team to. Until a run has, the policy waits, and it is left to
// the operator when the linked team has no Operations.
func TestATeamOwnedPolicyFollowsItsTeamsMapping(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
	w.escalations("team-1")
	inTeams := func(id, name string, teams ...string) map[string]any {
		p := policyOf(id, name, 0, rule(10, user("U1")))
		var refs []any
		for _, team := range teams {
			refs = append(refs, map[string]any{"id": team, "type": "team_reference"})
		}
		p["teams"] = refs
		return p
	}
	w.policies(inTeams("P1", "Platform", "T1", "T2"), inTeams("P2", "Database", "T3"))
	own, other := uses("S1", "P1"), uses("S2", "P1")
	own["teams"] = []any{map[string]any{"id": "T1"}}
	other["teams"] = []any{map[string]any{"id": "T9"}}
	w.services(own, other)
	teams := linked{name: "teams", kind: "team", to: map[string]string{"T1": "team-1", "T3": "team-9"}}
	e := w.engine(w.users, teams)

	first := planWith(t, e)
	for _, id := range []string{"P1", "P2"} {
		it := itemOf(t, first, id)
		if it.Action != review.Manual || len(it.Payload) != 0 || codesOf(first.Messages, id) != "manual_task:team_not_migrated" {
			t.Errorf("%s before its team is linked: %s, %s", id, it.Action, codesOf(first.Messages, id))
		}
	}
	if got := itemOf(t, first, "P1").Summary; !strings.Contains(got, `PagerDuty team "T1"`) {
		t.Errorf("P1: %s", got)
	}

	// The run records the links of the teams, which the next plan finds.
	applyWith(t, e)
	second := planWith(t, e)
	it := itemOf(t, second, "P1")
	got, err := payloadOf(it)
	if err != nil || got.Team != "team-1" || strings.Join(it.DependsOn, " ") != "users/U1" {
		t.Fatalf("P1 after its team is linked: %s %+v after %v, %v", it.Action, got, it.DependsOn, err)
	}
	if got := codesOf(second.Messages, "P1"); got != "information:extra_teams information:services_other_team" {
		t.Errorf("P1: %s", got)
	}
	for _, m := range second.Messages {
		if m.ID() == itemKey("P1")+"/services_other_team" && (!strings.Contains(m.Text, `"S2"`) || strings.Contains(m.Text, `"S1"`)) {
			t.Errorf("the services of another team: %s", m.Text)
		}
	}
	if it := itemOf(t, second, "P2"); it.Action != review.Manual || codesOf(second.Messages, "P2") != "manual_task:team_without_operations" || !strings.Contains(it.Summary, `"team-9"`) {
		t.Errorf("P2, whose team has no Operations: %s, %s, %s", it.Action, codesOf(second.Messages, "P2"), it.Summary)
	}
	if got := codesOf(second.Messages, ""); got != "information:escalations_settings_not_migrated" {
		t.Errorf("the step's messages: %s", got)
	}

	w.site.Answer(http.MethodPost, w.escalationsPath("team-1"), http.StatusCreated, map[string]any{"id": "E1"})
	before := len(w.site.Requests())
	record := applyWith(t, e)
	if entry := entryOf(t, record, "P1"); entry.State != review.Done || entry.JSM == nil || *entry.JSM != (review.Ref{Type: "escalation", ID: "E1"}) {
		t.Errorf("P1 in the run: %+v", entry)
	}
	if sent := w.writes(before); len(sent) != 1 || sent[0].Path != w.escalationsPath("team-1") {
		t.Errorf("the run sent %v", sent)
	}
}

// A rule names an account once, so two PagerDuty users with one account make
// one rule of the create. The plan counts them as one once a run linked
// both. Before that, the account a user gets shows only when apply reaches
// the call, and each user counts as a rule of its own.
func TestUsersARunGaveOneAccountCountAsOneRule(t *testing.T) {
	w := newWorld(t)
	targets := make([]map[string]any, 51)
	for i := range targets {
		id := fmt.Sprintf("U%d", i+1)
		w.known(id)
		targets[i] = user(id)
	}
	w.users.to["U51"] = w.users.to["U50"]
	w.policies(policyOf("P1", "Wide", 0, rule(10, targets...)))
	e := w.engine(w.users)

	first := planWith(t, e)
	if it := itemOf(t, first, "P1"); it.Action != review.Manual || codesOf(first.Messages, "P1") != "manual_task:too_many_rules" {
		t.Fatalf("P1 before a run linked its users: %s, %s", it.Action, codesOf(first.Messages, "P1"))
	}
	applyWith(t, e)

	second := planWith(t, e)
	if it := itemOf(t, second, "P1"); it.Action != review.Create || strings.Contains(codesOf(second.Messages, "P1"), "too_many_rules") {
		t.Fatalf("P1 once a run linked its users: %s, %s", it.Action, codesOf(second.Messages, "P1"))
	}
	if got := itemOf(t, second, "P1").Summary; !strings.Contains(got, "with 50 rules.") {
		t.Errorf("P1's summary does not count the rules the create sends: %s", got)
	}
	w.site.Answer(http.MethodPost, w.escalationsPath(""), http.StatusCreated, map[string]any{"id": "E1", "name": "Wide"})
	before := len(w.site.Requests())
	if entry := entryOf(t, applyWith(t, e), "P1"); entry.State != review.Done {
		t.Fatalf("P1 in the run: %+v", entry)
	}
	var sent struct {
		Rules []json.RawMessage `json:"rules"`
	}
	if writes := w.writes(before); len(writes) != 1 || json.Unmarshal(writes[0].Body, &sent) != nil || len(sent.Rules) != 50 {
		t.Errorf("the run sent %d requests, the create with %d rules", len(writes), len(sent.Rules))
	}
}

// The plan counts with the accounts earlier runs gave. When this run gives a
// user another account, the create has more rules than the plan counted, and
// apply does not send a create that JSM refuses whole.
func TestApplySendsNoCreateOverTheRuleLimit(t *testing.T) {
	w := newWorld(t)
	targets := make([]map[string]any, 51)
	for i := range targets {
		id := fmt.Sprintf("U%d", i+1)
		w.known(id)
		targets[i] = user(id)
	}
	w.users.to["U51"] = w.users.to["U50"]
	w.policies(policyOf("P1", "Wide", 0, rule(10, targets...)))
	e := w.engine(w.users)
	applyWith(t, e)

	w.known("U51")
	before := len(w.site.Requests())
	entry := entryOf(t, applyWith(t, e), "P1")
	if entry.Action != review.Create || entry.State != review.Declined {
		t.Fatalf("P1 in the run: %+v", entry)
	}
	if !slices.ContainsFunc(entry.Messages, func(m messages.Message) bool {
		return m.Class == messages.Warning && m.Code == "too_many_rules" && strings.Contains(m.Text, "51 rules")
	}) {
		t.Errorf("the entry does not say why: %+v", entry.Messages)
	}
	if sent := w.writes(before); len(sent) != 0 {
		t.Errorf("the run sent %v", sent)
	}

	// The run recorded the account it gave U51, which the next plan counts.
	third := planWith(t, e)
	if it := itemOf(t, third, "P1"); it.Action != review.Manual || codesOf(third.Messages, "P1") != "manual_task:too_many_rules" {
		t.Errorf("P1 in the next plan: %s, %s", it.Action, codesOf(third.Messages, "P1"))
	}
}

// A policy a run migrated is linked to its escalation, so the next plan
// maps it and creates nothing. When the escalation is not in the plan's read
// of JSM, the policy is left to the operator: the link says it was made
// once. The plan does not say it is gone, because the read can be older than
// the run that made it, and sends the operator to read JSM again first.
func TestAMigratedPolicyIsMappedNotCreatedAgain(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(policyOf("P1", "Primary", 2, rule(10, user("U1"))))
	e := w.engine(w.users)
	w.site.Answer(http.MethodPost, w.escalationsPath(""), http.StatusCreated, map[string]any{"id": "E1", "name": "Primary"})
	before := len(w.site.Requests())
	if entry := entryOf(t, applyWith(t, e), "P1"); entry.Action != review.Create || entry.State != review.Done || entry.JSM == nil || entry.JSM.ID != "E1" {
		t.Fatalf("P1 in the first run: %+v", entry)
	}

	w.escalations("", map[string]any{"id": "E1", "name": "Primary"})
	second := planWith(t, e)
	it := itemOf(t, second, "P1")
	if it.Action != review.Map || it.JSM == nil || *it.JSM != (review.Ref{Type: "escalation", ID: "E1"}) || len(it.Payload) != 0 || len(it.DependsOn) != 0 {
		t.Errorf("P1 in the next plan: %+v", it)
	}
	if got := codesOf(second.Messages, "P1") + codesOf(second.Messages, ""); got != "information:escalations_settings_not_migrated" {
		t.Errorf("the next plan's messages: %s", got)
	}

	// A read that failed does not show whether the escalation is still there.
	w.site.Fail(http.MethodGet, w.escalationsPath(""), jsmfake.Fault{Status: http.StatusForbidden})
	unread := planWith(t, e)
	if it := itemOf(t, unread, "P1"); it.Action != review.Manual || it.JSM != nil || it.Summary != notRead || codesOf(unread.Messages, "P1") != "" {
		t.Errorf("P1 when the site was not read in full: %+v, %s", it, codesOf(unread.Messages, "P1"))
	}

	w.escalations("")
	third := planWith(t, e)
	it = itemOf(t, third, "P1")
	if it.Action != review.Manual || it.JSM != nil || len(it.Payload) != 0 || codesOf(third.Messages, "P1") != "manual_task:link_gone" {
		t.Errorf("P1 once its escalation is not read: %+v, %s", it, codesOf(third.Messages, "P1"))
	}
	if it.Summary != "The JSM escalation an earlier run made of this policy is not in the read of JSM this plan used." {
		t.Errorf("P1 once its escalation is not read: %s", it.Summary)
	}
	for _, m := range third.Messages {
		if m.ID() != itemKey("P1")+"/link_gone" {
			continue
		}
		for _, says := range []string{`"E1"`, "is not in the read of JSM this plan used", "can be older than that run", "plan --only jsm", "Only if the escalation is still not found"} {
			if !strings.Contains(m.Text, says) {
				t.Errorf("the task does not say %q: %s", says, m.Text)
			}
		}
		if strings.Contains(m.Text, "no longer") {
			t.Errorf("the task says the escalation is gone: %s", m.Text)
		}
	}
	if sent := w.writes(before); len(sent) != 1 {
		t.Errorf("the site was sent %d writes", len(sent))
	}
}

// A create JSM did not answer is not sent again. The escalation is found by
// the name the plan fixed, among those the site did not have when the plan
// was made, and the item ends done with it.
func TestAnUnansweredCreateIsFoundByItsName(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.escalations("", map[string]any{"id": "E1", "name": "Existing"})
	w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"))))
	e := w.engine(w.users)
	v := versionWith(t, e)

	w.site.Fail(http.MethodPost, w.escalationsPath(""), jsmfake.Fault{Status: http.StatusServiceUnavailable})
	w.escalations("", map[string]any{"id": "E1", "name": "Existing"}, as("E7", "Primary"))
	before := len(w.site.Requests())
	res, err := e.Apply(t.Context(), v, review.Confirmation{
		PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	entry := entryOf(t, res.Record, "P1")
	if entry.State != review.Done || entry.JSM == nil || *entry.JSM != (review.Ref{Type: "escalation", ID: "E7"}) {
		t.Errorf("P1 in the run: %+v", entry)
	}
	if !slices.ContainsFunc(entry.Messages, func(m messages.Message) bool { return m.Code == "outcome_found" }) {
		t.Errorf("the entry does not say how it was found: %+v", entry.Messages)
	}
	if sent := w.writes(before); len(sent) != 1 {
		t.Errorf("the create was sent %d times", len(sent))
	}
	if it := itemOf(t, planWith(t, e), "P1"); it.Action != review.Map || it.JSM == nil || it.JSM.ID != "E7" {
		t.Errorf("P1 in the next plan: %+v", it)
	}
}
