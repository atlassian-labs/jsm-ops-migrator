package escalations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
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

func (l linked) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	var p run.Planned
	for _, id := range slices.Sorted(maps.Keys(l.to)) {
		p.Items = append(p.Items, review.Item{
			Key: l.name + "/" + id, Action: review.Map, Summary: "Linked by the test.",
			PagerDuty: &review.Ref{Type: l.kind, ID: id}, JSM: &review.Ref{Type: l.kind, ID: l.to[id]},
		})
	}
	return p, nil
}

var errNoCall = errors.New("a stand-in step makes no call")

func (linked) Apply(context.Context, review.Item, run.Results) (run.Outcome, error) {
	return run.Outcome{}, errNoCall
}

func (linked) Lookup(context.Context, review.Item, run.Results, *discover.Snapshot) (run.Lookup, error) {
	return run.Lookup{}, errNoCall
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
	// teams stands in for what the teams step reads of the site, where a
	// test has it read anything.
	teams siteTeams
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
	if w.teams != nil {
		readers = append(readers, w.teams)
	}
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

// known makes ids PagerDuty users the users step read, each with a verified
// account named after it.
func (w *world) known(ids ...string) {
	for _, id := range ids {
		w.users.to[id] = "account-" + id
	}
}

// accounts are the results of the users items in a run that verified every
// user's account.
func (w *world) accounts() run.Results {
	out := run.Results{}
	for id, account := range w.users.to {
		out[userKey(id)] = run.Result{State: review.Done, JSM: &review.Ref{Type: userKind, ID: account}}
	}
	return out
}

// plan reads both sides and plans. The plan is checked as the engine checks
// it: with the problems of the reads, and with the items of the steps before
// this one, an item for every user and what the teams step plans, ahead of
// the step's own. The step raises no blocker, whatever it plans.
func (w *world) plan() planned {
	w.t.Helper()
	source, target := w.read()
	got, err := w.step.Plan(w.t.Context(), run.PlanInput{PagerDuty: source, JSM: target})
	if err != nil {
		w.t.Fatal(err)
	}
	users, err := w.users.Plan(w.t.Context(), run.PlanInput{})
	if err != nil {
		w.t.Fatal(err)
	}
	before := users.Items
	if w.step.Teams != nil {
		teams, err := w.step.Teams.Plan(w.t.Context(), run.PlanInput{PagerDuty: source, JSM: target})
		if err != nil {
			w.t.Fatal(err)
		}
		before = append(before, teams.Items...)
	}
	p := review.Plan{
		Version: 1, Reads: []review.Read{source.Read(), target.Read()},
		Items:    append(before, got.Items...),
		Messages: append(append(source.Problems(), target.Problems()...), got.Messages...),
	}
	if err := p.Check(); err != nil {
		w.t.Fatalf("the plan does not pass review's checks: %v", err)
	}
	for _, m := range got.Messages {
		if m.Class == messages.Blocker {
			w.t.Errorf("the step raised the blocker %s", m.ID())
		}
	}
	return planned{t: w.t, Planned: got, source: source, target: target}
}

// planned is what the step planned, and the reads it planned from.
type planned struct {
	t *testing.T
	run.Planned
	source, target *discover.Snapshot
}

// item is the item of the policy.
func (p planned) item(policyID string) review.Item {
	p.t.Helper()
	for _, it := range p.Items {
		if it.Key == itemKey(policyID) {
			return it
		}
	}
	p.t.Fatalf("no item for policy %s among %d", policyID, len(p.Items))
	return review.Item{}
}

// create is the escalation the item of the policy creates.
func (p planned) create(policyID string) payload {
	p.t.Helper()
	it := p.item(policyID)
	got, err := payloadOf(it)
	if err != nil {
		p.t.Fatalf("%s is planned as %s, %q: %v", it.Key, it.Action, it.Summary, err)
	}
	return got
}

// manual is the summary of the policy's item, which must leave the policy to
// the operator and plan no call for it.
func (p planned) manual(policyID string) string {
	p.t.Helper()
	it := p.item(policyID)
	if it.Action != review.Manual || len(it.Payload) != 0 || len(it.DependsOn) != 0 || it.JSM != nil {
		p.t.Fatalf("%s is planned as %s with payload %s after %v", it.Key, it.Action, it.Payload, it.DependsOn)
	}
	return it.Summary
}

// codes are the codes of the messages about the policy's item, or about the
// whole step when policyID is empty, each with its class.
func (p planned) codes(policyID string) string {
	return codesOf(p.Messages, policyID)
}

func codesOf(msgs []messages.Message, policyID string) string {
	item := ""
	if policyID != "" {
		item = itemKey(policyID)
	}
	var out []string
	for _, m := range msgs {
		if m.Item == item {
			out = append(out, string(m.Class)+":"+m.Code)
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// text is the text of the message with code about the policy's item, or
// about the whole step when policyID is empty.
func (p planned) text(policyID, code string) string {
	p.t.Helper()
	item := ""
	if policyID != "" {
		item = itemKey(policyID)
	}
	for _, m := range p.Messages {
		if m.Item == item && m.Code == code {
			return m.Text
		}
	}
	p.t.Fatalf("no message %s about %q", code, item)
	return ""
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

func schedule(id string) map[string]any {
	return map[string]any{"id": id, "type": "schedule_reference"}
}

// policyOf is a policy that notifies by rules and then starts again loops
// times.
func policyOf(id, name string, loops int, rules ...map[string]any) map[string]any {
	return map[string]any{"id": id, "name": name, "num_loops": loops, "escalation_rules": rows(rules)}
}

// uses is a service that uses the policy.
func uses(id, policyID string) map[string]any {
	return map[string]any{"id": id, "escalation_policy": map[string]any{"id": policyID}}
}

// rule is an escalation rule that notifies targets for delay minutes.
func rule(delay int, targets ...map[string]any) map[string]any {
	return map[string]any{"escalation_delay_in_minutes": delay, "targets": rows(targets)}
}

// PagerDuty is sent the two lists the step reads, each as a GET, and nothing
// else: the policies with the one include their strategies need, and the
// services with none. Planning, a create and its lookup send it nothing.
func TestPagerDutyIsOnlyRead(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	var policies, services []map[string]any
	for i := range 150 {
		policies = append(policies, map[string]any{"id": fmt.Sprintf("P%03d", i), "name": "Policy", "num_loops": 0, "escalation_rules": []any{rule(30, user("U1"))}})
		services = append(services, map[string]any{"id": fmt.Sprintf("S%03d", i), "escalation_policy": map[string]any{"id": fmt.Sprintf("P%03d", i)}})
	}
	w.policies(policies...)
	w.services(services...)
	p := w.plan()
	if got := len(complete[policy](t, p.source, policyKind)) + len(complete[service](t, p.source, serviceKind)); got != 300 {
		t.Fatalf("read %d policies and services", got)
	}
	it := p.item("P000")
	w.site.Answer(http.MethodPost, w.escalationsPath(""), http.StatusCreated, map[string]any{"id": "E1"})
	if out, err := w.step.Apply(t.Context(), it, w.accounts()); err != nil || out.JSM == nil {
		t.Fatalf("the create: %+v, %v", out, err)
	}
	if found, err := w.step.Lookup(t.Context(), it, w.accounts(), p.target); err != nil || found.Outcome != run.LookupNotFound {
		t.Fatalf("the lookup: %+v, %v", found, err)
	}

	requests := w.pd.Requests()
	if len(requests) != 4 {
		t.Errorf("%d requests, want two pages of each list", len(requests))
	}
	for _, r := range requests {
		include := r.Query["include[]"]
		switch {
		case r.Method != http.MethodGet:
			t.Errorf("%s %s", r.Method, r.Path)
		case r.Path == "/escalation_policies":
			if !slices.Equal(include, []string{"escalation_rule_assignment_strategies"}) {
				t.Errorf("the policies were asked to include %v", include)
			}
		case r.Path == "/services":
			if len(include) != 0 {
				t.Errorf("the services were asked to include %v", include)
			}
		default:
			t.Errorf("GET %s is not a list the step reads", r.Path)
		}
	}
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

// A site that answers the global list with a 404 does not have it, and one
// that answers with a 402 is on a plan without global escalations. The read
// is complete all the same and says so; any other failure of that list is a
// read that failed.
func TestASiteWithoutTheGlobalListReadsAsComplete(t *testing.T) {
	for name, status := range map[string]int{
		"not found":   http.StatusNotFound,
		"not in plan": http.StatusPaymentRequired,
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.site.Fail(http.MethodGet, w.escalationsPath(""), jsmfake.Fault{Status: status})
			w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
			w.escalations("team-1", map[string]any{"id": "E1", "name": "Platform"})
			_, target := w.read()
			got := complete[escalation](t, target, escalationKind)
			if len(got) != 1 || got[0] != (escalation{ID: "E1", Name: "Platform", Team: "team-1"}) {
				t.Errorf("escalations %+v", got)
			}
			global, read, err := globalEndpoint(t.Context(), target)
			if err != nil || !read || global.Available {
				t.Errorf("the global list: %+v, read %t, %v", global, read, err)
			}
		})
	}
	for name, faults := range map[string][]jsmfake.Fault{
		"forbidden": {{Status: http.StatusForbidden}},
		// A list that was there for its first page did not answer in full.
		"not found after the first page": {
			{Status: http.StatusOK, Body: map[string]any{
				"values": []any{map[string]any{"id": "E1", "name": "Global on-call"}},
				"links":  map[string]any{"next": "/v1/escalations?offset=1&size=50"},
			}},
			{Status: http.StatusNotFound},
		},
		// Nor is a list whose plan ran out after its first page one the site
		// does not have: the teams were never read.
		"not in plan after the first page": {
			{Status: http.StatusOK, Body: map[string]any{
				"values": []any{map[string]any{"id": "E1", "name": "Global on-call"}},
				"links":  map[string]any{"next": "/v1/escalations?offset=1&size=50"},
			}},
			{Status: http.StatusPaymentRequired},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.site.Fail(http.MethodGet, w.escalationsPath(""), faults...)
			_, target := w.read()
			blocker(t, target)
			if got := objectsOf[escalation](t, target, escalationKind); len(got) != 0 {
				t.Errorf("stored %+v", got)
			}
			if _, read, err := globalEndpoint(t.Context(), target); err != nil || read {
				t.Errorf("the global list is stored as read: %t, %v", read, err)
			}
		})
	}
}

// Every escalation of the site is kept with the team that owns it, whichever
// way JSM gives the list of teams, and a name the workspace never stores is
// withheld.
func TestJSMReadKeepsEveryEscalationWithItsTeam(t *testing.T) {
	teams := []any{map[string]any{"teamId": "team-1", "teamName": "Platform"}, map[string]any{"teamId": "ari:cloud:identity::team/team-2"}, map[string]any{"teamId": "team-1"}}
	for name, answer := range map[string]any{
		"a bare list":         teams,
		"under platformTeams": map[string]any{"platformTeams": teams},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, answer)
			w.escalations("",
				map[string]any{"id": "E1", "name": " Global on-call "},
				map[string]any{"id": "E2", "name": "Page +1 415 555 0123"},
			)
			many := []map[string]any{{"id": "E3", "name": "Platform"}, {"id": "E1", "name": "Listed twice"}}
			for i := range ops.MaxSize {
				many = append(many, map[string]any{"id": fmt.Sprintf("M%02d", i), "name": fmt.Sprintf("Rota %d", i)})
			}
			w.escalations("team-1", many...)
			w.escalations("team-2", map[string]any{"id": "E4", "name": "Platform"})
			_, target := w.read()

			byID := map[string]escalation{}
			for _, e := range complete[escalation](t, target, escalationKind) {
				byID[e.ID] = e
			}
			if len(byID) != 4+ops.MaxSize {
				t.Errorf("%d escalations", len(byID))
			}
			for _, want := range []escalation{
				{ID: "E1", Name: "Global on-call"},
				{ID: "E2", NameWithheld: true},
				{ID: "E3", Name: "Platform", Team: "team-1"},
				{ID: "E4", Name: "Platform", Team: "team-2"},
				{ID: fmt.Sprintf("M%02d", ops.MaxSize-1), Name: fmt.Sprintf("Rota %d", ops.MaxSize-1), Team: "team-1"},
			} {
				if got := byID[want.ID]; got != want {
					t.Errorf("got %+v, want %+v", got, want)
				}
			}
			if got := fmt.Sprint(complete[opsTeam](t, target, teamKind)); got != "[{team-1} {team-2}]" {
				t.Errorf("teams %s", got)
			}
			global, read, err := globalEndpoint(t.Context(), target)
			if err != nil || !read || !global.Available {
				t.Errorf("the global list: %+v, read %t, %v", global, read, err)
			}
		})
	}
}

// One team whose escalations cannot be listed leaves a name that looks free
// unproven, so the read fails as a whole and keeps nothing.
func TestAFailedTeamEscalationListFailsTheRead(t *testing.T) {
	w := newWorld(t)
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}, map[string]any{"teamId": "team-2"}})
	w.escalations("", map[string]any{"id": "E1", "name": "Global on-call"})
	w.escalations("team-1", map[string]any{"id": "E2", "name": "Platform"})
	w.escalations("team-2", map[string]any{"id": "E3", "name": "Database"})
	w.site.Fail(http.MethodGet, w.escalationsPath("team-2"), jsmfake.Fault{Status: http.StatusForbidden})
	_, target := w.read()
	if text := blocker(t, target); !strings.Contains(text, `"team-2"`) {
		t.Errorf("the blocker does not name the team: %s", text)
	}
	if got := objectsOf[escalation](t, target, escalationKind); len(got) != 0 {
		t.Errorf("stored %+v", got)
	}
	if _, read, err := globalEndpoint(t.Context(), target); err != nil || read {
		t.Errorf("the global list is stored as read: %t, %v", read, err)
	}
}

// unread is the blocker of a JSM read that failed, which must have kept
// nothing.
func unread(t *testing.T, target *discover.Snapshot) string {
	t.Helper()
	text := blocker(t, target)
	if escalations, teams := objectsOf[escalation](t, target, escalationKind), objectsOf[opsTeam](t, target, teamKind); len(escalations)+len(teams) != 0 {
		t.Errorf("stored %+v and %+v", escalations, teams)
	}
	if _, read, err := globalEndpoint(t.Context(), target); err != nil || read {
		t.Errorf("the global list is stored as read: %t, %v", read, err)
	}
	return text
}

// The teams that have Operations are read on every site, whatever its plan.
// A list of them that fails is a failed read, for a plan that does not
// include it as for any other reason: read as complete, it would leave every
// policy waiting for a read that never comes.
func TestAFailedTeamListFailsTheRead(t *testing.T) {
	for name, status := range map[string]int{
		"forbidden":   http.StatusForbidden,
		"not in plan": http.StatusPaymentRequired,
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.escalations("", map[string]any{"id": "E1", "name": "Global on-call"})
			w.site.Fail(http.MethodGet, w.site.OpsPath("/v1/teams"), jsmfake.Fault{Status: status})
			_, target := w.read()
			unread(t, target)
		})
	}
}

// The teams are taken from a list, bare or under platformTeams, which may
// be empty. An answer in any other shape fails the read: taken as no team,
// it would read as a site where no team has Operations.
func TestAnAnswerWithoutATeamListFailsTheRead(t *testing.T) {
	for _, tc := range []struct {
		answer string
		fails  bool
	}{
		{`[]`, false},
		{`{"platformTeams": []}`, false},
		{`{}`, true},
		{`{"platformTeams": null}`, true},
		{`null`, true},
		{`{"values":[{"teamId":"team-1"}]}`, true},
	} {
		t.Run(tc.answer, func(t *testing.T) {
			w := newWorld(t)
			w.escalations("", map[string]any{"id": "E1", "name": "Global on-call"})
			w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, json.RawMessage(tc.answer))
			_, target := w.read()
			if tc.fails {
				unread(t, target)
				return
			}
			if got := complete[opsTeam](t, target, teamKind); len(got) != 0 {
				t.Errorf("teams %+v", got)
			}
			if got := complete[escalation](t, target, escalationKind); len(got) != 1 {
				t.Errorf("escalations %+v", got)
			}
			if _, read, err := globalEndpoint(t.Context(), target); err != nil || !read {
				t.Errorf("the global list: read %t, %v", read, err)
			}
		})
	}
}

// An account without escalation policies has nothing for the step to say,
// whatever the site's plan.
func TestNoPoliciesRaiseNoMessage(t *testing.T) {
	for _, stated := range []string{"premium", "free", ""} {
		w := newWorld(t)
		w.step.JSMPlan = stated
		w.services(map[string]any{"id": "S1"})
		if p := w.plan(); len(p.Items) != 0 || len(p.Messages) != 0 {
			t.Errorf("plan %q: %d items, messages %v", stated, len(p.Items), p.Messages)
		}
	}
}

// A plan that verifies no users shows what one that does would create, and
// plans no call. It chooses the names that plan would choose.
func TestWithoutVerifiedUsersThePlanIsReviewOnly(t *testing.T) {
	w := newWorld(t)
	w.step.UsersVerified = false
	w.known("U1")
	w.policies(
		policyOf("P1", "Primary", 0, rule(10, user("U1"))),
		policyOf("P2", "Primary", 0, rule(10, user("U1"))),
		policyOf("P3", "Standby", 0, rule(10, schedule("SCHED1"))),
	)
	p := w.plan()
	want := `Review only, nothing is written. With a user provisioning policy: Create the escalation "Primary" as a global escalation, with 1 rule.`
	if got := p.manual("P1"); got != want {
		t.Errorf("P1: %s", got)
	}
	if got := p.manual("P2"); !strings.HasPrefix(got, "Review only, nothing is written.") || !strings.Contains(got, `"Primary (P2)"`) {
		t.Errorf("P2: %s", got)
	}
	if got := p.codes("P2"); got != "information:name_changed information:unused" {
		t.Errorf("P2: %s", got)
	}
	if got := p.manual("P3"); !strings.HasPrefix(got, "Not migrated.") || p.codes("P3") != "manual_task:target_not_migrated" {
		t.Errorf("P3: %s, %s", got, p.codes("P3"))
	}
}

// The site's JSM plan decides where a policy goes and whether it may
// repeat. Without it nothing is decided about any policy, and the step asks
// for it once.
func TestWithoutAStatedJSMPlanNothingIsPlannedForWriting(t *testing.T) {
	w := newWorld(t)
	w.step.JSMPlan = ""
	w.known("U1")
	w.policies(
		policyOf("P1", "Primary", 0, rule(10, user("U1"))),
		policyOf("P2", "Standby", 2, rule(10, schedule("SCHED1"))),
	)
	p := w.plan()
	for _, id := range []string{"P1", "P2"} {
		if got := p.manual(id); !strings.Contains(got, "JSM plan is not stated") || p.codes(id) != "" {
			t.Errorf("%s: %s, %s", id, got, p.codes(id))
		}
	}
	if got := p.codes(""); got != "manual_task:escalations_need_jsm_plan" {
		t.Errorf("the step's messages: %s", got)
	}
	if got := p.text("", "escalations_need_jsm_plan"); !strings.Contains(got, "--jsm-plan") {
		t.Errorf("the task does not name the setting: %s", got)
	}
}

// A policy PagerDuty lists no team for becomes a global escalation where the
// site and its plan have them. Each level's users are notified at the
// minutes after which the level is reached, and the item waits for each
// user's own item.
func TestATeamlessPolicyBecomesGlobal(t *testing.T) {
	w := newWorld(t)
	w.known("U1", "U2")
	w.policies(map[string]any{
		"id": "P1", "name": "Primary", "description": "Pages the platform team", "num_loops": 2,
		"escalation_rules": []any{rule(10, user("U2"), user("U1")), rule(20, user("U1"))},
	})
	w.services(uses("S1", "P1"))
	p := w.plan()

	it := p.item("P1")
	want := payload{
		Name: "Primary", Description: "Pages the platform team", JSMPlan: "premium",
		Rules:  []rulePayload{{Delay: 0, User: "U1"}, {Delay: 0, User: "U2"}, {Delay: 10, User: "U1"}},
		Repeat: &repeatPayload{Count: 2, WaitInterval: 20},
	}
	if got := p.create("P1"); !reflect.DeepEqual(got, want) {
		t.Errorf("the escalation: %+v with repeat %+v", got, got.Repeat)
	}
	if fmt.Sprint(it.DependsOn) != "[users/U1 users/U2]" || it.JSM != nil || *it.PagerDuty != (review.Ref{Type: "escalation_policy", ID: "P1"}) {
		t.Errorf("the item: after %v, %v, %v", it.DependsOn, it.PagerDuty, it.JSM)
	}
	if want := `Create the escalation "Primary" as a global escalation, with 3 rules. It repeats 2 times, 20 minutes after its last rule.`; it.Summary != want {
		t.Errorf("the summary: %s", it.Summary)
	}
	if got := p.codes("P1"); got != "" {
		t.Errorf("the item's messages: %s", got)
	}
	if got := p.codes(""); got != "information:escalations_settings_not_migrated information:escalations_teamless" {
		t.Errorf("the step's messages: %s", got)
	}
	if got := p.text("", "escalations_teamless"); got != "1 escalation policy has no PagerDuty team. Such a policy becomes a global escalation of the site." {
		t.Errorf("the note: %s", got)
	}
}

// Where a policy without a team cannot be a global escalation, it goes to
// the one team the operator named, and is left to the operator when that
// team is not named or has no Operations.
func TestATeamlessPolicyGoesToTheOwnerTeam(t *testing.T) {
	for _, tc := range []struct {
		name, stated string
		// globalList is the status the site answers its global list with
		// when it does not list one.
		globalList int
		owner      string
		// team is where the escalation goes, and code the task of a policy
		// that goes nowhere.
		team, code string
		// says is in the step's note, and why in the summary and the task of
		// a policy that goes nowhere.
		says, why string
	}{
		{"JSM Free", "free", 0, "ari:cloud:identity::team/team-1", "team-1", "", "JSM Free has no global escalations", ""},
		{"JSM Free on a site that refuses the global list", "free", http.StatusPaymentRequired, "team-1", "team-1", "", "JSM Free has no global escalations", ""},
		{"a site without the global list", "premium", http.StatusNotFound, "team-1", "team-1", "", "this site does not list global escalations", ""},
		{"JSM Free and no owner team", "free", 0, "", "", "owner_team_needed", "JSM Free has no global escalations", "and JSM Free has no global escalations."},
		{"no global list and no owner team", "enterprise", http.StatusNotFound, " ", "", "owner_team_needed", "this site does not list global escalations", "and this site does not list global escalations."},
		{"a plan without the global list and no owner team", "standard", http.StatusPaymentRequired, "", "", "owner_team_needed", "this site does not list global escalations", "and this site does not list global escalations."},
		{"an owner team without Operations", "free", 0, "team-9", "", "owner_team_unusable", "JSM Free has no global escalations", `names the team "team-9", which is not among the teams that have Operations`},
		{"an owner team the policy does not need", "standard", 0, "team-1", "", "", "becomes a global escalation", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.step.JSMPlan, w.step.OwnerTeam = tc.stated, tc.owner
			w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
			w.escalations("team-1")
			if tc.globalList != 0 {
				w.site.Fail(http.MethodGet, w.escalationsPath(""), jsmfake.Fault{Status: tc.globalList})
			}
			w.known("U1")
			w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"))))
			p := w.plan()
			if got := p.text("", "escalations_teamless"); !strings.Contains(got, tc.says) {
				t.Errorf("the note: %s", got)
			}
			if tc.code == "" {
				if got := p.create("P1"); got.Team != tc.team || got.JSMPlan != tc.stated {
					t.Errorf("the escalation: %+v", got)
				}
				return
			}
			if got := p.manual("P1"); !strings.Contains(got, tc.why) || p.codes("P1") != "manual_task:"+tc.code {
				t.Errorf("P1: %s, %s", got, p.codes("P1"))
			}
			if got := p.text("P1", tc.code); !strings.Contains(got, tc.why) || !strings.Contains(got, "plan again") {
				t.Errorf("the task: %s", got)
			}
		})
	}
}

// JSM Free and JSM Standard have no repeat. A policy that repeats is not
// written without it: it is reported when the plan is made, and no call is
// planned. One that does not repeat is migrated on them as on any plan.
func TestAPlanWithoutRepeatDoesNotMigrateAPolicyWithLoops(t *testing.T) {
	w := newWorld(t)
	w.step.JSMPlan, w.step.OwnerTeam = "free", "team-1"
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
	w.escalations("team-1")
	w.known("U1")
	w.policies(
		policyOf("P1", "Repeats", 2, rule(10, user("U1"))),
		policyOf("P2", "Runs once", 0, rule(10, user("U1"))),
	)
	p := w.plan()
	if got := p.manual("P1"); !strings.Contains(got, "PagerDuty repeats the policy 2 times, and JSM Free has no repeat") || p.codes("P1") != "manual_task:repeat_not_in_plan" {
		t.Errorf("P1: %s, %s", got, p.codes("P1"))
	}
	if got := p.create("P2"); got.Team != "team-1" || got.Repeat != nil {
		t.Errorf("P2: %+v", got)
	}

	// JSM Standard has global escalations, so only the repeat is missing.
	w.step.JSMPlan = "standard"
	p = w.plan()
	if got := p.manual("P1"); !strings.Contains(got, "PagerDuty repeats the policy 2 times, and JSM Standard has no repeat") || p.codes("P1") != "manual_task:repeat_not_in_plan" {
		t.Errorf("P1 on JSM Standard: %s, %s", got, p.codes("P1"))
	}
	if got := p.create("P2"); got.Team != "" || got.Repeat != nil {
		t.Errorf("P2 on JSM Standard: %+v", got)
	}

	w.step.JSMPlan = "premium"
	if got := w.plan().create("P1"); got.Team != "" || got.Repeat == nil || *got.Repeat != (repeatPayload{Count: 2, WaitInterval: 10}) {
		t.Errorf("P1 on a plan with repeat: %+v", got)
	}
}

// A policy is migrated whole or not at all. A target that has no account to
// notify in JSM leaves the policy to the operator, and the plan depends on
// no user that no step planned an item for.
func TestAnUnverifiedScheduleOrUnknownTargetIsNotMigrated(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	webhook := map[string]any{"id": "X1", "type": "webhook"}
	w.policies(
		policyOf("P1", "With a schedule", 0, rule(10, user("U1"), schedule("SCHED1")), rule(10, schedule("SCHED1"))),
		policyOf("P2", "With a webhook", 0, rule(10, webhook)),
		policyOf("P3", "With a user who left", 0, rule(10, user("U1"), user("U9"))),
		policyOf("P4", "With all of them", 0, rule(10, schedule("SCHED2"), user("U9"), webhook)),
		policyOf("P5", "Whole", 0, rule(10, user("U1"))),
	)
	p := w.plan()
	for id, says := range map[string]string{
		"P1": `schedules without a verified active destination: "SCHED1".`,
		"P2": `targets of a type this tool does not know: "webhook".`,
		"P3": `users that are not among the PagerDuty users the plan read: "U9".`,
		"P4": `schedules without a verified active destination: "SCHED2"; users that are not among the PagerDuty users the plan read: "U9"; targets of a type this tool does not know: "webhook".`,
	} {
		if got := p.manual(id); !strings.Contains(got, says) || p.codes(id) != "manual_task:target_not_migrated" {
			t.Errorf("%s: %s, %s", id, got, p.codes(id))
		}
		if got := p.text(id, "target_not_migrated"); !strings.Contains(got, says) || !strings.Contains(got, "by hand") {
			t.Errorf("%s: the task: %s", id, got)
		}
	}
	if it := p.item("P5"); it.Action != review.Create || fmt.Sprint(it.DependsOn) != "[users/U1]" {
		t.Errorf("P5 is planned as %s after %v", it.Action, it.DependsOn)
	}
}

// A JSM escalation holds at most 50 rules, and a rule notifies one user, so
// a policy whose rules notify many users spreads into more rules than it
// has. One that passes the limit is left to the operator whole: cut to fit,
// it would stop notifying where the policy carries on.
func TestAPolicyThatSpreadsIntoTooManyRulesIsNotMigrated(t *testing.T) {
	w := newWorld(t)
	nine := make([]map[string]any, 9)
	for i := range nine {
		id := fmt.Sprintf("U%d", i+1)
		w.known(id)
		nine[i] = user(id)
	}
	oneEach := func(n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = rule(1, user("U1"))
		}
		return out
	}
	fanOut := make([]map[string]any, 6)
	for i := range fanOut {
		fanOut[i] = rule(1, nine...)
	}
	w.policies(
		policyOf("P1", "Fifty", 0, oneEach(50)...),
		policyOf("P2", "Fifty-one", 0, oneEach(51)...),
		policyOf("P3", "Fan out", 0, fanOut...),
	)
	p := w.plan()
	if got := len(p.create("P1").Rules); got != 50 {
		t.Errorf("P1 is created with %d rules", got)
	}
	for id, n := range map[string]int{"P2": 51, "P3": 54} {
		says := fmt.Sprintf("spreads into %d rules in JSM", n)
		if got := p.manual(id); !strings.Contains(got, says) || !strings.Contains(got, "holds at most 50") || p.codes(id) != "manual_task:too_many_rules" {
			t.Errorf("%s: %s, %s", id, got, p.codes(id))
		}
	}
}

// A team holds at most 300 escalations. Every policy without a PagerDuty
// team goes to the one team the operator names, so the plan counts what the
// team holds and what it adds to it, and leaves the policy that finds no
// room to the operator before apply does.
func TestATeamThatIsFullTakesNoMoreEscalations(t *testing.T) {
	w := newWorld(t)
	w.step.JSMPlan, w.step.OwnerTeam = "free", "team-1"
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
	held := make([]map[string]any, 299)
	for i := range held {
		held[i] = map[string]any{"id": fmt.Sprintf("E%d", i), "name": fmt.Sprintf("Held %d", i)}
	}
	w.escalations("team-1", held...)
	w.known("U1")
	w.policies(
		// A policy that is left for another reason takes no room.
		policyOf("P1", "Not migrated anyway", 0, rule(10, schedule("SCHED1"))),
		policyOf("P2", "First", 0, rule(10, user("U1"))),
		policyOf("P3", "Second", 0, rule(10, user("U1"))),
	)
	p := w.plan()
	if p.codes("P1") != "manual_task:target_not_migrated" {
		t.Errorf("P1: %s", p.codes("P1"))
	}
	if got := p.create("P2"); got.Team != "team-1" {
		t.Errorf("P2: %+v", got)
	}
	if got := p.manual("P3"); !strings.Contains(got, `The Atlassian team "team-1" holds 300 escalations`) || p.codes("P3") != "manual_task:team_full" {
		t.Errorf("P3: %s, %s", got, p.codes("P3"))
	}
	if got := p.text("P3", "team_full"); !strings.Contains(got, "--escalation-owner-team") {
		t.Errorf("P3: the task: %s", got)
	}
}

// What a JSM escalation cannot hold leaves the policy to the operator: a
// rule later than a day, a way of assigning incidents the step does not
// know, and a repeat JSM does not take. Every reason is given, not only the
// first.
func TestAPolicyJSMCannotHoldIsNotMigrated(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	odd := rule(5, user("U1"), schedule("SCHED1"))
	odd["escalation_rule_assignment_strategy"] = "least_busy"
	w.policies(
		policyOf("P1", "A day", 0, rule(1000, user("U1")), rule(440, user("U1")), rule(5, user("U1"))),
		policyOf("P2", "Over a day", 0, rule(1000, user("U1")), rule(441, user("U1")), rule(5, user("U1"))),
		policyOf("P3", "Odd", 0, rule(5, user("U1")), odd),
		policyOf("P4", "Many loops", 21, rule(5, user("U1"))),
		policyOf("P5", "No wait", 3, rule(5, user("U1")), rule(0, user("U1"))),
		policyOf("P6", "Everything", 21, rule(1441, user("U1")), odd),
	)
	p := w.plan()
	if got := p.create("P1").Rules; !slices.Equal(got, []rulePayload{{User: "U1"}, {Delay: 1000, User: "U1"}, {Delay: 1440, User: "U1"}}) {
		t.Errorf("P1: %+v", got)
	}
	for _, tc := range []struct{ id, codes, says string }{
		{"P2", "manual_task:delay_over_a_day", "Escalation rule 3 is reached 1441 minutes after the incident, and a JSM escalation rule waits at most 1440."},
		{"P3", "manual_task:strategy_unknown manual_task:target_not_migrated", "the targets of escalation rule 2 is one this tool does not know"},
		{"P4", "manual_task:repeat_unsupported", "PagerDuty repeats the policy 21 times"},
		{"P5", "manual_task:repeat_unsupported", "last escalation rule has no delay"},
		{"P6", "manual_task:delay_over_a_day manual_task:repeat_unsupported manual_task:strategy_unknown manual_task:target_not_migrated", "Escalation rule 2 is reached 1441 minutes"},
	} {
		if got := p.manual(tc.id); !strings.HasPrefix(got, "Not migrated. ") || !strings.Contains(got, tc.says) || p.codes(tc.id) != tc.codes {
			t.Errorf("%s: %s, %s", tc.id, got, p.codes(tc.id))
		}
	}
	for _, says := range []string{"escalation rule 2 is one this tool does not know", "21 times", `"SCHED1"`} {
		if got := p.manual("P6"); !strings.Contains(got, says) {
			t.Errorf("P6 does not say %q: %s", says, got)
		}
	}
}

// A policy PagerDuty gave without a part of it is reported with what it
// lacks, and the policies around it are planned as they are.
func TestAnUnreadablePolicyIsReported(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	// A policy whose team has no ID is not planned as one without a team.
	noTeam := policyOf("P3", "No team ID", 0, rule(10, user("U1")))
	noTeam["teams"] = []any{map[string]any{"type": "team_reference"}}
	w.policies(
		map[string]any{"id": "P1", "name": "No count", "escalation_rules": []any{rule(10, user("U1"))}},
		policyOf("P2", "Whole", 0, rule(10, user("U1"))),
		noTeam,
	)
	p := w.plan()
	for id, lacks := range map[string]string{"P1": noLoops, "P3": noTeamID} {
		if got := p.manual(id); got != "Not migrated. "+lacks || p.codes(id) != "manual_task:policy_unreadable" {
			t.Errorf("%s: %s, %s", id, got, p.codes(id))
		}
	}
	if it := p.item("P2"); it.Action != review.Create {
		t.Errorf("P2 is planned as %s", it.Action)
	}
	// P3 has a team, so it is not counted among those without one.
	if got := p.text("", "escalations_teamless"); !strings.HasPrefix(got, "2 escalation policies have no PagerDuty team") {
		t.Errorf("the note: %s", got)
	}
}

// What a policy lacks does not hide what else keeps it from being migrated,
// where that shows without the missing part: a target that is not migrated,
// and a way of assigning incidents the step does not know. Nothing is said
// from its delays, one of which is missing.
func TestAnUnreadablePolicySaysWhatElseIsNotMigrated(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	odd := rule(2000, schedule("SCHED1"))
	odd["escalation_rule_assignment_strategy"] = "least_busy"
	w.policies(policyOf("P1", "Half read", 0, map[string]any{"targets": []any{user("U1")}}, odd, rule(5, user("U1"))))
	p := w.plan()
	if got := p.codes("P1"); got != "manual_task:policy_unreadable manual_task:strategy_unknown manual_task:target_not_migrated" {
		t.Errorf("P1: %s", got)
	}
	got := p.manual("P1")
	for _, says := range []string{noDelay, "escalation rule 2 is one this tool does not know", `"SCHED1"`} {
		if !strings.Contains(got, says) {
			t.Errorf("P1 does not say %q: %s", says, got)
		}
	}
	if !strings.HasPrefix(got, "Not migrated. "+noDelay) {
		t.Errorf("P1 does not start with what it lacks: %s", got)
	}
}

// A name the escalation keeps can be one the plan's texts cannot show,
// because the filter that redacts them catches more than the screen a name
// must pass. The escalation is planned under the name all the same, and a
// text says where the name is, not that it is withheld.
func TestANameATextCannotShowIsKept(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(
		policyOf("P1", "Basic Escalation", 0, rule(10, user("U1"))),
		policyOf("P2", "Escalate to: Tier 2", 0, rule(10, user("U1"))),
		policyOf("P3", "Basic Escalation", 0, rule(10, user("U1"))),
	)
	p := w.plan()
	texts := map[string]string{"P3, the note": p.text("P3", "name_changed")}
	for id, name := range map[string]string{"P1": "Basic Escalation", "P2": "Escalate to: Tier 2", "P3": "Basic Escalation (P3)"} {
		it := p.item(id)
		if got := p.create(id).Name; it.Action != review.Create || got != name {
			t.Errorf("%s is planned as %s under the name %q", id, it.Action, got)
		}
		texts[id] = it.Summary
	}
	for what, text := range texts {
		if !strings.Contains(text, unshown) || strings.Contains(text, "withheld") || strings.Contains(text, "Basic") || strings.Contains(text, "Tier") {
			t.Errorf("%s: %s", what, text)
		}
	}
}

// The name is chosen when the plan is made: free among the site's
// escalations, whoever owns them, and among the policies planned before.
// Names are compared exactly, and a policy that is not migrated takes none.
func TestTheNameIsFixedAtPlanTime(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
	w.escalations("", map[string]any{"id": "E1", "name": "Platform"})
	w.escalations("team-1", map[string]any{"id": "E2", "name": "Database"})
	long := strings.Repeat("n", 120)
	w.policies(
		policyOf("P01", "Platform", 0, rule(10, user("U1"))),
		policyOf("P02", "Database", 0, rule(10, user("U1"))),
		policyOf("P03", "Payments", 0, rule(10, user("U1"))),
		policyOf("P04", "Payments", 0, rule(10, user("U1"))),
		policyOf("P05", "Recipients", 0, rule(10, user("U1"))),
		policyOf("P06", long, 0, rule(10, user("U1"))),
		policyOf("P07", "platform", 0, rule(10, user("U1"))),
		policyOf("P08", "Standby", 0, rule(10, schedule("SCHED1"))),
		policyOf("P09", "Standby", 0, rule(10, user("U1"))),
		policyOf("P10", "Page +1 415 555 0123", 0, rule(10, user("U1"))),
		policyOf("P11", "", 0, rule(10, user("U1"))),
	)
	p := w.plan()
	for _, tc := range []struct{ id, name, says string }{
		{"P01", "Platform (P01)", "is on the site already"},
		{"P02", "Database (P02)", "is on the site already"},
		{"P03", "Payments", ""},
		{"P04", "Payments (P04)", "is planned for another policy"},
		{"P05", "Recipients (P05)", "JSM takes no escalation named"},
		{"P06", long[:100], "so it is cut there"},
		{"P07", "platform", ""},
		{"P09", "Standby", ""},
	} {
		if got := p.create(tc.id).Name; got != tc.name {
			t.Errorf("%s is named %q, want %q", tc.id, got, tc.name)
		}
		changed := strings.Contains(p.codes(tc.id), "information:name_changed")
		if changed != (tc.says != "") || (changed && !strings.Contains(p.text(tc.id, "name_changed"), tc.says)) {
			t.Errorf("%s: %s", tc.id, p.codes(tc.id))
		}
	}
	for _, id := range []string{"P10", "P11"} {
		if got := p.manual(id); !strings.Contains(got, "no name an escalation can take") || p.codes(id) != "manual_task:name_unusable" {
			t.Errorf("%s: %s, %s", id, got, p.codes(id))
		}
	}
	for _, m := range p.Messages {
		if strings.Contains(m.Text, "555") {
			t.Errorf("%s shows the number", m.ID())
		}
	}
}

// The description is migrated as far as JSM takes one, and not at all when
// it holds what the workspace never stores. Both are noted.
func TestTheDescriptionIsCutOrWithheld(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	described := func(id, description string) map[string]any {
		p := policyOf(id, "Policy "+id, 0, rule(10, user("U1")))
		p["description"] = description
		return p
	}
	w.policies(
		described("P1", strings.Repeat("d", 250)),
		described("P2", "Call +1 415 555 0123 at night"),
		described("P3", "Pages the platform team"),
		policyOf("P4", "Policy P4", 0, rule(10, user("U1"))),
		// Prose that only the filter of the review files reads as sensitive.
		described("P5", "Primary on-call phone: 415-555-0123"),
		described("P6", "Fallback password: hunter2secret"),
	)
	p := w.plan()
	for _, tc := range []struct{ id, description, codes string }{
		{"P1", strings.Repeat("d", 200), "information:description_cut information:unused"},
		{"P2", "", "information:description_withheld information:unused"},
		{"P3", "Pages the platform team", "information:unused"},
		{"P4", "", "information:unused"},
		{"P5", "", "information:description_withheld information:unused"},
		{"P6", "", "information:description_withheld information:unused"},
	} {
		if got := p.create(tc.id).Description; got != tc.description || p.codes(tc.id) != tc.codes {
			t.Errorf("%s: %q, %s", tc.id, got, p.codes(tc.id))
		}
	}
	if got := p.text("P5", "description_withheld"); !strings.Contains(got, "reads as holding sensitive data") {
		t.Errorf("the note: %s", got)
	}
	if got := string(p.item("P4").Payload); strings.Contains(got, "description") {
		t.Errorf("P4 is planned with a description: %s", got)
	}
}

// The plan screens a description again and does not rely on the read having
// done so: a snapshot can hold one that an earlier read let through.
func TestThePlanScreensADescriptionTheSnapshotHolds(t *testing.T) {
	p := &planner{uses: map[string][]service{}}
	c := choice{create: payload{Name: "Primary"}}
	p.describe(policy{ID: "P1", Name: "Primary", Description: "Fallback password: hunter2secret"}, spread{}, &c)
	if c.create.Description != "" {
		t.Errorf("the escalation is planned with the description %q", c.create.Description)
	}
	if !slices.ContainsFunc(c.notes, func(m messages.Message) bool { return m.Code == "description_withheld" }) {
		t.Errorf("notes %+v", c.notes)
	}
}

// With the site's escalations not read in full, a name that looks free may
// be taken and a team that looks absent may be there, so nothing is planned
// for writing. A policy that is not migrated for a reason of its own still
// says so.
func TestAnIncompleteJSMReadPlansNoWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		team   string
		status int
	}{
		{"a team's escalations are not listed", "team-1", http.StatusForbidden},
		// A team's list is read on every site, so one the site's plan does not
		// include is a failed read too, and the plan carries its blocker.
		{"the site's plan does not include a team's list", "team-1", http.StatusPaymentRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.known("U1")
			w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
			w.site.Fail(http.MethodGet, w.escalationsPath(tc.team), jsmfake.Fault{Status: tc.status})
			w.policies(
				policyOf("P1", "Primary", 0, rule(10, user("U1"))),
				policyOf("P2", "Standby", 0, rule(10, schedule("SCHED1"))),
			)
			p := w.plan()
			unread(t, p.target)
			if got := p.manual("P1"); got != "JSM escalations were not read in full. Plan again." || p.codes("P1") != "" {
				t.Errorf("P1: %s, %s", got, p.codes("P1"))
			}
			if got := p.manual("P2"); !strings.HasPrefix(got, "Not migrated.") || p.codes("P2") != "manual_task:target_not_migrated" {
				t.Errorf("P2: %s, %s", got, p.codes("P2"))
			}
			if got := p.codes(""); got != "information:escalations_settings_not_migrated" {
				t.Errorf("the step's messages: %s", got)
			}
		})
	}
}

// What the migration changes about a policy it creates an escalation for is
// noted on its item, and what it leaves out of every policy once.
func TestNotes(t *testing.T) {
	w := newWorld(t)
	w.known("U1", "U2")
	inTurn := rule(5, user("U1"), user("U2"))
	inTurn["escalation_rule_assignment_strategy"] = "round_robin"
	alone := rule(5, user("U1"))
	alone["escalation_rule_assignment_strategy"] = map[string]any{"type": "round_robin"}
	w.policies(
		policyOf("P1", "Unused", 0, rule(5, user("U1"))),
		policyOf("P2", "Used", 0, rule(5, user("U1"))),
		policyOf("P3", "In turn", 0, alone, inTurn, rule(5, user("U2")), inTurn),
	)
	s1 := uses("S1", "P2")
	s1["incident_urgency_rule"] = map[string]any{"type": "constant", "urgency": "low"}
	s1["acknowledgement_timeout"] = 1800
	s2 := uses("S2", "P2")
	s2["auto_resolve_timeout"], s2["status"] = 14400, "disabled"
	s5 := uses("S5", "P2")
	s5["incident_urgency_rule"] = map[string]any{"type": "constant", "urgency": "severity_based"}
	s6 := uses("S6", "P2")
	s6["support_hours"] = map[string]any{"start_time": "09:00:00"}
	w.services(s1, s2, uses("S3", "P3"), s5, s6)
	p := w.plan()

	if got := p.codes("P1"); got != "information:unused" {
		t.Errorf("P1: %s", got)
	}
	if got := p.codes("P2"); got != "information:service_settings" {
		t.Errorf("P2: %s", got)
	}
	if got := p.text("P2", "service_settings"); !strings.Contains(got,
		`low urgency on "S1"; urgency by severity on "S5"; support hours on "S6"; an acknowledgement timeout on "S1"; auto-resolve on "S2".`) {
		t.Errorf("the settings: %s", got)
	}
	if got := p.codes("P3"); got != "information:round_robin" {
		t.Errorf("P3: %s", got)
	}
	// A level with one target is carried over as it is, so it is not named.
	if got := p.text("P3", "round_robin"); !strings.Contains(got, "reaches escalation rules 2, 4 ") || !strings.Contains(got, "provisional") {
		t.Errorf("the round robin note: %s", got)
	}
	if got := p.create("P3").Rules; !slices.Equal(got, []rulePayload{
		{User: "U1"}, {Delay: 5, User: "U1"}, {Delay: 5, User: "U2"},
		{Delay: 10, User: "U2"}, {Delay: 15, User: "U1"}, {Delay: 15, User: "U2"},
	}) {
		t.Errorf("P3 notifies %+v", got)
	}
	if got := p.codes(""); got != "information:escalations_settings_not_migrated information:escalations_teamless warning:escalations_round_robin" {
		t.Errorf("the step's messages: %s", got)
	}
	if got := p.text("", "escalations_teamless"); !strings.HasPrefix(got, "3 escalation policies have no PagerDuty team.") {
		t.Errorf("the note: %s", got)
	}

	// A service PagerDuty gave without its policy may use any of them.
	w.services(s1, s2, uses("S3", "P3"), map[string]any{"id": "S4"})
	if got := w.plan().codes("P1"); got != "" {
		t.Errorf("P1 with a service that names no policy: %s", got)
	}
}

// A round robin rule with more than one target makes the escalation notify
// more people than the policy does. The operator accepts that before apply:
// once for the plan, and only where the plan writes such an escalation.
func TestARoundRobinRuleThatNotifiesMoreIsAcceptedOnce(t *testing.T) {
	inTurn := func(targets ...map[string]any) map[string]any {
		r := rule(5, targets...)
		r["escalation_rule_assignment_strategy"] = "round_robin"
		return r
	}
	warnings := func(p planned) string {
		var ids []string
		for _, m := range p.Messages {
			if m.Class == messages.Warning {
				ids = append(ids, m.ID())
			}
		}
		return strings.Join(ids, " ")
	}
	w := newWorld(t)
	w.known("U1", "U2")
	exact := []map[string]any{
		policyOf("P3", "One in turn", 0, inTurn(user("U1"))),
		policyOf("P4", "Everyone", 0, rule(5, user("U1"), user("U2"))),
		policyOf("P5", "In turn, not migrated", 0, inTurn(user("U1"), user("U2")), rule(5, schedule("SCHED1"))),
	}
	w.policies(append(exact,
		policyOf("P1", "In turn", 0, inTurn(user("U1"), user("U2"))),
		policyOf("P2", "In turn later", 0, rule(5, user("U1")), inTurn(user("U1"), user("U2"))),
	)...)
	p := w.plan()
	if got := warnings(p); got != "escalations_round_robin" {
		t.Fatalf("the warnings: %q", got)
	}
	got := p.text("", "escalations_round_robin")
	if !strings.HasPrefix(got, "2 policies become escalations that notify every target of a rule") || !strings.Contains(got, `than in PagerDuty: "P1", "P2". `) || !strings.Contains(got, "provisional") {
		t.Errorf("the warning: %s", got)
	}
	for _, id := range []string{"P3", "P4", "P5"} {
		if strings.Contains(got, id) {
			t.Errorf("the warning names %s, which notifies no more people: %s", id, got)
		}
	}
	// Each policy still says which of its rules it is about.
	if got := p.codes("P2"); got != "information:round_robin information:unused" {
		t.Errorf("P2: %s", got)
	}

	// A plan that writes no escalation has nothing to accept.
	w.step.UsersVerified = false
	if got := warnings(w.plan()); got != "" {
		t.Errorf("a review-only plan warns: %s", got)
	}
	w.step.UsersVerified = true
	w.policies(exact...)
	if got := warnings(w.plan()); got != "" {
		t.Errorf("a plan without such a rule warns: %s", got)
	}
	w.policies(policyOf("P1", "In turn", 0, inTurn(user("U1"), user("U2"))))
	if got := w.plan().text("", "escalations_round_robin"); !strings.HasPrefix(got, "1 policy becomes an escalation that notifies every target of a rule") {
		t.Errorf("the warning for one policy: %s", got)
	}
}
