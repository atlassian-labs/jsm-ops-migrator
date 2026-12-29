package teams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	teamsapi "github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/teams"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

const (
	site     = "acme.atlassian.net"
	operator = "account-operator"
)

// userList stands in for the users step in a read: it writes the PagerDuty
// users the teams step looks its members up in.
type userList []string

func (userList) Name() string { return usersStep }

func (u userList) Read(_ context.Context, side review.Side, w *discover.Writer) error {
	if side != review.PagerDuty {
		return nil
	}
	for _, id := range u {
		if err := w.Put(userKind, id, map[string]string{"id": id}); err != nil {
			return err
		}
	}
	return nil
}

// world is a PagerDuty account and an Atlassian site, with a step that
// reads and writes them.
type world struct {
	t     *testing.T
	pd    *pdfake.Fake
	site  *jsmfake.Fake
	step  Step
	users userList
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, pd: pdfake.New(t, "test-key")}
	w.site = jsmfake.New(t, jsmfake.Account{
		Site: site, CloudID: "cloud-1", OrgID: "org-1",
		Email: "operator@example.com", Token: "atl-test-value-1234",
	})
	w.step = Step{
		PD: w.pd.Client(), Teams: teamsapi.New(w.site.Client(), site, "org-1", "cloud-1"), Ops: ops.New(w.site.Client(), "cloud-1"),
		Operator: func(context.Context) (string, error) { return operator, nil },
		Migrate:  true, UsersVerified: true,
	}
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{})
	w.site.List(http.MethodGet, w.site.TeamsPath("/teams"), "entities", nil)
	return w
}

// pdTeams registers PagerDuty teams. members maps a team's ID to its
// members as "<user>" or "<user>:<role>".
func (w *world) pdTeams(teams []map[string]any, members map[string][]string) {
	rows := make([]any, len(teams))
	for i, t := range teams {
		rows[i] = t
		id := t["id"].(string)
		var list []any
		for _, m := range members[id] {
			user, role, _ := strings.Cut(m, ":")
			if role == "" {
				role = "responder"
			}
			list = append(list, map[string]any{"user": map[string]string{"id": user, "type": "user_reference"}, "role": role})
			if !slices.Contains(w.users, user) {
				w.users = append(w.users, user)
			}
		}
		w.pd.List("/teams/"+id+"/members", "members", list)
	}
	w.pd.List("/teams", "teams", rows)
}

func (w *world) atlassianTeams(teams ...map[string]any) {
	rows := make([]any, len(teams))
	for i, t := range teams {
		rows[i] = t
	}
	w.site.List(http.MethodGet, w.site.TeamsPath("/teams"), "entities", rows)
}

// read reads both sides, as plan does.
func (w *world) read() (source, target *discover.Snapshot) {
	w.t.Helper()
	st := testkit.NewStore(w.t)
	readers := []discover.Reader{w.users, w.step}
	source, err := discover.Read(w.t.Context(), st, review.PagerDuty, review.MigrationAccount{ID: "example.pagerduty.com"}, readers, time.Now)
	if err != nil {
		w.t.Fatal(err)
	}
	target, err = discover.Read(w.t.Context(), st, review.JSM, review.MigrationAccount{ID: "cloud-1", OrgID: "org-1"}, readers, time.Now)
	if err != nil {
		w.t.Fatal(err)
	}
	return source, target
}

// plan reads both sides and plans. The plan is checked as the engine checks
// it, with an item for every user ahead of the team items.
func (w *world) plan() planned {
	w.t.Helper()
	source, target := w.read()
	if !source.Complete() || !target.Complete() {
		w.t.Fatalf("incomplete reads: %v %v", source.Problems(), target.Problems())
	}
	got, err := w.step.Plan(w.t.Context(), run.PlanInput{PagerDuty: source, JSM: target})
	if err != nil {
		w.t.Fatal(err)
	}
	p := review.Plan{Version: 1, Reads: []review.Read{source.Read(), target.Read()}, Messages: got.Messages}
	for _, id := range w.users {
		p.Items = append(p.Items, review.Item{Key: userKey(id), Action: review.Manual, PagerDuty: &review.Ref{Type: userKind, ID: id}})
	}
	p.Items = append(p.Items, got.Items...)
	if err := p.Check(); err != nil {
		w.t.Fatalf("the plan does not pass review's checks: %v", err)
	}
	return planned{t: w.t, Planned: got, target: target}
}

type planned struct {
	t *testing.T
	run.Planned
	target *discover.Snapshot
}

func (p planned) item(key string) review.Item {
	p.t.Helper()
	for _, it := range p.Items {
		if it.Key == key {
			return it
		}
	}
	p.t.Fatalf("no item %s among %v", key, p.keys())
	return review.Item{}
}

func (p planned) keys() []string {
	keys := make([]string, len(p.Items))
	for i, it := range p.Items {
		keys[i] = it.Key
	}
	return keys
}

// codes are the codes of the messages about item, or about the whole step
// when item is empty, with each one's class.
func (p planned) codes(item string) string {
	var out []string
	for _, m := range p.Messages {
		if m.Item == item {
			out = append(out, string(m.Class)+":"+m.Code)
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func done(kind, id string) run.Result {
	return run.Result{State: review.Done, JSM: &review.Ref{Type: kind, ID: id}}
}

func TestParseDecisions(t *testing.T) {
	got, err := ParseDecisions(" T1=create, T2 = SKIP ,T3=ari:cloud:identity::team/uuid-3,,")
	want := map[string]Decision{"T1": {Kind: DecisionCreate}, "T2": {Kind: DecisionSkip}, "T3": {Kind: DecisionMap, Team: "uuid-3"}}
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, %v", got, err)
	}
	if got, err := ParseDecisions(""); err != nil || len(got) != 0 {
		t.Fatalf("no setting: %v, %v", got, err)
	}
	for _, bad := range []string{"T1", "=create", "T1=", "T1=create,T1=skip", "T1=a/b", "a/b=create"} {
		if _, err := ParseDecisions(bad); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

// A PagerDuty plan without teams answers 402. That is nothing to read, not
// a read that failed, so the plan is not blocked by it.
func TestAnAccountWithoutTeamsIsNotABlocker(t *testing.T) {
	w := newWorld(t)
	w.pd.Fail("/teams", pdfake.Fault{Status: http.StatusPaymentRequired})
	w.pd.List("/teams", "teams", nil)
	source, _ := w.read()
	problems := source.Problems()
	if !source.Complete() || len(problems) != 1 || problems[0].Class != messages.Information {
		t.Fatalf("complete %t, problems %v", source.Complete(), problems)
	}
}

// What the workspace never stores is kept out of the snapshot, and the rest
// of the team is still read.
func TestReadKeepsMembersInOrderAndWithholdsSensitiveText(t *testing.T) {
	w := newWorld(t)
	w.pdTeams([]map[string]any{
		{"id": "T1", "name": " Platform ", "description": "Call +1 415 555 0123 at night", "default_role": "none", "parent": map[string]string{"id": "T0"}},
		{"id": "T2", "name": "Database", "description": nil, "default_role": "manager"},
	}, map[string][]string{"T1": {"P3", "P2:manager", "P1:observer", "P2:manager"}})
	source, _ := w.read()
	if !source.Complete() {
		t.Fatal(source.Problems())
	}
	got, err := sourceTeams(t.Context(), source)
	if err != nil || len(got) != 2 {
		t.Fatalf("%v, %v", got, err)
	}
	t1 := got[0]
	if t1.Name != "Platform" || !t1.Private || t1.Parent != "T0" || t1.Description != "" || !t1.DescriptionWithheld {
		t.Errorf("team %+v", t1)
	}
	if fmt.Sprint(t1.Members) != "[{P2 manager} {P1 observer} {P3 responder}]" {
		t.Errorf("members %v", t1.Members)
	}
	if got[1].Private || got[1].Description != "" || got[1].DescriptionWithheld || len(got[1].Members) != 0 {
		t.Errorf("team %+v", got[1])
	}
}

// A plan that does not migrate teams shows what it would do and makes no
// call, and so does one asked to migrate them that verifies no users.
func TestWithoutMigrateOrVerifiedUsersNothingIsWritten(t *testing.T) {
	for _, tc := range []struct {
		name            string
		migrate, users  bool
		summary, global string
	}{
		{"review only", false, true, "Review only", "information:team_tags_not_migrated"},
		{"no verified users", true, false, "Not written until", "blocker:teams_need_verified_users information:team_tags_not_migrated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.step.Migrate, w.step.UsersVerified = tc.migrate, tc.users
			w.pdTeams([]map[string]any{{"id": "T1", "name": "Platform"}}, map[string][]string{"T1": {"P1:manager"}})
			p := w.plan()
			if len(p.Items) != 1 || p.Items[0].Action != review.Manual || !strings.HasPrefix(p.Items[0].Summary, tc.summary) {
				t.Errorf("items %+v", p.Items)
			}
			if got := p.codes(""); got != tc.global {
				t.Errorf("step messages %q, want %q", got, tc.global)
			}
		})
	}
}

// A new team is created with its members in batches of 50, managers first,
// and Operations last, after every batch.
func TestANewTeamIsCreatedFilledAndEnabled(t *testing.T) {
	w := newWorld(t)
	members := []string{"M1:manager", "M2:manager"}
	for i := range 119 {
		members = append(members, fmt.Sprintf("P%03d", i))
	}
	long := strings.Repeat("é", maxDescription+5)
	w.pdTeams([]map[string]any{{"id": "T1", "name": "Platform", "description": long, "default_role": "none", "parent": map[string]string{"id": "T0"}}},
		map[string][]string{"T1": members})
	p := w.plan()

	want := "teams/T1 teams/T1/members/1 teams/T1/members/2 teams/T1/members/3 teams/T1/operations"
	if got := strings.Join(p.keys(), " "); got != want {
		t.Fatalf("items %s", got)
	}
	main := p.item("teams/T1")
	var team teamPayload
	if err := json.Unmarshal(main.Payload, &team); err != nil {
		t.Fatal(err)
	}
	if main.Action != review.Create || main.JSM != nil || team.Name != "Platform" || team.Description != strings.Repeat("é", maxDescription) {
		t.Errorf("the team item %+v, payload %+v", main, team)
	}
	if got := p.codes("teams/T1"); got != "information:team_description_cut information:team_hierarchy_flattened information:team_visibility" {
		t.Errorf("the team's messages: %s", got)
	}
	if got := p.codes(""); got != "information:team_tags_not_migrated manual_task:operator_membership warning:operations_invitations" {
		t.Errorf("the step's messages: %s", got)
	}

	first := p.item("teams/T1/members/1")
	var batch membersPayload
	if err := json.Unmarshal(first.Payload, &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Users) != batchSize || batch.Users[0] != "M1" || batch.Users[1] != "M2" || first.Action != review.Create || first.PagerDuty != nil {
		t.Errorf("the first batch %+v", batch.Users)
	}
	if first.DependsOn[0] != "teams/T1" || len(first.DependsOn) != batchSize+1 || !slices.Contains(first.DependsOn, "users/M1") {
		t.Errorf("the first batch depends on %v", first.DependsOn)
	}
	if json.Unmarshal(p.item("teams/T1/members/3").Payload, &batch) != nil || len(batch.Users) != 21 {
		t.Errorf("the last batch %+v", batch.Users)
	}
	enable := p.item("teams/T1/operations")
	var operations operationsPayload
	if err := json.Unmarshal(enable.Payload, &operations); err != nil {
		t.Fatal(err)
	}
	wantDeps := "teams/T1 teams/T1/members/1 teams/T1/members/2 teams/T1/members/3 users/M1 users/M2"
	if strings.Join(operations.Admins, " ") != "M1 M2" || strings.Join(enable.DependsOn, " ") != wantDeps {
		t.Errorf("Operations: admins %v, depends on %v", operations.Admins, enable.DependsOn)
	}
}

// Nothing is linked by name alone: a name an Atlassian team already has
// waits for the operator, whose decision links, creates or skips.
func TestATakenNameWaitsForTheOperatorsDecision(t *testing.T) {
	setup := func(t *testing.T, decisions string) planned {
		w := newWorld(t)
		w.pdTeams([]map[string]any{{"id": "T1", "name": "platform"}}, map[string][]string{"T1": {"P1:manager", "P2"}})
		w.atlassianTeams(
			map[string]any{"teamId": "uuid-1", "displayName": "Platform ", "state": "ACTIVE", "teamType": "OPEN"},
			map[string]any{"teamId": "uuid-2", "displayName": "Platform", "state": "ARCHIVED", "teamType": "OPEN"},
		)
		w.site.Answer(http.MethodGet, w.site.TeamsPath("/teams/uuid-1"), http.StatusOK,
			map[string]any{"teamId": "uuid-1", "userPermissions": map[string]bool{"ADD_MEMBERS": true}})
		w.site.Answer(http.MethodGet, w.site.TeamsPath("/teams/uuid-2"), http.StatusOK, map[string]any{"teamId": "uuid-2"})
		var err error
		if w.step.Decisions, err = ParseDecisions(decisions); err != nil {
			t.Fatal(err)
		}
		return w.plan()
	}

	t.Run("undecided", func(t *testing.T) {
		p := setup(t, "")
		if len(p.Items) != 1 || p.Items[0].Action != review.Manual || p.codes("teams/T1") != "warning:team_match_undecided" {
			t.Errorf("items %v, messages %s", p.keys(), p.codes("teams/T1"))
		}
		// The archived team with the same name is not one to link.
		if m := p.Messages[0]; !strings.Contains(m.Text, `"uuid-1"`) || strings.Contains(m.Text, "uuid-2") {
			t.Errorf("the warning names %s", m.Text)
		}
	})
	t.Run("link", func(t *testing.T) {
		p := setup(t, "T1=uuid-1")
		main := p.item("teams/T1")
		if main.Action != review.Map || main.JSM == nil || main.JSM.ID != "uuid-1" || len(main.Payload) != 0 {
			t.Errorf("the team item %+v", main)
		}
		if got := strings.Join(p.keys(), " "); got != "teams/T1 teams/T1/members/1 teams/T1/operations" {
			t.Errorf("items %s", got)
		}
		// No team is created, so the operator joins none.
		if got := p.codes(""); got != "information:team_tags_not_migrated warning:operations_invitations" {
			t.Errorf("the step's messages: %s", got)
		}
	})
	t.Run("create", func(t *testing.T) {
		p := setup(t, "T1=create")
		if p.item("teams/T1").Action != review.Create || p.codes("teams/T1") != "warning:team_name_taken" {
			t.Errorf("messages %s", p.codes("teams/T1"))
		}
	})
	t.Run("skip", func(t *testing.T) {
		p := setup(t, "T1=skip,T9=create")
		if len(p.Items) != 1 || p.Items[0].Action != review.Skip || p.codes("") != "information:team_tags_not_migrated warning:team_decision_unmatched" {
			t.Errorf("items %+v, messages %s", p.Items, p.codes(""))
		}
	})
	t.Run("archived or unknown", func(t *testing.T) {
		if p := setup(t, "T1=uuid-2"); p.Items[0].Action != review.Manual || p.codes("teams/T1") != "blocker:team_decision_archived" {
			t.Errorf("archived: %s", p.codes("teams/T1"))
		}
		if p := setup(t, "T1=uuid-9"); p.Items[0].Action != review.Manual || p.codes("teams/T1") != "blocker:team_decision_unknown" {
			t.Errorf("unknown: %s", p.codes("teams/T1"))
		}
	})
}

// An Atlassian team takes the place of one PagerDuty team, and two teams
// created with one name are reported.
func TestOneAtlassianTeamPerPagerDutyTeam(t *testing.T) {
	w := newWorld(t)
	w.pdTeams([]map[string]any{{"id": "T1", "name": "A"}, {"id": "T2", "name": "B"}, {"id": "T3", "name": "Same"}, {"id": "T4", "name": "same"}}, nil)
	w.atlassianTeams(map[string]any{"teamId": "uuid-1", "displayName": "Other", "state": "ACTIVE", "teamType": "MEMBER_INVITE"})
	w.site.Answer(http.MethodGet, w.site.TeamsPath("/teams/uuid-1"), http.StatusOK, map[string]any{"teamId": "uuid-1"})
	w.step.Decisions = map[string]Decision{"T1": {Kind: DecisionMap, Team: "uuid-1"}, "T2": {Kind: DecisionMap, Team: "uuid-1"}}
	p := w.plan()
	if p.item("teams/T1").Action != review.Map || p.item("teams/T2").Action != review.Manual || p.codes("teams/T2") != "blocker:team_linked_twice" {
		t.Errorf("T1 %s, T2 %s: %s", p.item("teams/T1").Action, p.item("teams/T2").Action, p.codes("teams/T2"))
	}
	if p.codes("teams/T3") != "warning:team_name_repeated" || p.codes("teams/T4") != "warning:team_name_repeated" {
		t.Errorf("T3 %q, T4 %q", p.codes("teams/T3"), p.codes("teams/T4"))
	}
}

// A linked team keeps what it has: one that already has Operations gets no
// call for them, and a team whose members are managed elsewhere gets none
// added, or only its managers.
func TestALinkedTeamKeepsWhatItHas(t *testing.T) {
	w := newWorld(t)
	w.pdTeams([]map[string]any{{"id": "T1", "name": "One"}, {"id": "T2", "name": "Two"}, {"id": "T3", "name": "Three"}, {"id": "T4", "name": "Four"}},
		map[string][]string{"T1": {"P1:manager", "P2", "P9"}, "T2": {"P1:manager", "P2"}, "T3": {"P1:manager", "P2"}, "T4": {"P1:manager", "P2"}})
	// P9 is a member PagerDuty lists but the users step did not read.
	w.users = slices.DeleteFunc(w.users, func(id string) bool { return id == "P9" })
	w.atlassianTeams(
		map[string]any{"teamId": "u1", "displayName": "x1", "state": "ACTIVE", "teamType": "OPEN"},
		map[string]any{"teamId": "u2", "displayName": "x2", "state": "ACTIVE", "teamType": "EXTERNAL"},
		map[string]any{"teamId": "u3", "displayName": "x3", "state": "ACTIVE", "teamType": "ORG_ADMIN_MANAGED"},
		map[string]any{"teamId": "u4", "displayName": "x4", "state": "ACTIVE", "teamType": "MEMBER_INVITE"},
	)
	for id, allowed := range map[string]bool{"u1": true, "u2": true, "u3": true, "u4": false} {
		w.site.Answer(http.MethodGet, w.site.TeamsPath("/teams/"+id), http.StatusOK,
			map[string]any{"teamId": id, "userPermissions": map[string]bool{"ADD_MEMBERS": allowed}})
	}
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, map[string]any{"platformTeams": []any{map[string]string{"teamId": "u1", "teamName": "x1"}}})
	w.step.Decisions = map[string]Decision{"T1": {DecisionMap, "u1"}, "T2": {DecisionMap, "u2"}, "T3": {DecisionMap, "u3"}, "T4": {DecisionMap, "u4"}}
	p := w.plan()

	want := "teams/T1 teams/T1/members/1 " + // has Operations: members only
		"teams/T2 teams/T2/operations " + // membership locked, whatever the API says the operator may do
		"teams/T3 teams/T3/members/1 teams/T3/operations " +
		"teams/T4 teams/T4/operations"
	if got := strings.Join(p.keys(), " "); got != want {
		t.Fatalf("items %s", got)
	}
	for key, codes := range map[string]string{
		"teams/T1": "information:members_unknown manual_task:team_admins_manual",
		"teams/T2": "warning:team_membership_locked",
		"teams/T3": "information:team_members_managed",
		"teams/T4": "warning:team_members_not_allowed",
	} {
		if got := p.codes(key); got != codes {
			t.Errorf("%s: %s, want %s", key, got, codes)
		}
	}
	var batch membersPayload
	if json.Unmarshal(p.item("teams/T3/members/1").Payload, &batch) != nil || strings.Join(batch.Users, " ") != "P1" {
		t.Errorf("a managed team gets %v", batch.Users)
	}
	// The managers stay the admins to name, where they are members already.
	var operations operationsPayload
	if json.Unmarshal(p.item("teams/T2/operations").Payload, &operations) != nil || strings.Join(operations.Admins, " ") != "P1" {
		t.Errorf("a locked team's admins %v", operations.Admins)
	}
}

// The team is created invite-only, and its ID is taken bare.
func TestCreate(t *testing.T) {
	w := newWorld(t)
	w.site.Answer(http.MethodPost, w.site.TeamsPath("/teams"), http.StatusCreated, map[string]any{"teamId": teamARI + "uuid-new"})
	payload, _ := json.Marshal(teamPayload{Name: "Platform", Description: "On call"})
	it := review.Item{Key: "teams/T1", Action: review.Create, Payload: payload}
	out, err := w.step.Apply(t.Context(), it, nil)
	if err != nil || out.JSM == nil || *out.JSM != (review.Ref{Type: teamKind, ID: "uuid-new"}) || out.Status != http.StatusCreated {
		t.Fatalf("%+v, %v", out, err)
	}
	var sent map[string]string
	reqs := w.site.Requests()
	if err := json.Unmarshal(reqs[len(reqs)-1].Body, &sent); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"displayName": "Platform", "description": "On call", "teamType": "MEMBER_INVITE", "siteId": "cloud-1"}
	if fmt.Sprint(sent) != fmt.Sprint(want) {
		t.Errorf("sent %v", sent)
	}
	if got := reqs[len(reqs)-1].Create; got != "team" {
		t.Errorf("the create named the kind %q, want team", got)
	}
	if _, err := w.step.Apply(t.Context(), review.Item{Key: "teams/T1", Action: review.Map}, nil); !errors.Is(err, errNotPlanned) {
		t.Errorf("an item without a call: %v", err)
	}
}

func membersItem(users ...string) review.Item {
	payload, _ := json.Marshal(membersPayload{Users: users})
	return review.Item{Key: "teams/T1/members/1", Action: review.Create, Payload: payload}
}

// Only members with an account this run verified are added, and only those
// who are not in the team already.
func TestAddMembers(t *testing.T) {
	w := newWorld(t)
	add := w.site.TeamsPath("/teams/uuid-1/members/add")
	w.site.List(http.MethodPost, w.site.TeamsPath("/teams/uuid-1/members"), "results", []any{map[string]string{"accountId": "acc-1"}})
	w.site.Answer(http.MethodPost, add, http.StatusOK, map[string]any{"members": []any{map[string]string{"accountId": "acc-2"}}, "errors": []any{}})
	deps := run.Results{
		"teams/T1": done(teamKind, "uuid-1"),
		"users/P1": done(userKind, "acc-1"),
		"users/P2": done(userKind, "acc-2"),
		"users/P3": {State: review.Done},   // left out by the admin
		"users/P4": {State: review.Failed}, // not verified
	}
	out, err := w.step.Apply(t.Context(), membersItem("P1", "P2", "P3", "P4"), deps)
	if err != nil || out.Declined || out.JSM == nil || out.JSM.ID != "uuid-1" || out.Status != http.StatusOK {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(out.Messages) != 1 || out.Messages[0].Code != "members_dropped" || !strings.Contains(out.Messages[0].Text, `"P3", "P4"`) {
		t.Errorf("messages %+v", out.Messages)
	}
	reqs := w.site.Requests()
	if last := reqs[len(reqs)-1]; last.Path != add || string(last.Body) != `{"members":[{"accountId":"acc-2"}]}` {
		t.Errorf("sent %s to %s", last.Body, last.Path)
	}

	t.Run("already members", func(t *testing.T) {
		before := len(w.site.Requests())
		out, err := w.step.Apply(t.Context(), membersItem("P1"), deps)
		if err != nil || out.JSM == nil || len(out.Messages) != 1 || out.Messages[0].Code != "members_present" {
			t.Fatalf("%+v, %v", out, err)
		}
		for _, r := range w.site.Requests()[before:] {
			if r.Path == add {
				t.Error("a member of the team was added again")
			}
		}
	})
	t.Run("nobody verified", func(t *testing.T) {
		out, err := w.step.Apply(t.Context(), membersItem("P3", "P4"), deps)
		if err != nil || !out.Declined || len(out.Messages) != 1 {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("no team", func(t *testing.T) {
		out, err := w.step.Apply(t.Context(), membersItem("P2"), run.Results{"teams/T1": {State: review.Failed}, "users/P2": done(userKind, "acc-2")})
		if err != nil || !out.Declined || out.Messages[0].Code != "team_unavailable" {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	// A 200 that refused a member is a failure without a receipt, so a
	// resume does not take the batch as made.
	t.Run("all refused", func(t *testing.T) {
		w.site.Answer(http.MethodPost, add, http.StatusOK, map[string]any{"members": []any{}, "errors": []any{map[string]string{"code": "NOPE"}}})
		out, err := w.step.Apply(t.Context(), membersItem("P2"), deps)
		if err == nil || errors.Is(err, httperr.ErrPartial) || out.Status != 0 || out.JSM != nil {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("partly refused", func(t *testing.T) {
		w.site.Answer(http.MethodPost, add, http.StatusOK, map[string]any{"members": memberRows("acc-2"), "errors": []any{map[string]string{"code": "NOPE"}}})
		deps["users/P5"] = done(userKind, "acc-5")
		out, err := w.step.Apply(t.Context(), membersItem("P2", "P5"), deps)
		if !errors.Is(err, httperr.ErrPartial) || out.Status != 0 || out.JSM != nil {
			t.Fatalf("%+v, %v", out, err)
		}
	})
}

func operationsItem(admins ...string) review.Item {
	payload, _ := json.Marshal(operationsPayload{Admins: admins})
	return review.Item{Key: "teams/T1/operations", Action: review.Create, Payload: payload}
}

// A successful add can reach the membership list one account at a time.
// Only the last complete read should determine the admin list.
func TestManagerVisibilityAfterAdd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first []string
	}{
		{"operator only", []string{operator}},
		{"one manager missing", []string{operator, "acc-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.pdTeams([]map[string]any{{"id": "T1", "name": "Platform"}}, map[string][]string{"T1": {"P1:manager", "P2:manager"}})
			plan := w.plan()
			deps := run.Results{"teams/T1": done(teamKind, "uuid-1"), "users/P1": done(userKind, "acc-1"), "users/P2": done(userKind, "acc-2")}
			members := w.site.TeamsPath("/teams/uuid-1/members")
			w.site.List(http.MethodPost, members, "results", memberRows(operator))
			w.site.Answer(http.MethodPost, members+"/add", http.StatusOK, map[string]any{"members": memberRows("acc-1", "acc-2"), "errors": []any{}})
			batch := plan.item("teams/T1/members/1")
			add, err := w.step.Apply(t.Context(), batch, deps)
			if err != nil || add.Status != http.StatusOK || add.JSM == nil {
				t.Fatalf("add: %+v, %v", add, err)
			}
			deps[batch.Key] = run.Result{State: review.Done, JSM: add.JSM}
			w.site.Fail(http.MethodPost, members, memberPage(tc.first...))
			w.site.List(http.MethodPost, members, "results", memberRows(operator, "acc-2", "acc-1"))
			enable := w.site.OpsPath("/v1/teams/uuid-1/enable-ops")
			w.site.Answer(http.MethodPost, enable, http.StatusAccepted, map[string]string{"requestId": "req-1"})
			w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams/uuid-1/requests/req-1"), http.StatusOK, map[string]string{"status": "successful"})
			defaultsFixture(w, "", "")
			out, err := w.step.Apply(t.Context(), plan.item("teams/T1/operations"), deps)
			if err != nil || out.JSM == nil || len(out.Receipt) == 0 || len(out.Messages) != 0 {
				t.Errorf("enable: %+v, %v", out, err)
			}
			var adds, reads, enables int
			for _, r := range w.site.Requests() {
				switch r.Path {
				case members + "/add":
					adds++
				case members:
					if adds > 0 {
						reads++
					}
				case enable:
					enables++
					if string(r.Body) != `{"adminAccountIds":["acc-1","acc-2"]}` {
						t.Errorf("sent %s", r.Body)
					}
				}
			}
			if adds != 1 || reads != 2 || enables != 1 {
				t.Errorf("adds %d, post-add reads %d, enables %d", adds, reads, enables)
			}
		})
	}
}

func memberRows(ids ...string) []any {
	rows := make([]any, len(ids))
	for i, id := range ids {
		rows[i] = map[string]string{"accountId": id}
	}
	return rows
}

func memberPage(ids ...string) jsmfake.Fault {
	return jsmfake.Fault{Status: http.StatusOK, Body: map[string]any{
		"results": memberRows(ids...), "pageInfo": map[string]bool{"hasNextPage": false},
	}}
}

func TestMissingManagerInFailedBatch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second review.EntryState
		wantReads     int
	}{
		{"failed first batch", review.Failed, review.Done, 1},
		{"declined first batch", review.Declined, review.Done, 1},
		{"unrelated failure", review.Done, review.Failed, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				path := w.site.TeamsPath("/teams/uuid-1/members")
				// Only the last manager of batch one and the first of batch two
				// are verified. The missing manager changes on the second read.
				var admins []string
				for i := 0; i <= batchSize; i++ {
					admins = append(admins, fmt.Sprintf("P%02d", i))
				}
				missing := admins[batchSize-1]
				if tc.wantReads == 2 {
					missing = admins[batchSize]
				}
				deps := run.Results{
					"teams/T1":                   done(teamKind, "uuid-1"),
					"teams/T1/members/1":         {State: tc.first},
					"teams/T1/members/2":         {State: tc.second},
					userKey(admins[batchSize-1]): done(userKind, "acc-1"),
					userKey(admins[batchSize]):   done(userKind, "acc-2"),
				}
				w.site.Fail(http.MethodPost, path, memberPage(operator, "acc-2"))
				w.site.List(http.MethodPost, path, "results", memberRows(operator, "acc-1"))
				start := time.Now()
				out, err := w.step.Apply(t.Context(), operationsItem(admins...), deps)
				if err != nil || !out.Declined || len(out.Messages) != 1 || out.Messages[0].Code != "team_managers_missing" ||
					!strings.Contains(out.Messages[0].Text, ": "+review.Quote(missing)+".") {
					t.Errorf("expected a decline for %s: %+v, %v", missing, out, err)
				}
				if n, elapsed := len(w.site.Requests()), time.Since(start); n != tc.wantReads || elapsed != time.Duration(tc.wantReads-1)*250*time.Millisecond {
					t.Errorf("got %d requests over %s, want %d reads", n, elapsed, tc.wantReads)
				}
			})
		})
	}
}

func TestCancelBeforeTeamWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		item review.Item
		code string
	}{
		{"read before adding members", membersItem("P1"), "members_not_sent"},
		{"operator lookup", operationsItem(), "operations_not_sent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			path := w.site.TeamsPath("/teams/uuid-1/members")
			if tc.code == "members_not_sent" {
				w.site.AnswerWith(http.MethodPost, path, func(url.Values) (int, any) {
					cancel()
					return http.StatusForbidden, nil
				})
			} else {
				w.site.List(http.MethodPost, path, "results", memberRows(operator))
				w.step.Operator = func(c context.Context) (string, error) { cancel(); return "", c.Err() }
			}
			deps := run.Results{"teams/T1": done(teamKind, "uuid-1"), "users/P1": done(userKind, "acc-1")}
			out, err := w.step.Apply(ctx, tc.item, deps)
			if err != nil || !out.Declined || out.JSM != nil || len(out.Messages) != 1 || out.Messages[0].Code != tc.code ||
				!strings.Contains(out.Messages[0].Text, "interrupted") || !strings.Contains(out.Messages[0].Text, "resume") ||
				len(w.site.Requests()) != 1 || ctx.Err() == nil {
				t.Fatalf("expected a known unsent call: %+v, %v", out, err)
			}
		})
	}
}

func TestCancelDuringMemberWriteIsNotADecline(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := w.site.TeamsPath("/teams/uuid-1/members")
	w.site.List(http.MethodPost, path, "results", memberRows(operator))
	w.site.AnswerWith(http.MethodPost, path+"/add", func(url.Values) (int, any) {
		cancel()
		return http.StatusBadGateway, nil
	})
	deps := run.Results{"teams/T1": done(teamKind, "uuid-1"), "users/P1": done(userKind, "acc-1")}
	out, err := w.step.Apply(ctx, membersItem("P1"), deps)
	if err == nil || out.Declined || len(w.site.Requests()) != 2 || ctx.Err() == nil {
		t.Fatalf("expected an uncertain write: %+v, %v", out, err)
	}
}

func TestMissingManagersDeferOperations(t *testing.T) {
	item := operationsItem("P1", "P2", "P3")
	item.DependsOn = []string{"teams/T1", "teams/T1/members/1", "users/P1", "users/P2", "users/P3"}
	deps := run.Results{
		"teams/T1": done(teamKind, "uuid-1"), "teams/T1/members/1": done(teamKind, "uuid-1"),
		"users/P1": done(userKind, "acc-1"), "users/P2": done(userKind, "acc-2"), "users/P3": {State: review.Declined},
	}
	for _, tc := range []struct {
		name    string
		members []any
		missing string
	}{
		{"no operator fallback", memberRows(operator), `"P1", "P2"`},
		{"no partial list", memberRows(operator, "acc-1"), `"P2"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				path := w.site.TeamsPath("/teams/uuid-1/members")
				// Seeing P2 only in an earlier read must not count.
				w.site.Fail(http.MethodPost, path, memberPage(operator, "acc-2"))
				w.site.List(http.MethodPost, path, "results", tc.members)
				start := time.Now()
				out, err := w.step.Apply(t.Context(), item, deps)
				if err != nil || !out.Declined || out.JSM != nil || out.RequestID != "" || out.Status != 0 {
					t.Fatalf("expected no Operations call, got %+v, %v", out, err)
				}
				if len(out.Messages) != 1 || out.Messages[0].Code != "team_managers_missing" ||
					!strings.Contains(out.Messages[0].Text, ": "+tc.missing+".") {
					t.Errorf("expected only missing verified managers: %+v", out.Messages)
				}
				for _, r := range w.site.Requests() {
					if r.Path != path {
						t.Errorf("unexpected request %s", r.Path)
					}
				}
				if n, elapsed := len(w.site.Requests()), time.Since(start); n != 7 || elapsed != 15750*time.Millisecond {
					t.Errorf("got %d requests over %s", n, elapsed)
				}
			})
		})
	}
	t.Run("cancel during backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t)
			w.site.List(http.MethodPost, w.site.TeamsPath("/teams/uuid-1/members"), "results", memberRows(operator))
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			out, err := w.step.Apply(ctx, item, deps)
			if err != nil || !out.Declined || len(out.Messages) != 1 || out.Messages[0].Code != "operations_not_sent" ||
				!strings.Contains(out.Messages[0].Text, "interrupted") || !strings.Contains(out.Messages[0].Text, "resume") ||
				!strings.Contains(out.Messages[0].Text, "fresh plan") ||
				len(w.site.Requests()) != 1 || ctx.Err() == nil {
				t.Fatalf("canceled before sending: %+v, %v", out, err)
			}
		})
	})
	t.Run("membership read fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t)
			path := w.site.TeamsPath("/teams/uuid-1/members")
			w.site.Fail(http.MethodPost, path, memberPage(operator), jsmfake.Fault{Status: http.StatusForbidden})
			out, err := w.step.Apply(t.Context(), item, deps)
			if err == nil || out.JSM != nil || len(w.site.Requests()) != 2 {
				t.Fatalf("expected a read error: %+v, %v", out, err)
			}
		})
	})
}

// The admins named are the PagerDuty Team Managers who are members with a
// verified account. JSM gives the role to nobody else, without saying so.
func TestEnableOperations(t *testing.T) {
	setup := func(t *testing.T, members ...string) *world {
		w := newWorld(t)
		w.site.List(http.MethodPost, w.site.TeamsPath("/teams/uuid-1/members"), "results", memberRows(members...))
		w.site.Answer(http.MethodPost, w.site.OpsPath("/v1/teams/uuid-1/enable-ops"), http.StatusAccepted, map[string]string{"requestId": "req-1"})
		w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams/uuid-1/requests/req-1"), http.StatusOK, map[string]string{"status": "successful"})
		defaultsFixture(w, "", "")
		return w
	}
	sent := func(t *testing.T, w *world) string {
		t.Helper()
		for _, r := range w.site.Requests() {
			if strings.HasSuffix(r.Path, "/enable-ops") {
				return string(r.Body)
			}
		}
		t.Fatal("enable-ops was not called")
		return ""
	}
	deps := run.Results{
		"teams/T1": done(teamKind, "uuid-1"),
		"users/P1": done(userKind, "acc-1"),
		"users/P2": done(userKind, "acc-2"),
		"users/P3": {State: review.Done},
	}

	t.Run("locked membership uses existing members only", func(t *testing.T) {
		w := setup(t, "acc-1", operator)
		out, err := w.step.Apply(t.Context(), operationsItem("P1", "P2", "P3"), deps)
		if err != nil || out.JSM == nil || out.RequestID != "req-1" {
			t.Fatalf("%+v, %v", out, err)
		}
		var got Defaults
		if err := json.Unmarshal(out.Receipt, &got); err != nil || got.CloudID != "cloud-1" || got.Team != "uuid-1" ||
			got.Request != "req-1" || got.Route != "r1" || got.Escalation != "e1" || got.Schedule != "s1" || got.Fingerprint == "" {
			t.Fatalf("missing default evidence: %+v, %v", got, err)
		}
		if strings.Contains(string(out.Receipt), "sensitive") {
			t.Fatal("the snapshot retained free text")
		}
		if got := sent(t, w); got != `{"adminAccountIds":["acc-1"]}` {
			t.Errorf("sent %s", got)
		}
		if len(out.Messages) != 1 || out.Messages[0].Code != "team_admins_missed" || !strings.HasPrefix(out.Messages[0].Text, "2 of") {
			t.Errorf("messages %+v", out.Messages)
		}
	})
	t.Run("unverified manager does not hold up the verified manager", func(t *testing.T) {
		w := setup(t, "acc-1")
		planned := run.Results{"teams/T1": deps["teams/T1"], "teams/T1/members/1": done(teamKind, "uuid-1"),
			"users/P1": deps["users/P1"], "users/P3": deps["users/P3"]}
		out, err := w.step.Apply(t.Context(), operationsItem("P1", "P3"), planned)
		if err != nil || out.JSM == nil || sent(t, w) != `{"adminAccountIds":["acc-1"]}` {
			t.Fatalf("enable: %+v, %v", out, err)
		}
		reads := 0
		for _, r := range w.site.Requests() {
			if r.Path == w.site.TeamsPath("/teams/uuid-1/members") {
				reads++
			}
		}
		if reads != 1 {
			t.Errorf("got %d membership reads, want 1", reads)
		}
	})
	t.Run("no manager: the operator, who is a member", func(t *testing.T) {
		w := setup(t, operator)
		out, err := w.step.Apply(t.Context(), operationsItem(), deps)
		if err != nil || sent(t, w) != `{"adminAccountIds":["`+operator+`"]}` || out.Messages[0].Code != "operator_is_team_admin" {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("nobody who can be admin", func(t *testing.T) {
		w := setup(t, "acc-9")
		out, err := w.step.Apply(t.Context(), operationsItem("P1"), deps)
		if err != nil || sent(t, w) != `{"adminAccountIds":["`+operator+`"]}` || out.Messages[0].Code != "team_without_admin" {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	for _, tc := range []struct{ name, from, to string }{
		{"not default", `"isDefault":true`, `"isDefault":false`},
		{"two defaults", "duplicate", ""},
		{"restricted", `"match-all"`, `"match-any-condition"`},
		{"unsafe path", `"e1"`, `"../other"`},
		{"wrong escalation", `"id":"e1","enabled"`, `"id":"other","enabled"`},
		{"changed delay", `"delay":10`, `"delay":9`},
		{"missing delay", `"delay":0,`, ""},
		{"second schedule", `"id":"s1","type":"schedule"`, `"id":"other","type":"schedule"`},
		{"foreign team", `"teamId":"uuid-1"`, `"teamId":"other"`},
		{"different rotation", `"weekly"`, `"daily"`},
		{"custom handoff", "00:00:00Z", "01:00:00Z"},
		{"time restriction", `"length":1`, `"length":1,"timeRestriction":{}`},
		{"repeat", `"rules":[`, `"repeat":{"waitInterval":5},"rules":[`},
		{"wrong team recipient", `"type":"team","id":"uuid-1"`, `"type":"team","id":"uuid-2"`},
		{"disabled schedule", `"enabled":true,"timezone"`, `"enabled":false,"timezone"`},
		{"override", "override", ""},
		{"read failed", "forbidden", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := setup(t, "acc-1")
			defaultsFixture(w, tc.from, tc.to)
			out, err := w.step.Apply(t.Context(), operationsItem("P1"), deps)
			if err != nil || out.JSM == nil || len(out.Receipt) != 0 || len(out.Messages) != 1 || out.Messages[0].Code != "team_defaults_unverified" {
				t.Fatalf("expected successful enablement without cleanup evidence: %+v, %v", out, err)
			}
		})
	}
	t.Run("already on", func(t *testing.T) {
		w := setup(t, "acc-1")
		w.site.Fail(http.MethodPost, w.site.OpsPath("/v1/teams/uuid-1/enable-ops"),
			jsmfake.Fault{Status: http.StatusBadRequest, Body: map[string]any{"errors": []any{map[string]string{"title": "Platform Team with platformTeamId [uuid-1] already exists!"}}}})
		out, err := w.step.Apply(t.Context(), operationsItem("P1"), deps)
		if err != nil || out.JSM == nil || len(out.Receipt) != 0 || len(out.Messages) != 1 || out.Messages[0].Code != "operations_already_on" {
			t.Fatalf("%+v, %v", out, err)
		}
		for _, r := range w.site.Requests() {
			if strings.HasSuffix(r.Path, "/routing-rules") {
				t.Fatal("inspected defaults of a team that already had Operations")
			}
		}
	})
	t.Run("JSM says it failed", func(t *testing.T) {
		w := setup(t, "acc-1")
		w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams/uuid-1/requests/req-1"), http.StatusOK, map[string]string{"status": "failed"})
		out, err := w.step.Apply(t.Context(), operationsItem("P1"), deps)
		if !errors.Is(err, ops.ErrEnableFailed) || out.JSM != nil || out.RequestID != "req-1" || len(out.Receipt) != 0 {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("accepted but status unavailable", func(t *testing.T) {
		w := setup(t, "acc-1")
		w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams/uuid-1/requests/req-1"), http.StatusForbidden, map[string]string{"message": "refused"})
		out, err := w.step.Apply(t.Context(), operationsItem("P1"), deps)
		if !errors.Is(err, httperr.ErrUnknownOutcome) || len(out.Receipt) != 0 || out.JSM != nil {
			t.Fatalf("uncertain enablement: %+v, %v", out, err)
		}
	})
	t.Run("no team", func(t *testing.T) {
		w := setup(t)
		out, err := w.step.Apply(t.Context(), operationsItem("P1"), run.Results{})
		if err != nil || !out.Declined {
			t.Fatalf("%+v, %v", out, err)
		}
	})
}

func defaultsFixture(w *world, from, to string) {
	body := func(s string) json.RawMessage { return json.RawMessage(strings.ReplaceAll(s, from, to)) }
	route := body(`{"id":"r1","isDefault":true,"order":0,"timezone":"UTC","criteria":{"type":"match-all"},"notify":{"type":"escalation","id":"e1"}}`)
	rules := []any{route}
	if from == "duplicate" {
		rules = append(rules, route)
	}
	path := w.site.OpsPath("/v1/teams/uuid-1")
	w.site.List(http.MethodGet, path+"/routing-rules", "values", rules)
	w.site.Answer(http.MethodGet, path+"/escalations/e1", 200, body(`{"id":"e1","enabled":true,"name":"sensitive_escalation1","rules":[
		{"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"schedule","id":"s1"}},
		{"condition":"if-not-acked","notifyType":"all","delay":10,"recipient":{"type":"team","id":"uuid-1"}},
		{"condition":"if-not-acked","notifyType":"next","delay":5,"recipient":{"id":"s1","type":"schedule"}}]}`))
	schedule := w.site.OpsPath("/v1/schedules/s1")
	w.site.Answer(http.MethodGet, schedule, 200, body(`{"id":"s1","name":"sensitive_schedule1","teamId":"uuid-1","enabled":true,"timezone":"UTC"}`))
	w.site.List(http.MethodGet, schedule+"/rotations", "values", []any{body(`{"id":"rot","name":"Rotation1","type":"weekly","length":1,"startDate":"2026-01-05T00:00:00Z","participants":[{"type":"user","id":"acc-1"}]}`)})
	overrides := []any{}
	if from == "override" {
		overrides = append(overrides, map[string]string{"alias": "a"})
	}
	w.site.List(http.MethodGet, schedule+"/overrides", "values", overrides)
	if from == "forbidden" {
		w.site.Answer(http.MethodGet, schedule+"/overrides", 403, map[string]string{"message": "sensitive"})
	}
}

// A create whose answer was lost is found by its name, but only among the
// teams that were not there when the plan was made, and only when there is
// one: the Teams API allows two teams with one name.
func TestLookupOfACreatedTeam(t *testing.T) {
	w := newWorld(t)
	w.pdTeams([]map[string]any{{"id": "T1", "name": "Platform"}}, nil)
	w.atlassianTeams(map[string]any{"teamId": "uuid-old", "displayName": "Platform", "state": "ACTIVE"})
	w.step.Decisions = map[string]Decision{"T1": {Kind: DecisionCreate}}
	p := w.plan()
	it := p.item("teams/T1")
	lookup := func(want run.LookupOutcome, id string, teams ...map[string]any) {
		t.Helper()
		w.atlassianTeams(teams...)
		got, err := w.step.Lookup(t.Context(), it, nil, p.target)
		if err != nil || got.Outcome != want || (id == "") != (got.JSM == nil) || (got.JSM != nil && got.JSM.ID != id) {
			t.Errorf("got %+v, %v; want %v %q", got, err, want, id)
		}
	}
	old := map[string]any{"teamId": "uuid-old", "displayName": "Platform"}
	lookup(run.LookupNotFound, "", old)
	lookup(run.LookupFound, "uuid-new", old, map[string]any{"teamId": "uuid-new", "displayName": "Platform"}, map[string]any{"teamId": "uuid-x", "displayName": "Other"})
	lookup(run.LookupUnknown, "", old, map[string]any{"teamId": "uuid-new", "displayName": "Platform"}, map[string]any{"teamId": "uuid-2", "displayName": "Platform"})
}

func TestLookupOfMembersAndOperations(t *testing.T) {
	w := newWorld(t)
	w.site.List(http.MethodPost, w.site.TeamsPath("/teams/uuid-1/members"), "results", []any{map[string]string{"accountId": "acc-1"}})
	deps := run.Results{"teams/T1": done(teamKind, "uuid-1"), "users/P1": done(userKind, "acc-1"), "users/P2": done(userKind, "acc-2")}
	check := func(what string, it review.Item, deps run.Results, want run.LookupOutcome) {
		t.Helper()
		got, err := w.step.Lookup(t.Context(), it, deps, nil)
		if err != nil || got.Outcome != want || (want == run.LookupFound) != (got.JSM != nil) {
			t.Errorf("%s: %+v, %v; want %v", what, got, err, want)
		}
	}
	check("every member is in", membersItem("P1"), deps, run.LookupFound)
	check("a member is missing", membersItem("P1", "P2"), deps, run.LookupNotFound)
	check("no team to look in", membersItem("P1"), run.Results{}, run.LookupUnknown)
	check("Operations are off", operationsItem(), deps, run.LookupNotFound)
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]string{"teamId": "uuid-1"}})
	check("Operations are on", operationsItem(), deps, run.LookupFound)
}
