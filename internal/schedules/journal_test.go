package schedules

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

// Use the real mapping approval, journal and resume path. Only the identity
// directory and external APIs are fakes.
type verifiedUsers struct{ run.Step }

func (verifiedUsers) Name() string                                              { return "users" }
func (verifiedUsers) Read(context.Context, review.Side, *discover.Writer) error { return nil }
func (verifiedUsers) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	var p run.Planned
	for _, id := range []string{"A", "B", "C", "D"} {
		p.Items = append(p.Items, review.Item{Key: userKey(id), Action: review.Verify, Summary: "Verify user " + id, ApprovalFor: id,
			PagerDuty: &review.Ref{Type: "user", ID: id}, UserMapping: &review.UserMapping{Decision: "map_existing", AccountID: "account-" + id}})
	}
	return p, nil
}
func (verifiedUsers) Apply(_ context.Context, it review.Item, _ run.Results) (run.Outcome, error) {
	return run.Outcome{JSM: &review.Ref{Type: "user", ID: it.UserMapping.AccountID}}, nil
}

func journalEngine(t *testing.T, clock func() time.Time, steps ...run.Step) *run.Engine {
	t.Helper()
	ws, err := store.OpenWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), ws, testkit.NewMemoryKeyProvider(), store.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &run.Engine{Store: st, Workspace: ws, Steps: steps, Now: clock,
		Accounts: map[review.Side]review.MigrationAccount{review.PagerDuty: {ID: "example.pagerduty.com"}, review.JSM: {ID: "cloud", OrgID: "org"}}}
}

func TestStageOverlappingLayersThroughJournal(t *testing.T) {
	for _, name := range []string{"resume", "excluded participant", "started before apply"} {
		t.Run(name, func(t *testing.T) {
			skip := name == "excluded participant"
			ctx := t.Context()
			src, site := pdfake.New(t, "test-key"), newSite(t)
			src.List("/schedules", "schedules", []any{reference{ID: "P1"}})
			src.List("/v3/schedules", "schedules", nil)
			serveSpringOverlap(t, src)
			path := site.OpsPath(schedulesPath)
			site.List("GET", path, "values", nil)
			now := at("2027-03-12T13:40:00Z")
			clock := func() time.Time { return now }
			s := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud"), JSMPlan: "premium", Stage: true, now: clock}
			engine := journalEngine(t, clock, verifiedUsers{}, s)
			// A destination refresh keeps the exact source proposal. A new
			// discovery window can drop elapsed weekday windows from it.
			pd, err := engine.Read(ctx, review.PagerDuty)
			if err != nil {
				t.Fatal(err)
			}
			plan := func() *run.PlanVersion {
				t.Helper()
				jsm, err := engine.Read(ctx, review.JSM)
				if err != nil {
					t.Fatal(err)
				}
				res, err := engine.Plan(ctx, pd, jsm)
				if err != nil {
					t.Fatal(err)
				}
				return res.Version
			}
			v := plan()
			if v.Calls != 8 {
				t.Fatalf("expected four verifications, schedule, two rotations and override: %+v %+v", v.Plan.Items, v.Plan.Messages)
			}
			if err := engine.CheckPlanSteps(ctx, v); err == nil {
				t.Fatal("missing approval was accepted")
			}
			var decisions []review.MappingDecision
			deps := run.Results{}
			for _, id := range []string{"A", "B", "C", "D"} {
				d := review.MappingDecision{PagerDutyID: id, Decision: "accept", AccountID: "account-" + id}
				if skip && id == "B" {
					d.Decision, d.AccountID = "skip", ""
				}
				decisions = append(decisions, d)
				deps[userKey(id)] = run.Result{State: review.Done, JSM: &review.Ref{Type: "user", ID: "account-" + id}}
			}
			if _, err := engine.SaveMappingApproval(ctx, v, "admin", decisions); err != nil {
				t.Fatal(err)
			}
			now = at("2027-03-14T15:20:00Z")
			if name == "started before apply" {
				now = at("2027-03-14T15:30:00Z")
			}
			parent := scheduleBody{ID: "S1", Name: "Support", Zone: "US/Eastern", Description: "Staged by jsm-ops-migrator from PagerDuty schedule P1", Enabled: new(bool)}
			site.Answer("POST", path, 201, parent)
			site.Answer("GET", path+"/S1", 200, parent)
			rotations := path + "/S1/rotations"
			overrides := path + "/S1/overrides"
			var saved []any
			for j, id := range []string{"R1", "R2"} {
				p, err := decode(v.Plan.Items[5+j])
				if err != nil {
					t.Fatal(err)
				}
				r := p.Rotation.body(deps)
				r.ID = id
				saved = append(saved, r)
			}
			site.Fail("POST", rotations, jsmfake.Fault{Status: 201, Body: saved[0]}, jsmfake.Fault{Status: 201, Body: saved[1]})
			site.List("GET", rotations, "values", saved)
			site.List("GET", overrides, "values", nil)
			site.Fail("POST", overrides, jsmfake.Fault{Status: 504})
			r, err := engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
			if err != nil {
				t.Fatal(err)
			}
			writes := func() []jsmfake.Request {
				var out []jsmfake.Request
				for _, req := range site.Requests() {
					if req.Method != "GET" {
						out = append(out, req)
					}
				}
				return out
			}
			calls := writes()
			if skip {
				if len(calls) != 0 || r.Record.Entries[4].State != review.Declined {
					t.Fatalf("excluded user did not block staging: %+v %+v", calls, r.Record)
				}
				return
			}
			if name == "started before apply" {
				row := r.Record.Entries[7]
				if len(calls) != 3 || row.State != review.Declined || len(row.Messages) != 1 || !strings.Contains(row.Messages[0].Text, "after enable") {
					t.Fatalf("unsafe staging: %v %+v", calls, row)
				}
				return
			}
			if r.Info.State != review.Interrupted || len(calls) != 4 {
				t.Fatalf("calls=%+v record=%+v", calls, r.Record)
			}
			for j, want := range []string{path, rotations, rotations, overrides} {
				if calls[j].Method != "POST" || calls[j].Path != want {
					t.Fatalf("write %d: %+v", j, calls[j])
				}
			}
			if !strings.Contains(string(calls[0].Body), `"enabled":false`) || strings.Contains(string(calls[0].Body), "teamId") {
				t.Fatal(string(calls[0].Body))
			}
			for j, id := range []string{"R1", "R2"} {
				if ref := r.Record.Entries[5+j].JSM; ref == nil || ref.ID != id || ref.Type != rotationKind {
					t.Fatalf("rotation receipt: %+v", ref)
				}
			}
			var day rotationBody
			if err := json.Unmarshal(calls[1].Body, &day); err != nil || day.Participants[0].ID != "account-C" || day.Restriction.Weekly[0].StartDay != "sunday" || day.Restriction.Weekly[0].StartHour != 10 {
				t.Fatal(string(calls[1].Body), err)
			}
			var made overrideBody
			if err := json.Unmarshal(calls[3].Body, &made); err != nil || !made.Start.Equal(at("2027-03-14T15:30:00Z")) || !made.End.Equal(at("2027-03-14T16:30:00Z")) || made.Responder != (responder{"user", "account-D"}) || !strings.Contains(string(calls[3].Body), `"rotationIds":null`) {
				t.Fatal(string(calls[3].Body), err)
			}
			made.Alias = "alias1"
			site.List("GET", overrides, "values", []any{made})
			now = now.Add(15 * time.Minute)
			r, err = engine.Resume(ctx)
			if err != nil || r.Info.State != review.Completed || len(writes()) != 4 {
				t.Fatalf("resume: %v %+v", err, r.Record)
			}
			if ref := r.Record.Entries[7].JSM; ref == nil || ref.ID != "alias1" {
				t.Fatalf("missing alias: %+v", ref)
			}
			site.List("GET", path, "values", []any{parent})
			v = plan()
			for _, it := range v.Plan.Items {
				if it.Step() == "schedules" && it.PagerDuty != nil && it.Action != review.Verify {
					t.Fatalf("replan: %+v %+v", it, v.Plan.Messages)
				}
			}
			site.Answer("GET", rotations+"/R1", 200, saved[0])
			site.Answer("GET", rotations+"/R2", 200, saved[1])
			site.Answer("GET", overrides+"/alias1", 200, made)
			if _, err := engine.SaveMappingApproval(ctx, v, "admin", decisions); err != nil {
				t.Fatal(err)
			}
			r, err = engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
			if err != nil || r.Info.State != review.Completed || len(writes()) != 4 || r.Record.Counts().Done != len(v.Plan.Items) {
				t.Fatalf("repeat apply: %v %+v", err, r.Record)
			}
			// Source dates keep the restriction stable as the preview advances.
			// A real edit to the staged rotation still declines dependent overrides.
			pd, err = engine.Read(ctx, review.PagerDuty)
			if err != nil {
				t.Fatal(err)
			}
			v = plan()
			if _, err := engine.SaveMappingApproval(ctx, v, "admin", decisions); err != nil {
				t.Fatal(err)
			}
			changed := saved[1].(rotationBody)
			changed.Participants = []responder{{"user", "account-D"}}
			site.Answer("GET", rotations+"/R2", 200, changed)
			r, err = engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
			if err != nil || len(writes()) != 4 || r.Record.Entries[6].State != review.Declined || r.Record.Entries[7].State != review.Declined {
				t.Fatalf("changed proposal: %v %+v", err, r.Record)
			}
		})
	}
}
