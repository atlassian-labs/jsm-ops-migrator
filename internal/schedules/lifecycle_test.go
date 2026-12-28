package schedules

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

type mappedTeam struct{ run.Step }

func (mappedTeam) Name() string                                              { return "teams" }
func (mappedTeam) Read(context.Context, review.Side, *discover.Writer) error { return nil }
func (mappedTeam) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	return run.Planned{Items: []review.Item{{Key: "teams/T", Action: review.Map, Summary: "Use existing team", PagerDuty: &review.Ref{Type: "team", ID: "T"}, JSM: &review.Ref{Type: "team", ID: "JT"}}}}, nil
}

// The higher layer masks B until the third. The override starts afterwards.
// Both reads use the original anchor, including when A has already ended.
func teamFixture() pdSchedule {
	start, change := at("2027-01-01T00:00:00Z"), at("2027-01-03T00:00:00Z")
	end := at("2029-01-01T00:00:00Z")
	makeLayer := func(id string, until time.Time) layer {
		return layer{reference: reference{id}, Start: start, End: until, Anchor: start, Turn: 86400, Users: []layerUser{{reference{id}}}, Restrictions: []restriction{},
			rendered: rendered{Entries: []entry{{start, end, reference{id}}}}}
	}
	a, b := makeLayer("A", change), makeLayer("B", time.Time{})
	a.Entries[0].End = change
	override := entry{at("2027-01-04T10:00:00Z"), at("2027-01-04T14:00:00Z"), reference{"D"}}
	return pdSchedule{ID: "S", Type: "schedule", Name: "Support", Zone: "Etc/UTC", Teams: []reference{{"T"}}, Policies: []reference{{"P"}}, Layers: []layer{a, b},
		Overrides: rendered{Entries: []entry{override}}, Final: rendered{Entries: []entry{a.Entries[0], {change, override.Start, reference{"B"}}, override, {override.End, end, reference{"B"}}}}}
}

// Four disjoint layers contribute 1,000 participant slots in the refreshed plan.
func capacityFixture(start time.Time) pdSchedule {
	f := teamFixture()
	base := f.Layers[1]
	f.Layers = nil
	for j, id := range []string{"L1", "L2", "L3", "L4"} {
		l := base
		l.ID = id
		l.Start = start.AddDate(0, 0, j)
		l.Anchor = l.Start
		end := base.Entries[0].End
		if j < 3 {
			l.End = l.Start.AddDate(0, 0, 1)
			end = l.End
		}
		l.Entries = []entry{{l.Start, end, reference{"B"}}}
		l.Users = slices.Repeat([]layerUser{{reference{"B"}}}, 250)
		f.Layers = append(f.Layers, l)
	}
	return f
}

func TestTeamScheduleLifecycle(t *testing.T) {
	for _, mode := range []string{"live", "reopened", "expired before apply", "expired on resume", "lost success"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			now := at("2027-01-01T00:00:00Z")
			clock := func() time.Time { return now }
			src, site := pdfake.New(t, "test-key"), newSite(t)
			fixture := teamFixture()
			change := fixture.Layers[0].End
			// A future assignment exercises expiry and lost receipts while
			// the generated suppression waits for the enable step.
			early := entry{change, change.Add(time.Hour), reference{"C"}}
			fixture.Overrides.Entries = append([]entry{early}, fixture.Overrides.Entries...)
			fixture.Final.Entries[1].Start = early.End
			fixture.Final.Entries = slices.Insert(fixture.Final.Entries, 1, early)
			src.Answer("/schedules/S/overrides", map[string]any{"overrides": fixture.Overrides.Entries})
			src.List("/schedules", "schedules", []any{reference{"S"}})
			src.List("/v3/schedules", "schedules", nil)
			src.Answer("/schedules/S", map[string]any{"schedule": fixture})
			path := site.OpsPath(schedulesPath)
			site.List("GET", path, "values", nil)
			step := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud"), Stage: true, now: clock}
			engine := journalEngine(t, clock, verifiedUsers{}, mappedTeam{}, &step)
			plan := func() *run.PlanVersion {
				t.Helper()
				pd, err := engine.Read(ctx, review.PagerDuty)
				if err != nil {
					t.Fatal(err)
				}
				jsm, err := engine.Read(ctx, review.JSM)
				if err != nil {
					t.Fatal(err)
				}
				got, err := engine.Plan(ctx, pd, jsm)
				if err != nil {
					t.Fatal(err)
				}
				return got.Version
			}
			apply := func(v *run.PlanVersion) review.Run {
				t.Helper()
				var decisions []review.MappingDecision
				for _, id := range []string{"A", "B", "C", "D"} {
					decisions = append(decisions, review.MappingDecision{PagerDutyID: id, Decision: "accept", AccountID: "account-" + id})
				}
				if _, err := engine.SaveMappingApproval(ctx, v, "admin", decisions); err != nil {
					t.Fatal(err)
				}
				result, err := engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
				if err != nil {
					t.Fatal(err)
				}
				return result.Record
			}
			v := plan()
			if len(v.Plan.Items) != 11 || v.Plan.Items[10].Action != review.Skip || !strings.HasSuffix(v.Plan.Items[10].Key, "/suppress") {
				t.Fatalf("expected two future overrides and a deferred suppression: %v", v.Plan.Messages)
			}
			parent := scheduleBody{ID: "J", Name: "Support", Zone: "Etc/UTC", Enabled: new(bool), Description: stagedDescription + "S", Team: "JT"}
			site.Answer("POST", path, 201, parent)
			site.Answer("GET", path+"/J", 200, parent)
			rots, ovs := path+"/J/rotations", path+"/J/overrides"
			var saved []any
			for j, id := range []string{"R1", "R2"} {
				p, err := decode(v.Plan.Items[6+j])
				if err != nil || p.Rotation == nil {
					t.Fatalf("rotation proposal %v: %v", j, err)
				}
				u := p.Rotation.Participants[0]
				body := p.Rotation.body(run.Results{userKey(u): {JSM: &review.Ref{Type: "user", ID: "account-" + u}}})
				body.ID = id
				saved = append(saved, body)
				site.Fail("POST", rots, jsmfake.Fault{Status: 201, Body: body})
				site.Answer("GET", rots+"/"+id, 200, body)
			}
			site.List("GET", rots, "values", saved)
			site.List("GET", ovs, "values", nil)
			first := overrideBody{Alias: "first", Start: early.Start, End: early.End, Responder: responder{"user", "account-C"}}
			e := fixture.Overrides.Entries[1]
			global := overrideBody{Alias: "whole", Start: e.Start, End: e.End, Responder: responder{"user", "account-D"}}
			switch mode {
			case "live", "reopened":
				site.Fail("POST", ovs, jsmfake.Fault{Status: 201, Body: first})
			case "expired before apply":
				now = early.End
			case "expired on resume":
				site.Fail("POST", ovs, jsmfake.Fault{Status: 504})
			case "lost success":
				site.Fail("POST", ovs, jsmfake.Fault{Status: 201, Body: map[string]string{}})
			}
			site.Answer("POST", ovs, 201, global)
			site.Answer("GET", ovs+"/whole", 200, global)
			record := apply(v)
			if mode == "expired on resume" || mode == "lost success" {
				if record.State != review.Interrupted || record.Entries[8].State != review.Unknown || record.Entries[9].State != review.Done {
					t.Fatalf("unresolved override: %+v", record.Entries[8:])
				}
				now = early.End
				resumed, err := engine.Resume(ctx)
				if err != nil {
					t.Fatal(err)
				}
				record = resumed.Record
				item := record.Entries[8]
				if item.JSM != nil || item.Attempts != 1 || len(item.Messages) == 0 || item.Messages[0].Code != "create_expired" || !strings.Contains(item.Messages[0].Text, "ended") {
					t.Fatalf("unattributed expiry: %+v", item)
				}
			}
			if record.State != review.Completed || record.Counts().Done != 11 || record.Entries[9].JSM == nil || record.Entries[9].JSM.ID != "whole" {
				t.Fatalf("override blocked: %+v", record.Entries[5:])
			}
			var writes []jsmfake.Request
			for _, r := range site.Requests() {
				if r.Method == "POST" {
					writes = append(writes, r)
				}
			}
			n := 5
			if mode == "expired before apply" {
				n = 4
				if row := record.Entries[8]; row.Attempts != 0 || row.JSM != nil || len(row.Messages) != 1 || row.Messages[0].Code != "override_expired" {
					t.Fatalf("expired override: %+v", row)
				}
			}
			if len(writes) != n || !strings.Contains(string(writes[0].Body), `"teamId":"JT"`) || writes[n-1].Path != ovs || !strings.Contains(string(writes[n-1].Body), `"rotationIds":null`) {
				t.Fatalf("unexpected writes: %+v", writes)
			}
			// Each create names its own kind: the schedule, then its
			// rotations, then its overrides.
			for i, w := range writes {
				want := "schedule_rotation"
				switch {
				case i == 0:
					want = "schedule"
				case w.Path == ovs:
					want = "schedule_override"
				}
				if w.Create != want {
					t.Fatalf("POST %s named the kind %q, want %q", w.Path, w.Create, want)
				}
			}
			if n == 5 && (writes[3].Path != ovs || !strings.Contains(string(writes[3].Body), "account-C")) {
				t.Fatalf("expected earlier assignment first: %s", writes[3].Body)
			}
			if mode != "live" && mode != "reopened" {
				return
			}
			now = early.End
			site.List("GET", path, "values", []any{parent})
			site.List("GET", ovs, "values", []any{global})
			next := plan()
			if len(next.Plan.Items) != 10 {
				t.Fatalf("replan after layer ends: %v", next.Plan.Messages)
			}
			for _, item := range next.Plan.Items[5:9] {
				if item.Action != review.Verify {
					t.Fatalf("unexpected replan item: %+v", item)
				}
			}
			if next.Plan.Items[6].Key != v.Plan.Items[7].Key || next.Plan.Items[6].JSM == nil || next.Plan.Items[6].JSM.ID != "R2" {
				t.Fatalf("surviving rotation: %+v", next.Plan.Items[6])
			}
			if mode == "reopened" {
				a := saved[0].(rotationBody)
				a.End = nil
				site.Answer("GET", rots+"/R1", 200, a)
				if again := apply(next); again.Entries[7].State != review.Declined || again.Entries[8].State != review.Declined {
					t.Fatalf("reopened rotation: %+v", again.Entries[5:])
				}
				return
			}
			if again := apply(next); again.Counts().Done != 10 {
				t.Fatalf("repeat verification: %+v", again.Entries[5:])
			}
			expectManual := func(t *testing.T, v *run.PlanVersion, why string) {
				t.Helper()
				if len(v.Plan.Items) != 7 || v.Plan.Items[5].Action != review.Manual || len(v.Plan.Messages) != 1 || !strings.Contains(v.Plan.Messages[0].Text, why) {
					t.Fatalf("expected manual review for %q: %+v", why, v.Plan.Messages)
				}
			}
			t.Run("source override canceled", func(t *testing.T) {
				canceled := teamFixture()
				canceled.Overrides.Entries = []entry{}
				canceled.Final.Entries = []entry{canceled.Layers[0].Entries[0], {change, canceled.Layers[1].Entries[0].End, reference{"B"}}}
				src.Answer("/schedules/S", map[string]any{"schedule": canceled})
				src.Answer("/schedules/S/overrides", map[string]any{"overrides": []entry{}})
				expectManual(t, plan(), "no longer in the PagerDuty plan: whole")
				site.List("GET", ovs, "values", []any{first}) // Only an expired alias remains.
				if got := plan(); got.Plan.Items[5].Action != review.Verify {
					t.Fatalf("expired alias blocked refresh: %+v", got.Plan.Messages)
				}
			})
			src.Answer("/schedules/S", map[string]any{"schedule": fixture})
			src.Answer("/schedules/S/overrides", map[string]any{"overrides": fixture.Overrides.Entries})
			site.List("GET", ovs, "values", []any{global})
			t.Run("retained rotation counts toward capacity", func(t *testing.T) {
				site.List("GET", rots, "values", saved[:1])
				full := capacityFixture(change)
				src.Answer("/schedules/S", map[string]any{"schedule": full})
				expectManual(t, plan(), "1001 participants including retained rotations")
				full.Layers[0].Users = full.Layers[0].Users[:249]
				src.Answer("/schedules/S", map[string]any{"schedule": full})
				got := plan()
				var creates []string
				for _, item := range got.Plan.Items {
					if item.Action == review.Create && item.PagerDuty.Type == rotationKind {
						creates = append(creates, item.Key)
					}
				}
				if len(creates) != 4 || len(got.Plan.Messages) != 0 {
					t.Fatalf("expected four new rotations at 1,000 participants: %v, messages %v", creates, got.Plan.Messages)
				}
			})
			src.Answer("/schedules/S", map[string]any{"schedule": fixture})
			site.List("GET", rots, "values", append(saved, reference{"foreign"}))
			if got := plan(); got.Plan.Items[5].Action != review.Manual {
				t.Fatal("unrecognized rotation accepted")
			}
			site.List("GET", rots, "values", saved)
			*parent.Enabled = true
			site.List("GET", path, "values", []any{parent})
			site.List("GET", ovs, "values", nil)
			expectManual(t, plan(), "override whole is missing")
			site.List("GET", ovs, "values", []any{global})
			cut := plan()
			if len(cut.Plan.Items) != 7 || cut.Plan.Items[5].Action != review.Skip || !strings.Contains(cut.Plan.Items[5].Summary, "Keep routing on PagerDuty") || len(cut.Plan.Messages) != 0 {
				t.Fatalf("cutover: %+v %v", cut.Plan.Items[5], cut.Plan.Messages)
			}
			t.Run("enabled without an activation receipt", func(t *testing.T) {
				step.Stage, step.Cutover = false, "activate"
				defer func() { step.Stage, step.Cutover = true, "" }()
				v := plan()
				if v.Plan.Items[5].Action != review.Skip || slices.ContainsFunc(v.Plan.Items, func(item review.Item) bool {
					return item.Key == RecipientKey("S")
				}) {
					t.Fatalf("manually enabled schedule offered to a policy: %+v", v.Plan.Items[5:])
				}
			})
			t.Run("override expired since saved source read", func(t *testing.T) {
				pd, err := engine.Read(ctx, review.PagerDuty)
				if err != nil {
					t.Fatal(err)
				}
				now = global.End
				site.List("GET", ovs, "values", nil)
				jsm, err := engine.Read(ctx, review.JSM)
				if err != nil {
					t.Fatal(err)
				}
				got, err := engine.Plan(ctx, pd, jsm)
				if err != nil {
					t.Fatal(err)
				}
				if got.Version.Plan.Items[5].Action != review.Skip {
					t.Fatalf("expired alias blocked cutover: %v", got.Version.Plan.Messages)
				}
			})
			now = early.End
			site.List("GET", ovs, "values", []any{global})
			parent.Team = "other"
			site.List("GET", path, "values", []any{parent})
			if got := plan(); got.Plan.Items[5].Action != review.Manual {
				t.Fatal("enabled schedule with changed owner accepted")
			}
			site.List("GET", path, "values", nil)
			if got := plan(); got.Plan.Items[5].Action != review.Manual || !strings.Contains(got.Plan.Messages[0].Text, "separate workspace") {
				t.Fatalf("deleted parent: %+v", got.Plan.Messages)
			}
			for _, r := range site.Requests() {
				if r.Method == "POST" {
					n--
				}
			}
			if n != 0 {
				t.Fatal("replanning wrote additional objects")
			}
		})
	}
}
