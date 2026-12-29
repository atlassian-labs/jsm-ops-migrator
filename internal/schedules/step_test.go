package schedules

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func read(t *testing.T, step Step, side review.Side) *discover.Snapshot {
	t.Helper()
	account := review.MigrationAccount{ID: "example.pagerduty.com"}
	if side == review.JSM {
		account = review.MigrationAccount{ID: "cloud", OrgID: "org"}
	}
	snap, err := discover.Read(t.Context(), testkit.NewStore(t), side, account, []discover.Reader{step}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func pdDetail(id, model string) map[string]any {
	partKey := "schedule_layers"
	if model == "schedule_v3" {
		partKey = "rotations"
	}
	return map[string]any{"schedule": map[string]any{
		"id": id, "type": model, "name": "Support", "time_zone": "Europe/London",
		"teams":               []any{map[string]string{"id": "TEAM-B"}, map[string]string{"id": "TEAM-A"}},
		"escalation_policies": []any{map[string]string{"id": "POLICY"}},
		partKey:               []any{map[string]string{"id": "PART-Z"}, map[string]string{"id": "PART-A"}},
		"http_cal_url":        "https://example.pagerduty.com/" + "private/" + id,
		"description":         "this free text stays out of the snapshot",
	}}
}

func newSite(t *testing.T) *jsmfake.Fake {
	t.Helper()
	return jsmfake.New(t, jsmfake.Account{CloudID: "cloud", OrgID: "org", Site: "acme.atlassian.net", Email: "operator@example.com", Token: "atl-test-value-1234"})
}

func TestWithheldNameAndUnusedOwners(t *testing.T) {
	source, site := pdfake.New(t, "test-key"), newSite(t)
	source.List("/schedules", "schedules", []any{reference{"S"}})
	source.List("/v3/schedules", "schedules", nil)
	src := pdSchedule{ID: "S", Type: "schedule", Name: "Support password=private-value", Zone: "Etc/UTC", Teams: []reference{}, Layers: []layer{}, Final: rendered{Entries: []entry{}}, Overrides: rendered{Entries: []entry{}}}
	source.Answer("/schedules/S", map[string]any{"schedule": src})
	source.Answer("/schedules/S/overrides", map[string]any{"overrides": []entry{}})
	site.List("GET", site.OpsPath(schedulesPath), "values", nil)
	s := Step{PD: source.Client(), Ops: ops.New(site.Client(), "cloud"), JSMPlan: "premium", Stage: true}
	in := run.PlanInput{PagerDuty: read(t, s, review.PagerDuty), JSM: read(t, s, review.JSM)}
	rows, err := in.PagerDuty.List(t.Context(), "schedules", "schedule")
	if err != nil || len(rows) != 1 || strings.Contains(string(rows[0].Payload), "private-value") {
		t.Fatal("sensitive name in snapshot or missing inventory", err)
	}
	plan, err := s.Plan(t.Context(), in)
	if err != nil || len(plan.Items) != 1 || plan.Items[0].Action != review.Manual || len(plan.Messages) != 1 || !strings.Contains(plan.Messages[0].Text, "name") || len(plan.Items[0].Payload) > 0 {
		t.Fatalf("withheld name: %+v %v", plan, err)
	}
	s.Stage = false
	s.Owners = map[string]string{"S": "T"}
	plan, err = s.Plan(t.Context(), in)
	if err != nil || len(plan.Messages) != 1 || plan.Messages[0].Class != messages.Warning || !strings.Contains(plan.Messages[0].Text, "user provisioning policy") || plan.Items[0].Action != review.Skip {
		t.Fatalf("unused owners: %+v %v", plan, err)
	}
}

func TestInventoryPreservesPrecedenceAndKeepsSourceAndTargetDistinct(t *testing.T) {
	source := pdfake.New(t, "test-key")
	site := newSite(t)
	step := Step{PD: source.Client(), Ops: ops.New(site.Client(), "cloud")}
	source.List("/schedules", "schedules", []any{reference{ID: "P1"}})
	source.List("/v3/schedules", "schedules", []any{reference{ID: "P2"}})
	source.Answer("/schedules/P1", pdDetail("P1", "schedule"))
	source.Answer("/schedules/P1/overrides", map[string]any{"overrides": []entry{}})
	source.Answer("/v3/schedules/P2", pdDetail("P2", "schedule_v3"))
	site.List(http.MethodGet, site.OpsPath("/v1/schedules"), "values", []any{
		map[string]any{"id": "P1", "name": "Support", "teamId": "T1", "enabled": false, "timezone": "Etc/UTC", "rotations": []any{reference{ID: "R1"}}},
	})
	pdSnap, jsmSnap := read(t, step, review.PagerDuty), read(t, step, review.JSM)
	var bounded int
	for _, r := range source.Requests() {
		if r.Path == "/schedules/P1" && r.Query.Has("since") {
			bounded++
			start, err := time.Parse(time.RFC3339, r.Query.Get("since"))
			if err != nil || r.Query.Get("time_zone") != "Europe/London" || r.Query.Get("overflow") != "true" || !r.Query.Has("until") || !start.Before(at(r.Query.Get("until"))) {
				t.Fatalf("render request: %v", r.Query)
			}
		}
		if r.Path == "/v3/schedules/P2" && len(r.Query) != 0 && (r.Query.Get("include[]") != "final_schedule" || r.Query.Get("overflow") != "true") {
			t.Fatalf("unexpected v3 render request: %v", r.Query)
		}
	}
	if bounded != 1 {
		t.Fatalf("got %d bounded v2 reads", bounded)
	}
	if !pdSnap.Complete() || !jsmSnap.Complete() {
		t.Fatalf("reads: %v, %v", pdSnap.Problems(), jsmSnap.Problems())
	}
	plan, err := step.Plan(t.Context(), run.PlanInput{PagerDuty: pdSnap, JSM: jsmSnap})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 3 {
		t.Fatalf("items: %+v", plan.Items)
	}
	for _, it := range plan.Items {
		if it.Action != review.Skip || (it.PagerDuty == nil) == (it.JSM == nil) {
			t.Fatalf("inventory could be mistaken for a mapping: %+v", it)
		}
	}
	for i, want := range []string{"Layers, highest precedence first: PART-Z, PART-A", "Rotations: PART-A, PART-Z", "Rotations: R1"} {
		if !slices.Contains(plan.Items[i].Details, want) {
			t.Errorf("item %d: %+v, want %q", i, plan.Items[i], want)
		}
	}
	if !slices.Contains(plan.Items[0].Details, "Owner teams: TEAM-A, TEAM-B") || !slices.Contains(plan.Items[0].Details, "PagerDuty escalation policies: POLICY") || !slices.Contains(plan.Items[2].Details, "Disabled in JSM.") {
		t.Errorf("review metadata: %+v", plan.Items)
	}
	rows, err := pdSnap.List(t.Context(), "schedules", "schedule")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if strings.Contains(string(r.Payload), "private/") || strings.Contains(string(r.Payload), "cal_url") || strings.Contains(string(r.Payload), "free text") {
			t.Fatal("snapshot retained an excluded field")
		}
	}
	if reqs := site.Requests(); len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Query.Get("expand") != "rotation" {
		t.Fatalf("expected one expanded read: %v", reqs)
	}
}

func TestOneUnavailableModelDoesNotHideTheOtherOrMaskFailedReads(t *testing.T) {
	for _, test := range []struct {
		name         string
		detailStatus int
		complete     bool
	}{{"available", 200, true}, {"forbidden", 403, false}, {"detail missing from plan", 402, false}} {
		t.Run(test.name, func(t *testing.T) {
			p := pdfake.New(t, "test-key")
			p.Fail("/schedules", pdfake.Fault{Status: 402})
			p.List("/v3/schedules", "schedules", []any{map[string]string{"id": "P1", "summary": "Visible schedule"}})
			p.Fail("/v3/schedules/P1", pdfake.Fault{Status: test.detailStatus, Body: pdDetail("P1", "schedule_v3")})
			step := Step{PD: p.Client()}
			snap := read(t, step, review.PagerDuty)
			if snap.Complete() != test.complete {
				t.Fatalf("complete=%v, problems=%v", snap.Complete(), snap.Problems())
			}
			var row inventory
			found, err := snap.Get(t.Context(), step.Name(), "schedule", "P1", &row)
			if err != nil || !found || row.Partial == test.complete {
				t.Fatalf("visible row: %+v, %v, %v", row, found, err)
			}
			var note string
			found, err = snap.Get(t.Context(), step.Name(), "unavailable", "v2", &note)
			if err != nil || !found || note == "" {
				t.Fatalf("missing plan restriction: %q, %v", note, err)
			}
			site := newSite(t)
			site.List(http.MethodGet, site.OpsPath("/v1/schedules"), "values", nil)
			step.Ops = ops.New(site.Client(), "cloud")
			plan, err := step.Plan(t.Context(), run.PlanInput{PagerDuty: snap, JSM: read(t, step, review.JSM)})
			if err != nil || len(plan.Messages) != 1 || plan.Messages[0].Code != "schedules_v2_unavailable" || plan.Messages[0].Class != messages.Information || !strings.Contains(plan.Messages[0].Text, "layer-based (v2)") {
				t.Fatalf("plan restriction: %v, %v", plan.Messages, err)
			}
			if !test.complete && (!slices.Contains(plan.Items[0].Details, "Schedule inventory is incomplete.") || !slices.Contains(plan.Items[0].Details, "Owner teams were not returned.")) {
				t.Fatalf("incomplete row: %+v", plan.Items[0])
			}
			if !test.complete && snap.Problems()[0].Class != messages.Blocker {
				t.Fatalf("failed detail: %v", snap.Problems())
			}
		})
	}
}

func TestPartialListRetainsEarlierPagesAndReadsTheOtherModel(t *testing.T) {
	p := pdfake.New(t, "test-key")
	p.Fail("/schedules", pdfake.Fault{Status: 200, Body: map[string]any{"schedules": []any{reference{ID: "P1"}}, "limit": 1, "more": true}},
		pdfake.Fault{Status: 403})
	p.Answer("/schedules/P1", pdDetail("P1", "schedule"))
	p.Answer("/schedules/P1/overrides", map[string]any{"overrides": []entry{}})
	p.List("/v3/schedules", "schedules", []any{reference{ID: "P2"}})
	p.Answer("/v3/schedules/P2", pdDetail("P2", "schedule_v3"))
	snap := read(t, Step{PD: p.Client()}, review.PagerDuty)
	rows, err := snap.List(t.Context(), "schedules", "schedule")
	if err != nil || snap.Complete() || len(rows) != 2 || rows[0].ID != "P1" || rows[1].ID != "P2" {
		t.Fatalf("rows: %v, problems: %v, err: %v", rows, snap.Problems(), err)
	}
}

func TestUpgradeDuringDiscoveryRequiresRefresh(t *testing.T) {
	p := pdfake.New(t, "test-key")
	p.List("/schedules", "schedules", []any{reference{ID: "P1"}})
	p.Answer("/schedules/P1", pdDetail("P1", "schedule_v3"))
	p.List("/v3/schedules", "schedules", []any{reference{ID: "P1"}})
	p.Answer("/v3/schedules/P1", pdDetail("P1", "schedule_v3"))
	snap := read(t, Step{PD: p.Client()}, review.PagerDuty)
	if snap.Complete() {
		t.Fatal("a mixed-model read was accepted")
	}
	b, err := json.Marshal(snap.Problems())
	if err != nil || !strings.Contains(string(b), "different identity or model") {
		t.Fatalf("upgrade problem: %s (%v)", b, err)
	}
}

func TestInvalidReferencesPreserveOnlyTheVisibleSchedule(t *testing.T) {
	source, site := pdfake.New(t, "test-key"), newSite(t)
	step := Step{PD: source.Client(), Ops: ops.New(site.Client(), "cloud")}
	source.List("/schedules", "schedules", []any{reference{ID: "P1"}})
	source.List("/v3/schedules", "schedules", nil)
	detail := pdDetail("P1", "schedule")
	detail["schedule"].(map[string]any)["teams"] = []reference{{ID: "invalid reference"}}
	source.Answer("/schedules/P1", detail)
	source.Answer("/schedules/P1/overrides", map[string]any{"overrides": []entry{}})
	site.List(http.MethodGet, site.OpsPath("/v1/schedules"), "values", []any{map[string]any{"id": "P1", "name": "Support", "rotations": []reference{{ID: "invalid reference"}}}})
	for _, side := range []review.Side{review.PagerDuty, review.JSM} {
		snap := read(t, step, side)
		rows, err := snap.List(t.Context(), step.Name(), "schedule")
		if err != nil || snap.Complete() || len(rows) != 1 || rows[0].ID != "P1" || strings.Contains(string(rows[0].Payload), "invalid reference") {
			t.Fatalf("%s: rows=%v problems=%v err=%v", side, rows, snap.Problems(), err)
		}
		var item inventory
		if err = json.Unmarshal(rows[0].Payload, &item); err != nil || !item.Partial || item.Name != "Support" || item.Owners != nil || item.Layers != nil || item.Rotations != nil {
			t.Fatalf("%s: %+v, %v", side, item, err)
		}
	}
}

func TestJSMReadRetainsEarlierPagesAndReportsMissingRotations(t *testing.T) {
	site := newSite(t)
	path := site.OpsPath("/v1/schedules")
	first := map[string]any{"values": []any{
		map[string]any{"id": "J1", "rotations": []reference{}},
		map[string]any{"id": "J2"},
		map[string]any{"id": "J3"},
	}, "links": map[string]string{"next": "/v1/schedules?offset=3"}}
	site.Fail(http.MethodGet, path, jsmfake.Fault{Status: 200, Body: first}, jsmfake.Fault{Status: 403})
	site.List(http.MethodGet, site.OpsPath("/v1/schedules/J2/rotations"), "values", []any{reference{ID: "R2"}})
	site.Fail(http.MethodGet, site.OpsPath("/v1/schedules/J3/rotations"), jsmfake.Fault{Status: 403})
	step := Step{Ops: ops.New(site.Client(), "cloud")}
	snap := read(t, step, review.JSM)
	rows, err := snap.List(t.Context(), step.Name(), "schedule")
	if err != nil || snap.Complete() || len(rows) != 3 {
		t.Fatalf("rows=%v problems=%v error=%v", rows, snap.Problems(), err)
	}
	problems := snap.Problems()
	if len(problems) != 1 || problems[0].Class != messages.Blocker || !strings.Contains(problems[0].Text, "listing JSM schedules") || !strings.Contains(problems[0].Text, "reading rotations of JSM schedule J3") {
		t.Fatalf("read problems: %v", problems)
	}
	for _, row := range rows {
		var item inventory
		if err := json.Unmarshal(row.Payload, &item); err != nil {
			t.Fatal(err)
		}
		if item.Partial != (row.ID == "J3") || row.ID == "J2" && !slices.Equal(item.Rotations, []reference{{ID: "R2"}}) {
			t.Fatalf("%s: %+v", row.ID, item)
		}
	}
	reqs := site.Requests()
	if len(reqs) != 4 || reqs[0].Query.Get("expand") != "rotation" || reqs[1].Query.Get("expand") != "rotation" {
		t.Fatalf("expanded pages and omitted rotations: %+v", reqs)
	}
}

func TestJSMFirstPageFailureIsABlocker(t *testing.T) {
	site := newSite(t)
	site.Fail(http.MethodGet, site.OpsPath("/v1/schedules"), jsmfake.Fault{Status: 403})
	snap := read(t, Step{Ops: ops.New(site.Client(), "cloud")}, review.JSM)
	if snap.Complete() || len(snap.Problems()) != 1 || snap.Problems()[0].Class != messages.Blocker {
		t.Fatalf("problems: %v", snap.Problems())
	}
}

func TestReadProblemsBoundTheTextAndKeepEveryCause(t *testing.T) {
	var problems readProblems
	for i, err := range []error{httperr.ErrPartial, httperr.ErrPartial, httperr.ErrPartial, httperr.ErrNotFound, httperr.ErrForbidden} {
		problems = append(problems, fmt.Errorf("read P%d: %w", i+1, err))
	}
	err := problems.err()
	if !errors.Is(err, httperr.ErrForbidden) || !errors.Is(err, httperr.ErrNotFound) || !strings.Contains(err.Error(), ". read P2:") || strings.Contains(err.Error(), "P4") || !strings.HasSuffix(err.Error(), "2 more problems") {
		t.Fatal(err)
	}
}
