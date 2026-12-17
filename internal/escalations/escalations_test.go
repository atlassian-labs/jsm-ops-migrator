package escalations

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

const site = "acme.atlassian.net"

// linked stands in for a step that comes before this one, such as users: it
// keeps one PagerDuty object per ID, and plans each as linked to a JSM
// object, which is how the item of a migrated object ends in a run.
type linked struct {
	name, kind string
	// to is the JSM object of each PagerDuty ID.
	to map[string]string
}

func (l linked) Name() string { return l.name }

func (l linked) Read(_ context.Context, side review.Side, w *discover.Writer) error {
	if side != review.PagerDuty {
		return nil
	}
	for id := range l.to {
		if err := w.Put(l.kind, id, map[string]string{"id": id}); err != nil {
			return err
		}
	}
	return nil
}

// world is a PagerDuty account and an Atlassian site, with a step that
// reads them. Both start without policies, services, teams or escalations,
// and the step plans for a Premium site in a plan that verifies users.
type world struct {
	t    *testing.T
	pd   *pdfake.Fake
	site *jsmfake.Fake
	step Step
	// users stands in for the users step.
	users linked
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, pd: pdfake.New(t, "test-key")}
	w.site = jsmfake.New(t, jsmfake.Account{
		Site: site, CloudID: "cloud-1", OrgID: "org-1",
		Email: "operator@example.com", Token: "atl-test-value-1234",
	})
	w.step = Step{PD: w.pd.Client(), Ops: ops.New(w.site.Client(), "cloud-1"), JSMPlan: "premium", UsersVerified: true}
	w.users = linked{name: usersStep, kind: userKind, to: map[string]string{}}
	w.policies()
	w.services()
	w.escalations("")
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{})
	return w
}

func rows(items []map[string]any) []any {
	out := make([]any, len(items))
	for i, it := range items {
		out[i] = it
	}
	return out
}

func (w *world) policies(items ...map[string]any) {
	w.pd.List("/escalation_policies", "escalation_policies", rows(items))
}

func (w *world) services(items ...map[string]any) {
	w.pd.List("/services", "services", rows(items))
}

// escalationsPath is the path of a team's escalations, or of the global
// ones when team is empty.
func (w *world) escalationsPath(team string) string {
	if team == "" {
		return w.site.OpsPath("/v1/escalations")
	}
	return w.site.OpsPath("/v1/teams/" + team + "/escalations")
}

func (w *world) escalations(team string, items ...map[string]any) {
	w.site.List(http.MethodGet, w.escalationsPath(team), "values", rows(items))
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

// blocker is the text of the one problem of s, which must be the blocker of
// a read the step did not finish.
func blocker(t *testing.T, s *discover.Snapshot) string {
	t.Helper()
	problems := s.Problems()
	code := stepName + "_" + string(s.Side()) + "_read"
	if s.Complete() || len(problems) != 1 || problems[0].Class != messages.Blocker || problems[0].Code != code {
		t.Fatalf("complete %t, problems %v", s.Complete(), problems)
	}
	return problems[0].Text
}

// complete are the objects of kind in s, which must be a read without
// problems.
func complete[T any](t *testing.T, s *discover.Snapshot, kind string) []T {
	t.Helper()
	if !s.Complete() || len(s.Problems()) != 0 {
		t.Fatalf("complete %t, problems %v", s.Complete(), s.Problems())
	}
	return objectsOf[T](t, s, kind)
}

// objectsOf are the objects of kind in s, whether its read finished or not.
func objectsOf[T any](t *testing.T, s *discover.Snapshot, kind string) []T {
	t.Helper()
	out, err := stored[T](t.Context(), s, kind)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func user(id string) map[string]any { return map[string]any{"id": id, "type": "user_reference"} }

// policyOf is a policy that notifies by rules and then starts again loops
// times.
func policyOf(id, name string, loops int, rules ...map[string]any) map[string]any {
	return map[string]any{"id": id, "name": name, "num_loops": loops, "escalation_rules": rows(rules)}
}

// rule is an escalation rule that notifies targets for delay minutes.
func rule(delay int, targets ...map[string]any) map[string]any {
	return map[string]any{"escalation_delay_in_minutes": delay, "targets": rows(targets)}
}

// The strategy is read in every shape PagerDuty could give it. A value the
// step does not know is kept as unknown: failing to decode it would fail
// the page, and with it the read of every other policy.
func TestStrategyDecodesFromAStringAnObjectOrAnArray(t *testing.T) {
	roundRobin, everyone, unknown := strategy{Kind: strategyRoundRobin}, strategy{Kind: strategyEveryone}, strategy{Unknown: true}
	for _, tc := range []struct {
		name, value string
		want        strategy
	}{
		{"a string", `"round_robin"`, roundRobin},
		{"an object", `{"type":"assign_to_everyone"}`, everyone},
		{"an array of objects", `[{"type":"round_robin"}]`, roundRobin},
		{"an array of strings", `["assign_to_everyone","assign_to_everyone"]`, everyone},
		{"null", `null`, strategy{}},
		{"an empty string", `""`, strategy{}},
		{"an empty array", `[]`, strategy{}},
		{"a name the step does not know", `"least_busy"`, unknown},
		{"an object without a type", `{"kind":"round_robin"}`, unknown},
		{"an object whose type is not a string", `{"type":7}`, unknown},
		{"a number", `7`, unknown},
		{"a boolean", `true`, unknown},
		{"an array that says two things", `["round_robin",{"type":"assign_to_everyone"}]`, unknown},
		{"an array in an array", `[["round_robin"]]`, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got pdRule
			if err := json.Unmarshal([]byte(`{"escalation_rule_assignment_strategy":`+tc.value+`}`), &got); err != nil {
				t.Fatal(err)
			}
			if got.Strategy != tc.want {
				t.Errorf("got %+v, want %+v", got.Strategy, tc.want)
			}
		})
	}
	t.Run("absent", func(t *testing.T) {
		var got pdRule
		if err := json.Unmarshal([]byte(`{}`), &got); err != nil || got.Strategy != (strategy{}) {
			t.Errorf("got %+v, %v", got.Strategy, err)
		}
	})

	t.Run("an odd value does not fail the page", func(t *testing.T) {
		w := newWorld(t)
		odd := rule(5, user("U1"))
		odd["escalation_rule_assignment_strategy"] = map[string]any{"mode": []int{1, 2}}
		robin := rule(5, user("U1"), user("U2"))
		robin["escalation_rule_assignment_strategy"] = map[string]any{"type": "round_robin"}
		w.policies(
			map[string]any{"id": "P1", "name": "Odd", "num_loops": 0, "escalation_rules": []any{odd, robin, rule(5, user("U3"))}},
			map[string]any{"id": "P2", "name": "Plain", "num_loops": 0, "escalation_rules": []any{rule(5, user("U1"))}},
		)
		source, _ := w.read()
		got := complete[policy](t, source, policyKind)
		if len(got) != 2 || got[0].Unreadable != "" || len(got[0].Levels) != 3 {
			t.Fatalf("policies %+v", got)
		}
		levels := got[0].Levels
		if levels[0].Strategy != strategyUnknown || levels[1].Strategy != strategyRoundRobin || levels[2].Strategy != "" {
			t.Errorf("strategies %q, %q, %q", levels[0].Strategy, levels[1].Strategy, levels[2].Strategy)
		}
	})
}

// What the workspace never stores is kept out of the snapshot, and the rest
// of the policy is still read.
func TestReadWithholdsSensitiveNamesAndDescriptions(t *testing.T) {
	w := newWorld(t)
	w.policies(
		map[string]any{"id": "P1", "name": "Page +1 415 555 0123", "description": " Second line ", "num_loops": 2, "escalation_rules": []any{rule(10, user("U1"))}},
		map[string]any{"id": "P2", "name": " Database ", "description": "Call +1 415 555 0123 at night", "num_loops": 0, "escalation_rules": []any{rule(10, user("U1"))}},
		map[string]any{"id": "P3", "name": "Payments", "description": nil, "num_loops": 0, "escalation_rules": []any{rule(10, user("U1"))}},
		// Prose that only the filter of the review files reads as sensitive.
		map[string]any{"id": "P4", "name": "Night shift", "description": "Primary on-call phone: 415-555-0123", "num_loops": 0, "escalation_rules": []any{rule(10, user("U1"))}},
		map[string]any{"id": "P5", "name": "Day shift", "description": "Fallback password: hunter2secret", "num_loops": 0, "escalation_rules": []any{rule(10, user("U1"))}},
	)
	source, _ := w.read()
	got := complete[policy](t, source, policyKind)
	if len(got) != 5 {
		t.Fatalf("policies %+v", got)
	}
	if p := got[0]; p.Name != "" || !p.NameWithheld || p.Description != "Second line" || p.DescriptionWithheld || p.Loops != 2 || len(p.Levels) != 1 {
		t.Errorf("P1 %+v", p)
	}
	if p := got[1]; p.Name != "Database" || p.NameWithheld || p.Description != "" || !p.DescriptionWithheld {
		t.Errorf("P2 %+v", p)
	}
	if p := got[2]; p.Name != "Payments" || p.NameWithheld || p.Description != "" || p.DescriptionWithheld {
		t.Errorf("P3 %+v", p)
	}
	for _, p := range got[3:] {
		if p.Name == "" || p.NameWithheld || p.Description != "" || !p.DescriptionWithheld {
			t.Errorf("%s %+v", p.ID, p)
		}
	}
	objects, err := source.List(t.Context(), stepName, policyKind)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objects {
		if payload := string(o.Payload); strings.Contains(payload, "555") || strings.Contains(payload, "hunter2") {
			t.Errorf("policy %s is stored with the number or the password", o.ID)
		}
	}
}

// A list longer than PagerDuty's paging reaches is not read in part: the
// policies past the window would be missing from the plan without a word.
func TestACappedPolicyListFailsTheRead(t *testing.T) {
	w := newWorld(t)
	policies := make([]map[string]any, pd.Window+2)
	for i := range policies {
		policies[i] = map[string]any{"id": fmt.Sprintf("P%d", i)}
	}
	w.policies(policies...)
	source, _ := w.read()
	if text := blocker(t, source); !strings.Contains(text, fmt.Sprint(pd.Window)) {
		t.Errorf("the blocker does not name the limit: %s", text)
	}
	if got := objectsOf[policy](t, source, policyKind); len(got) != 0 {
		t.Errorf("%d policies are stored", len(got))
	}
	for _, r := range w.pd.Requests() {
		if r.Path != "/escalation_policies" {
			t.Fatalf("GET %s after a list that was not read in full", r.Path)
		}
	}
}

// A list that ends before its total, or that gives an ID twice, changed
// while it was read. Nothing of either list is stored then.
func TestAShortOrRepeatedListFailsTheRead(t *testing.T) {
	p1 := map[string]any{"id": "P1", "name": "Platform", "num_loops": 0, "escalation_rules": []any{rule(10, user("U1"))}}
	s1 := map[string]any{"id": "S1", "escalation_policy": map[string]any{"id": "P1"}}
	short := func(key string, item map[string]any) map[string]any {
		return map[string]any{key: []any{item}, "limit": 100, "offset": 0, "more": false, "total": 2}
	}
	for _, tc := range []struct {
		name  string
		setup func(w *world)
	}{
		{"fewer policies than the total", func(w *world) { w.pd.Answer("/escalation_policies", short("escalation_policies", p1)) }},
		{"a policy listed twice", func(w *world) { w.policies(p1, p1) }},
		{"fewer services than the total", func(w *world) { w.pd.Answer("/services", short("services", s1)) }},
		{"a service listed twice", func(w *world) { w.services(s1, s1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.policies(p1)
			w.services(s1)
			tc.setup(w)
			source, _ := w.read()
			if text := blocker(t, source); !strings.Contains(text, "and reported 2 in all") {
				t.Errorf("the blocker: %s", text)
			}
			if policies, services := objectsOf[policy](t, source, policyKind), objectsOf[service](t, source, serviceKind); len(policies)+len(services) != 0 {
				t.Errorf("stored %d policies and %d services", len(policies), len(services))
			}
		})
	}
}

// The policies PagerDuty gave are not dropped because the services after
// them are not in the account's plan. A read that ends that way had nothing
// to read, to the engine, so it would be complete and hold no policy.
func TestAPoliciesListThatFailsAfterItsFirstPageFailsTheRead(t *testing.T) {
	w := newWorld(t)
	w.pd.Fail("/escalation_policies",
		pdfake.Fault{Status: http.StatusOK, Body: map[string]any{
			"escalation_policies": []any{policyOf("P1", "Platform", 0, rule(10, user("U1")))},
			"limit":               25, "offset": 0, "more": true,
		}},
		pdfake.Fault{Status: http.StatusPaymentRequired})
	source, _ := w.read()
	if text := blocker(t, source); !strings.Contains(text, "reading PagerDuty escalation policies") {
		t.Errorf("the blocker: %s", text)
	}
}

func TestServicesOutsideThePlanFailTheRead(t *testing.T) {
	w := newWorld(t)
	w.policies(policyOf("P1", "Platform", 0, rule(10, user("U1"))))
	w.pd.Fail("/services", pdfake.Fault{Status: http.StatusPaymentRequired})
	source, _ := w.read()
	if text := blocker(t, source); !strings.Contains(text, "reading PagerDuty services") {
		t.Errorf("the blocker: %s", text)
	}
	if got := objectsOf[policy](t, source, policyKind); len(got) != 0 {
		t.Errorf("%d policies are stored", len(got))
	}
}

// A policy PagerDuty gives without a delay, a repeat count, a target or the
// ID of one of its teams is kept and says what it lacks, so the plan can
// report it. Nothing stands in for the missing part, and the policies around
// it are read as they are.
func TestAnUnreadablePolicyIsKept(t *testing.T) {
	w := newWorld(t)
	noDelayRule := map[string]any{"escalation_delay_in_minutes": nil, "targets": []any{user("U1")}}
	w.policies(
		map[string]any{"id": "P1", "name": "No count", "escalation_rules": []any{rule(10, user("U1"))}},
		map[string]any{"id": "P2", "name": "Negative count", "num_loops": -1, "escalation_rules": []any{rule(10, user("U1"))}},
		map[string]any{"id": "P3", "name": "No rules", "num_loops": 0, "escalation_rules": []any{}},
		map[string]any{"id": "P4", "name": "No delay", "num_loops": 0, "escalation_rules": []any{rule(10, user("U1")), noDelayRule}},
		map[string]any{"id": "P5", "name": "Negative delay", "num_loops": 0, "escalation_rules": []any{rule(-5, user("U1"))}},
		map[string]any{"id": "P6", "name": "No target", "num_loops": 0, "escalation_rules": []any{rule(10)}},
		map[string]any{"id": "P7", "name": "Whole", "num_loops": 3, "teams": []any{map[string]any{"id": "T1"}},
			"escalation_rules": []any{
				rule(10, map[string]any{"id": "U1", "type": "user"}, map[string]any{"id": "SCHED1", "type": "schedule_reference"}),
				rule(0, map[string]any{"id": "X1", "type": "webhook"}, map[string]any{"id": "U2", "type": "user_reference"}),
			}},
		map[string]any{"id": "P8", "name": "No team ID", "num_loops": 0, "escalation_rules": []any{rule(10, user("U1"))},
			"teams": []any{map[string]any{"id": "T1"}, map[string]any{"type": "team_reference"}}},
	)
	source, _ := w.read()
	got := complete[policy](t, source, policyKind)
	want := []string{noLoops, noLoops, noLevels, noDelay, noDelay, noTarget, "", noTeamID}
	if len(got) != len(want) {
		t.Fatalf("policies %+v", got)
	}
	for i, p := range got {
		if p.Unreadable != want[i] {
			t.Errorf("%s: unreadable %q, want %q", p.ID, p.Unreadable, want[i])
		}
	}
	if p := got[4]; p.Levels[0].Delay != 0 {
		t.Errorf("P5 keeps the delay %d", p.Levels[0].Delay)
	}
	whole := got[6]
	if whole.Loops != 3 || fmt.Sprint(whole.Teams) != "[T1]" || len(whole.Levels) != 2 {
		t.Fatalf("P7 %+v", whole)
	}
	if got := fmt.Sprint(whole.Levels[0]); got != "{10  [{user U1 user} {schedule SCHED1 schedule_reference}]}" {
		t.Errorf("the first level %s", got)
	}
	if got := fmt.Sprint(whole.Levels[1]); got != "{0  [{unknown X1 webhook} {user U2 user_reference}]}" {
		t.Errorf("the second level %s", got)
	}
}

// A delay, a repeat count or a timeout that PagerDuty gives as anything but
// a whole number is not one to guess, and not one to fail the page for. The
// policy says what it lacks, the timeout counts as off, and the policies and
// services around them are read as they are.
func TestANumberInAnotherFormDoesNotFailThePage(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  number
	}{
		{`30`, number{Value: 30, Given: true}},
		{`0`, number{Given: true}},
		{`-5`, number{Value: -5, Given: true}},
		{`null`, number{}},
		{`30.5`, number{}},
		{`30.0`, number{}},
		{`"30"`, number{}},
		{`99999999999999999999`, number{}},
		{`true`, number{}},
		{`[30]`, number{}},
	} {
		var got pdRule
		if err := json.Unmarshal([]byte(`{"escalation_delay_in_minutes":`+tc.value+`}`), &got); err != nil || got.Delay != tc.want {
			t.Errorf("%s: got %+v, %v", tc.value, got.Delay, err)
		}
	}

	w := newWorld(t)
	fraction := map[string]any{"escalation_delay_in_minutes": 30.5, "targets": []any{user("U1")}}
	text := map[string]any{"escalation_delay_in_minutes": "30", "targets": []any{user("U1")}}
	w.policies(
		map[string]any{"id": "P1", "name": "A fraction", "num_loops": 0, "escalation_rules": []any{fraction}},
		map[string]any{"id": "P2", "name": "A delay in a string", "num_loops": 0, "escalation_rules": []any{text}},
		map[string]any{"id": "P3", "name": "A count in a string", "num_loops": "2", "escalation_rules": []any{rule(10, user("U1"))}},
		policyOf("P4", "Whole", 2, rule(10, user("U1"))),
	)
	w.services(
		map[string]any{"id": "S1", "acknowledgement_timeout": "1800", "auto_resolve_timeout": 14400.5},
		map[string]any{"id": "S2", "acknowledgement_timeout": 1800},
	)
	source, _ := w.read()
	got := complete[policy](t, source, policyKind)
	want := []string{noDelay, noDelay, noLoops, ""}
	if len(got) != len(want) {
		t.Fatalf("policies %+v", got)
	}
	for i, p := range got {
		if p.Unreadable != want[i] {
			t.Errorf("%s: unreadable %q, want %q", p.ID, p.Unreadable, want[i])
		}
	}
	if p := got[3]; p.Loops != 2 || len(p.Levels) != 1 || p.Levels[0].Delay != 10 {
		t.Errorf("P4 %+v", p)
	}
	if got := fmt.Sprint(complete[service](t, source, serviceKind)); got != "[{S1  [] []} {S2  [] [acknowledgement_timeout]}]" {
		t.Errorf("services %s", got)
	}
}

// PagerDuty can list a service without its policy. That is not a failed
// read: the service is kept as using no policy the step knows of.
func TestAServiceWithoutAPolicyLinkIsRead(t *testing.T) {
	w := newWorld(t)
	w.services(
		map[string]any{"id": "S1"},
		map[string]any{"id": "S2", "escalation_policy": nil},
		map[string]any{"id": "S3", "escalation_policy": map[string]any{"id": "P1"}},
	)
	source, _ := w.read()
	got := complete[service](t, source, serviceKind)
	if len(got) != 3 || got[0].Policy != "" || got[1].Policy != "" || got[2].Policy != "P1" {
		t.Errorf("services %+v", got)
	}
}

// A service is kept as its policy, its teams and the names of the settings
// that change escalation, and nothing else of it.
func TestAServiceKeepsTheSettingsThatChangeEscalation(t *testing.T) {
	w := newWorld(t)
	constant := func(urgency string) map[string]any { return map[string]any{"type": "constant", "urgency": urgency} }
	w.services(
		map[string]any{"id": "S1", "name": "Checkout", "status": "active", "incident_urgency_rule": constant("high"),
			"acknowledgement_timeout": nil, "auto_resolve_timeout": 0, "support_hours": nil, "scheduled_actions": []any{}},
		map[string]any{"id": "S2", "name": "Checkout", "status": "disabled", "incident_urgency_rule": constant("low"),
			"acknowledgement_timeout": 1800, "auto_resolve_timeout": 14400,
			"teams": []any{map[string]any{"id": "T1"}, map[string]any{"id": "T2"}}},
		map[string]any{"id": "S3", "name": "Checkout", "incident_urgency_rule": constant("severity_based")},
		map[string]any{"id": "S4", "name": "Checkout",
			"incident_urgency_rule": map[string]any{"type": "use_support_hours",
				"during_support_hours": constant("high"), "outside_support_hours": constant("low")},
			"support_hours":     map[string]any{"start_time": "09:00:00"},
			"scheduled_actions": []any{map[string]any{"at": "09:00:00"}}},
		map[string]any{"id": "S5", "name": "Checkout", "incident_urgency_rule": constant("high"),
			"scheduled_actions": []any{map[string]any{"at": "09:00:00"}}},
	)
	source, _ := w.read()
	got := complete[service](t, source, serviceKind)
	want := []string{
		"{S1  [] []}",
		"{S2  [T1 T2] [low_urgency acknowledgement_timeout auto_resolve]}",
		"{S3  [] [severity_based_urgency]}",
		"{S4  [] [low_urgency support_hours]}",
		"{S5  [] [support_hours]}",
	}
	if len(got) != len(want) {
		t.Fatalf("services %+v", got)
	}
	for i, s := range got {
		if fmt.Sprint(s) != want[i] {
			t.Errorf("got %v, want %s", s, want[i])
		}
	}
	objects, err := source.List(t.Context(), stepName, serviceKind)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objects {
		if payload := string(o.Payload); strings.Contains(payload, "Checkout") || strings.Contains(payload, "09:00") {
			t.Errorf("service %s is stored as %s", o.ID, payload)
		}
	}
}
