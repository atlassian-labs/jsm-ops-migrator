package teamdefaults

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	teamsapi "github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/teams"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/teams"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

const (
	teamPath     = "/v1/teams/team-1"
	defaultPath  = teamPath + "/routing-rules/rule-1"
	escPath      = teamPath + "/escalations/esc-orig"
	schedulePath = "/v1/schedules/sch-orig"
	newPath      = teamPath + "/escalations/esc-new"
)

// The earlier steps supply just one team and a user-only policy. Their
// real Apply methods must produce the evidence used by a later plan.
type upstream struct {
	run.Step
	name  string
	world *fixture
}

func (s upstream) Name() string { return s.name }
func (s upstream) Read(_ context.Context, side review.Side, w *discover.Writer) error {
	if side != review.JSM || !s.world.created {
		return nil
	}
	switch s.name {
	case "teams":
		return w.Put("team", "team-1", map[string]any{"Name": "Platform", "Operations": true})
	case "escalations":
		for id, name := range map[string]string{"esc-orig": "Platform_escalation", "esc-new": "Primary"} {
			if id == "esc-orig" && s.world.escGone {
				continue
			}
			if err := w.Put("escalation", id, escalation{Name: name, Team: "team-1", Enabled: true}); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s upstream) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	var items []review.Item
	switch s.name {
	case "users":
		items = []review.Item{{Key: "users/P1", Action: review.Verify, PagerDuty: &review.Ref{Type: "user", ID: "P1"}}}
	case "teams":
		items = []review.Item{{Key: "teams/T1", Action: review.Map, PagerDuty: &review.Ref{Type: "team", ID: "T1"}, JSM: &review.Ref{Type: "team", ID: "team-1"}}}
		if !s.world.created {
			items = append(items, review.Item{Key: "teams/T1/operations", Action: review.Create, DependsOn: []string{"teams/T1"}, Payload: json.RawMessage(`{}`)})
		}
	case "escalations":
		it := review.Item{Key: "escalations/EP", Action: review.Map, PagerDuty: &review.Ref{Type: "escalation_policy", ID: "EP"}, JSM: &review.Ref{Type: "escalation", ID: "esc-new"}}
		if !s.world.created {
			it.Action, it.JSM, it.DependsOn = review.Create, nil, []string{"teams/T1", "teams/T1/operations", "users/P1"}
			it.Payload = json.RawMessage(`{"name":"Primary","team_of":"T1","rules":[{"user":"P1","delay":0}],"jsm_plan":"standard"}`)
		}
		items = []review.Item{it}
	}
	return run.Planned{Items: items}, nil
}

func (s upstream) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	if s.name == "users" {
		return run.Outcome{JSM: &review.Ref{Type: "user", ID: s.world.account}}, nil
	}
	return s.Step.Apply(ctx, it, deps)
}

type fixture struct {
	t                              *testing.T
	site                           *jsmfake.Fake
	engine                         *run.Engine
	account, target                string
	created, escGone, scheduleGone bool
	stale, lose                    string
	nextRouteDelay                 time.Duration
}

func (f *fixture) plan() *run.PlanVersion {
	f.t.Helper()
	ctx := f.t.Context()
	pd, err := f.engine.Read(ctx, review.PagerDuty)
	if err != nil {
		f.t.Fatal(err)
	}
	jsm, err := f.engine.Read(ctx, review.JSM)
	if err != nil {
		f.t.Fatal(err)
	}
	v, err := f.engine.Plan(ctx, pd, jsm)
	if err != nil {
		f.t.Fatal(err)
	}
	return v.Version
}
func (f *fixture) apply(v *run.PlanVersion) review.Run {
	f.t.Helper()
	res, err := f.engine.Apply(f.t.Context(), v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now()})
	if err != nil {
		f.t.Fatal(err)
	}
	return res.Record
}

func setup(t *testing.T) *fixture {
	t.Helper()
	const site = "acme.atlassian.net"
	f := &fixture{t: t, account: "account-1", target: "esc-orig"}
	f.site = jsmfake.New(t, jsmfake.Account{CloudID: "cloud-1", Site: site, OrgID: "org-1", Email: "operator@example.com", Token: "atl-test-value-1234"})
	f.routes()
	ws, err := store.OpenWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), ws, testkit.NewMemoryKeyProvider(), store.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := ops.New(f.site.Client(), "cloud-1")
	ts := teams.Step{Ops: c, Teams: teamsapi.New(f.site.Client(), site, "org-1", "cloud-1"), Operator: func(context.Context) (string, error) { return "account-1", nil }, Migrate: true, UsersVerified: true}
	f.engine = &run.Engine{Store: st, Workspace: ws, Steps: []run.Step{
		upstream{nil, "users", f}, upstream{ts, "teams", f}, upstream{escalations.Step{Ops: c}, "escalations", f}, Step{Teams: ts},
	}, Accounts: map[review.Side]review.MigrationAccount{review.PagerDuty: {ID: "example.pagerduty.com"}, review.JSM: {ID: "cloud-1", OrgID: "org-1"}}}
	r := f.apply(f.plan())
	for _, e := range r.Entries {
		if e.State != review.Done {
			t.Fatalf("setup %+v", e)
		}
	}
	if !f.created {
		t.Fatal("no created policy")
	}
	return f
}

func (f *fixture) routes() {
	site := f.site
	path := site.OpsPath
	site.List("POST", site.TeamsPath("/teams/team-1/members"), "results", []any{map[string]string{"accountId": "account-1"}})
	site.Answer("POST", path(teamPath+"/enable-ops"), 202, map[string]string{"requestId": "req-1"})
	site.Answer("GET", path(teamPath+"/requests/req-1"), 200, map[string]string{"status": "successful"})
	site.Answer("GET", path("/v1/users/contacts"), 200, map[string]any{"values": []any{}})
	site.Answer("GET", path("/v1/teams"), 200, []any{map[string]string{"teamId": "team-1"}})
	for _, p := range []string{"/v1/integrations", "/v1/syncs", "/v1/alerts/policies", "/v1/maintenances", "/v1/escalations", teamPath + "/policies", teamPath + "/maintenances", schedulePath + "/overrides"} {
		site.List("GET", path(p), "values", []any{})
	}
	current := func() any {
		return json.RawMessage(fmt.Sprintf(`{"id":"rule-1","isDefault":true,"order":0,"timezone":"UTC","criteria":{"type":"match-all"},"notify":{"type":"escalation","id":%q}}`, f.target))
	}
	original := json.RawMessage(`{"id":"esc-orig","name":"Platform_escalation","enabled":true,"rules":[
 {"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"schedule","id":"sch-orig"}},
 {"condition":"if-not-acked","notifyType":"next","delay":5,"recipient":{"type":"schedule","id":"sch-orig"}},
 {"condition":"if-not-acked","notifyType":"all","delay":10,"recipient":{"type":"team","id":"team-1"}}]}`)
	newEsc := json.RawMessage(`{"id":"esc-new","name":"Primary","enabled":true,"rules":[{"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"user","id":"account-1"}}]}`)
	schedule := json.RawMessage(`{"id":"sch-orig","teamId":"team-1","name":"Platform_schedule1","timezone":"UTC","enabled":true}`)
	site.List("GET", path(schedulePath+"/rotations"), "values", []any{json.RawMessage(`{"id":"rot-1","name":"Rotation1","type":"weekly","length":1,"startDate":"2026-01-05T00:00:00Z","participants":[{"type":"user","id":"account-1"}]}`)})
	page := func(items ...any) (int, any) {
		return 200, map[string]any{"values": append([]any{}, items...), "links": map[string]string{}}
	}
	site.AnswerWith("GET", path(teamPath+"/routing-rules"), func(url.Values) (int, any) { return page(current()) })
	site.AnswerWith("GET", path(defaultPath), func(url.Values) (int, any) {
		time.Sleep(f.nextRouteDelay)
		f.nextRouteDelay = 0
		if f.stale == defaultPath && f.target == "esc-new" {
			return 403, nil
		}
		return 200, current()
	})
	site.AnswerWith("GET", path(escPath), func(url.Values) (int, any) {
		if f.escGone && f.stale != escPath {
			return 404, nil
		}
		return 200, original
	})
	site.AnswerWith("GET", path(schedulePath), func(url.Values) (int, any) {
		if f.scheduleGone && f.stale != schedulePath {
			return 404, nil
		}
		return 200, schedule
	})
	site.Answer("GET", path(newPath), 200, newEsc)
	site.AnswerWith("GET", path(teamPath+"/escalations"), func(url.Values) (int, any) {
		if f.escGone {
			return page(newEsc)
		}
		return page(original, newEsc)
	})
	site.AnswerWith("GET", path("/v1/schedules"), func(url.Values) (int, any) {
		if f.scheduleGone {
			return page()
		}
		return page(schedule)
	})
	site.AnswerWith("POST", path(teamPath+"/escalations"), func(url.Values) (int, any) {
		f.created = true
		return 201, newEsc
	})
	for _, p := range []string{defaultPath, escPath, schedulePath} {
		method := http.MethodDelete
		if p == defaultPath {
			method = http.MethodPatch
		}
		site.AnswerWith(method, path(p), func(url.Values) (int, any) {
			switch p {
			case defaultPath:
				f.target = "esc-new"
			case escPath:
				f.escGone = true
			case schedulePath:
				f.scheduleGone = true
			}
			if p == f.lose {
				return 503, nil
			}
			return 200, map[string]bool{"ok": true}
		})
	}
}

func (f *fixture) writes() []string {
	f.t.Helper()
	var writes []string
	for _, req := range f.site.Requests() {
		switch req.Method {
		case "PATCH":
			var body map[string]map[string]string
			if json.Unmarshal(req.Body, &body) != nil || len(body) != 1 || len(body["notify"]) != 2 || body["notify"]["type"] != "escalation" || body["notify"]["id"] != "esc-new" {
				f.t.Fatalf("unexpected patch %s", req.Body)
			}
		case "DELETE":
			if len(req.Body) != 0 {
				f.t.Fatalf("unexpected delete body %s", req.Body)
			}
		default:
			continue
		}
		writes = append(writes, strings.TrimPrefix(req.Path, f.site.OpsPath("")))
	}
	return writes
}
func (f *fixture) review(choice string) *run.PlanVersion {
	f.t.Helper()
	f.engine.ChooseDefault = func(_ context.Context, r run.DefaultReview) (string, error) {
		if !strings.Contains(r.Team, "Platform") || len(r.Options) != 1 || r.Options[0].Policy != "EP" || !r.Options[0].Recommended {
			f.t.Fatalf("invalid review %+v", r)
		}
		return choice, nil
	}
	v := f.plan()
	if len(f.writes()) != 0 {
		f.t.Fatal("plan sent a change")
	}
	if choice != "" {
		if len(v.Plan.Items) < 3 {
			f.t.Fatalf("short plan %+v", v.Plan.Items)
		}
		last := v.Plan.Items[len(v.Plan.Items)-3:]
		if last[0].Action != review.Update || last[1].Action != review.Delete || last[2].Action != review.Delete {
			f.t.Fatalf("missing cleanup: %+v", v.Plan.Items)
		}
	}
	return v
}
func TestCleanupThroughReviewedPlan(t *testing.T) {
	f := setup(t)
	for _, v := range []*run.PlanVersion{f.plan(), f.review("")} {
		if last := v.Plan.Items[len(v.Plan.Items)-1]; last.Key != "team_defaults/T1" || last.Action != review.Skip {
			t.Fatalf("unapproved change %+v", last)
		}
	}
	v := f.review("EP")
	r := f.apply(v)
	if !slices.Equal(f.writes(), []string{defaultPath, escPath, schedulePath}) || r.State != review.Completed {
		t.Fatalf("writes %v, run %+v", f.writes(), r)
	}
	for _, e := range r.Entries[len(r.Entries)-3:] {
		if e.State != review.Done || e.Attempts != 1 {
			t.Errorf("unexpected result %+v", e)
		}
	}
	for _, it := range f.plan().Plan.Items {
		if it.Step() == "team_defaults" {
			t.Errorf("already completed cleanup offered again: %s", it.Summary)
		}
	}
}

func TestCleanupRechecksCoverageAfterRoutingRead(t *testing.T) {
	f := setup(t)
	items := f.review("EP").Plan.Items
	c := ops.New(f.site.Client(), "cloud-1")
	step := Step{Teams: teams.Step{Ops: c}}
	a, err := step.decode(items[len(items)-3])
	if err != nil {
		t.Fatal(err)
	}

	// Use a real creation receipt for a policy whose only recipient is a schedule.
	key := schedules.RecipientKey("1")
	deps := run.Results{
		"teams/T1": {State: review.Done, JSM: &review.Ref{Type: "team", ID: "team-1"}},
		key:        {State: review.Done, JSM: &review.Ref{Type: "staged_schedule", ID: "J1"}, LastCoverageEnd: time.Now().Add(time.Hour)},
	}
	f.site.Answer("GET", f.site.OpsPath("/v1/schedules/J1"), 200, json.RawMessage(`{"id":"J1","name":"On call","timezone":"UTC","enabled":true,"description":"Staged by jsm-ops-migrator from PagerDuty schedule 1"}`))
	policy := json.RawMessage(`{"id":"esc-new","name":"Primary","enabled":true,"rules":[{"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"schedule","id":"J1"}}]}`)
	f.site.Answer("POST", f.site.OpsPath(teamPath+"/escalations"), 201, policy)
	const delay = 2 * time.Second
	f.site.AnswerWith("GET", f.site.OpsPath(newPath), func(url.Values) (int, any) {
		// Delay only the final routing read, after the recipient check.
		f.nextRouteDelay = delay
		return 200, policy
	})
	created, err := (escalations.Step{Ops: c}).Apply(t.Context(), review.Item{
		Action: review.Create, DependsOn: []string{key},
		Payload: json.RawMessage(`{"name":"Primary","team":"team-1","rules":[{"schedule":"1"}],"schedules":{"1":{"ID":"J1","Name":"On call","Zone":"UTC"}},"jsm_plan":"standard"}`),
	}, deps)
	if err != nil || created.JSM == nil {
		t.Fatalf("creating replacement: %+v, %v", created, err)
	}
	deps["escalations/EP"] = run.Result{State: review.Done, JSM: created.JSM}
	o := option{policy: "EP", checks: []string{key}, schedules: map[string]schedules.Recipient{"1": {ID: "J1", Name: "On call", Zone: "UTC"}}}
	if err := json.Unmarshal(created.Receipt, &o.target); err != nil {
		t.Fatal(err)
	}
	items, err = confirmed(enabledTeam{source: "T1", defaults: a.Defaults}, []option{o}, "EP")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		paths := []string{defaultPath, escPath, schedulePath}
		for i, item := range items {
			apply := func(remaining time.Duration) run.Outcome {
				t.Helper()
				start := time.Now()
				result := deps[key]
				result.LastCoverageEnd = start.Add(remaining)
				deps[key] = result
				out, err := step.Apply(t.Context(), item, deps)
				if err != nil || time.Since(start) != delay {
					t.Fatalf("%s: expected delayed routing read, got %+v, %v", item.Key, out, err)
				}
				return out
			}
			for _, remaining := range []time.Duration{time.Second, delay} {
				out := apply(remaining)
				if !out.Declined || len(out.Messages) == 0 || !strings.Contains(out.Messages[0].Text, "coverage") || !slices.Equal(f.writes(), paths[:i]) {
					t.Fatalf("%s: expired coverage, writes %v, outcome %+v", item.Key, f.writes(), out)
				}
			}
			out := apply(delay + time.Second)
			if out.JSM == nil || !slices.Equal(f.writes(), paths[:i+1]) {
				t.Fatalf("%s: valid coverage, writes %v, outcome %+v", item.Key, f.writes(), out)
			}
			deps[item.Key] = run.Result{State: review.Done, JSM: out.JSM}
		}
	})
}

func TestCleanupRecoveryNeverResends(t *testing.T) {
	paths := []string{defaultPath, escPath, schedulePath}
	for i, path := range paths {
		for _, fault := range []string{"stale read", "lost response"} {
			t.Run(fault+path, func(t *testing.T) {
				f := setup(t)
				v := f.review("EP")
				if fault == "stale read" {
					f.stale = path
				} else {
					f.lose = path
				}
				r := f.apply(v)
				if f.stale != "" {
					if r.State != review.Interrupted || !slices.Equal(f.writes(), paths[:i+1]) {
						t.Fatalf("unverified write: %v, run %+v", f.writes(), r)
					}
					f.stale = ""
				}
				if r.State == review.Interrupted {
					res, err := f.engine.Resume(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					r = res.Record
				}
				if r.State != review.Completed || !slices.Equal(f.writes(), paths) {
					t.Fatalf("writes %v, run %+v", f.writes(), r)
				}
				for _, e := range r.Entries[len(r.Entries)-3:] {
					if e.State != review.Done || e.Attempts != 1 {
						t.Errorf("unexpected result %+v", e)
					}
				}
			})
		}
	}
}

func (f *fixture) alertPolicy(path string, responders ...any) {
	base := f.site.OpsPath(path)
	f.site.AnswerWith("GET", base, func(q url.Values) (int, any) {
		if q.Get("type") == "notification" {
			return 200, json.RawMessage(`{"values":[]}`)
		}
		return 200, json.RawMessage(`{"values":[{"id":"p1"}]}`)
	})
	f.site.Answer("GET", base+"/p1", 200, map[string]any{"id": "p1", "type": "ALERT", "responders": responders})
}

func TestCleanupAllowsUnrelatedPolicyResponders(t *testing.T) {
	for _, path := range []string{"/v1/alerts/policies", teamPath + "/policies"} {
		t.Run(path, func(t *testing.T) {
			f := setup(t)
			v := f.review("EP")
			f.alertPolicy(path, "Other", map[string]string{"type": "user", "id": "account-2"}, map[string]string{"type": "TEAM", "id": "team-2"})
			r := f.apply(v)
			if !slices.Equal(f.writes(), []string{defaultPath, escPath, schedulePath}) || r.State != review.Completed {
				t.Fatalf("writes %v, run %+v", f.writes(), r)
			}
		})
	}
}

func TestCleanupPreservesOnDriftOrMissingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fixture)
		writes int
	}{
		{"new user mapping", func(f *fixture) { f.account = "account-2" }, 0},
		{"recipient unavailable", func(f *fixture) { f.site.Answer("GET", f.site.OpsPath("/v1/users/contacts"), 403, nil) }, 0},
		{"rule moved", func(f *fixture) { f.target = "unrelated" }, 0},
		{"missing replacement", func(f *fixture) { f.site.Answer("GET", f.site.OpsPath(newPath), 404, nil) }, 0},
		{"changed replacement", func(f *fixture) {
			f.site.Answer("GET", f.site.OpsPath(newPath), 200, json.RawMessage(`{"id":"esc-new","enabled":true,"name":"Primary","rules":[{"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"user","id":"someone-else"}}]}`))
		}, 0},
		{"customized rotation", func(f *fixture) {
			f.site.List("GET", f.site.OpsPath(schedulePath+"/overrides"), "values", []any{map[string]string{"alias": "custom"}})
		}, 0},
		{"inaccessible policies", func(f *fixture) { f.site.Answer("GET", f.site.OpsPath(teamPath+"/policies"), 403, nil) }, 1},
		{"policy references escalation", func(f *fixture) {
			f.alertPolicy("/v1/alerts/policies", map[string]string{"type": "escalation", "id": "esc-orig"})
		}, 1},
		{"policy references schedule", func(f *fixture) {
			f.alertPolicy(teamPath+"/policies", map[string]string{"type": "schedule", "id": "sch-orig"})
		}, 2},
		{"missing responder id", func(f *fixture) {
			f.alertPolicy("/v1/alerts/policies", map[string]string{"type": "team"})
		}, 1},
		{"unknown responder type", func(f *fixture) {
			f.alertPolicy(teamPath+"/policies", map[string]string{"type": "unknown", "id": "other"})
		}, 1},
		{"dynamic responder", func(f *fixture) {
			f.alertPolicy(teamPath+"/policies", map[string]string{"type": "user", "id": "{{target}}"})
		}, 1},
		{"dynamic responder name", func(f *fixture) {
			f.alertPolicy("/v1/alerts/policies", map[string]string{"type": "team", "id": "other", "name": "{{target}}"})
		}, 1},
		{"dynamic responder string", func(f *fixture) {
			f.alertPolicy("/v1/alerts/policies", "{{target}}")
		}, 1},
		{"dynamic sync responder", func(f *fixture) {
			base := f.site.OpsPath("/v1/syncs")
			f.site.List("GET", base, "values", []any{map[string]string{"id": "sync-1"}})
			f.site.Answer("GET", base+"/sync-1", 200, map[string]any{"id": "sync-1", "type": "jira", "enabled": true})
			f.site.List("GET", base+"/sync-1/actions", "values", []any{map[string]string{"id": "action-1"}})
			f.site.Answer("GET", base+"/sync-1/actions/action-1", 200, json.RawMessage(`{"id":"action-1","type":"create","direction":"incoming","fieldMappings":{"responders":["{{target}}"]}}`))
		}, 1},
		{"policy on second page", func(f *fixture) {
			base := f.site.OpsPath("/v1/alerts/policies")
			f.site.AnswerWith("GET", base, func(q url.Values) (int, any) {
				if q.Get("offset") == "0" {
					return 200, json.RawMessage(`{"values":[{"id":"p1"}],"links":{"next":"next"}}`)
				}
				return 200, json.RawMessage(`{"values":[{"id":"p2"}],"links":{}}`)
			})
			f.site.Answer("GET", base+"/p1", 200, json.RawMessage(`{"id":"p1","type":"ALERT","responders":[]}`))
			f.site.Answer("GET", base+"/p2", 200, json.RawMessage(`{"id":"p2","type":"ALERT","responders":["Platform_schedule1"]}`))
		}, 2},
		{"malformed page", func(f *fixture) { f.site.Answer("GET", f.site.OpsPath("/v1/integrations"), 200, map[string]any{}) }, 1},
		{"another team route", func(f *fixture) {
			f.site.Answer("GET", f.site.OpsPath("/v1/teams"), 200, []any{map[string]string{"teamId": "other"}, map[string]string{"teamId": "team-1"}})
			f.site.List("GET", f.site.OpsPath("/v1/teams/other/routing-rules"), "values", []any{json.RawMessage(`{"id":"rule-2","isDefault":true,"notify":{"type":"escalation","id":"esc-orig"}}`)})
		}, 1},
		{"nested integration action", func(f *fixture) {
			base := f.site.OpsPath("/v1/integrations")
			f.site.List("GET", base, "values", []any{map[string]string{"id": "inbound"}})
			f.site.Answer("GET", base+"/inbound", 200, map[string]any{"id": "inbound", "name": "API", "type": "api", "enabled": true})
			f.site.List("GET", base+"/inbound/actions", "values", []any{map[string]string{"id": "action-1"}})
			f.site.Answer("GET", base+"/inbound/actions/action-1", 200, json.RawMessage(`{"id":"action-1","responders":[{"type":"escalation","id":"esc-orig"}]}`))
		}, 1},
		{"global escalation still uses schedule", func(f *fixture) {
			f.site.List("GET", f.site.OpsPath("/v1/escalations"), "values", []any{json.RawMessage(`{"id":"global","rules":[{"recipient":{"type":"schedule","id":"sch-orig"}}]}`)})
		}, 2},
		{"permission lost after escalation deletion", func(f *fixture) {
			f.site.AnswerWith("GET", f.site.OpsPath("/v1/integrations"), func(url.Values) (int, any) {
				if f.escGone {
					return 403, nil
				}
				return 200, map[string]any{"values": []any{}}
			})
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			v := f.review("EP")
			tc.change(f)
			r := f.apply(v)
			if !slices.Equal(f.writes(), []string{defaultPath, escPath, schedulePath}[:tc.writes]) {
				t.Fatalf("writes %v, run %+v", f.writes(), r)
			}
			for _, e := range r.Entries[len(r.Entries)-3+tc.writes:] {
				if e.State != review.Declined || len(e.Messages) == 0 || e.Attempts != 0 {
					t.Errorf("missing reason to preserve: %+v", e)
				}
			}
			if tc.writes > 0 {
				p := f.plan().Plan
				if last := p.Items[len(p.Items)-1]; last.Action != review.Skip || !strings.Contains(last.Summary, "reassigned") {
					t.Fatalf("lost partial result: %+v", last)
				}
			}
		})
	}
}
