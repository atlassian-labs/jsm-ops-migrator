package schedules

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func serveSpringOverlap(t *testing.T, source *pdfake.Fake) {
	t.Helper()
	raw, err := os.ReadFile("testdata/spring-overlap.json")
	if err != nil {
		t.Fatal(err)
	}
	source.Answer("/schedules/P1", json.RawMessage(raw))
	source.Answer("/schedules/P1/overrides", map[string]any{"overrides": []entry{
		{at("2027-03-14T15:30:00Z"), at("2027-03-14T16:30:00Z"), reference{"D"}},
	}})
}

func TestV2ZoneNames(t *testing.T) {
	for name, zone := range legacyZones {
		if _, err := time.LoadLocation(zone); err != nil {
			t.Errorf("%s maps to an unavailable zone: %v", name, err)
		}
		if shiftAPI.zone(name) != name {
			t.Errorf("v3 accepted a legacy name %q", name)
		}
	}
	for name, want := range map[string]string{
		"Central Time (US & Canada)": "America/Chicago", "New Delhi": "Asia/Kolkata",
		"Kathmandu": "Asia/Kathmandu", "Chatham Is.": "Pacific/Chatham",
		"UTC": "UTC", "Europe/London": "Europe/London", "Local": "Local",
		"Unknown": "Unknown", "eastern time": "eastern time",
	} {
		if got := layerAPI.zone(name); got != want {
			t.Errorf("%q resolved to %q, want %q", name, got, want)
		}
	}
}

func TestV2ZoneOnExtendedRead(t *testing.T) {
	start := at("2027-01-04T00:00:00Z")
	end := start.AddDate(1, 0, 0)
	o := entry{end.Add(-time.Hour), end.Add(time.Hour), reference{"A"}}
	pd := pdfake.New(t, "test-key")
	serveOverrideWindow(pd, "Berlin", []entry{o}, []entry{o})
	item, err := (Step{PD: pd.Client()}).readSchedule(t.Context(), layerAPI, "P1", "Europe/Berlin", start)
	if err != nil || item.Preview == nil || item.Preview.Problem != "" || !item.Preview.Window.End.Equal(o.End) || item.Zone != "Europe/Berlin" {
		t.Fatalf("item=%+v preview=%+v error=%v", item, item.Preview, err)
	}
	if reqs := pd.Requests(); len(reqs) != 4 || reqs[2].Query.Get("time_zone") != item.Zone {
		t.Fatal(reqs)
	}
}

func TestLegacyV2ZoneAcrossClockChange(t *testing.T) {
	const alias = "Eastern Time (US & Canada)"
	const iana = "America/New_York"
	raw, err := os.ReadFile("testdata/spring-overlap.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ listed, detail string }{
		{alias, iana}, {iana, alias}, {"", alias}, {alias, alias},
	} {
		t.Run(tc.listed+"/"+tc.detail, func(t *testing.T) {
			pd := pdfake.New(t, "test-key")
			serveSpringOverlap(t, pd)
			pd.Answer("/schedules/P1", json.RawMessage(strings.ReplaceAll(string(raw), iana, tc.detail)))
			step := Step{PD: pd.Client(), Stage: true, JSMPlan: "premium"}
			item, err := step.readSchedule(t.Context(), layerAPI, "P1", tc.listed, at("2027-03-12T13:40:00Z"))
			if err != nil || item.Zone != iana || item.Preview == nil || item.Preview.Problem != "" || len(item.Preview.Rotations) != 2 {
				t.Fatalf("inventory=%+v preview=%+v err=%v", item, item.Preview, err)
			}
			reqs := pd.Requests()
			q := reqs[len(reqs)-2].Query
			if q.Get("time_zone") != iana || q.Get("until") != "2028-03-12T12:56:00Z" {
				t.Fatal(q)
			}
			report := strings.Join(item.Preview.details(item.Zone), "\n")
			if !strings.Contains(report, alias) || !strings.Contains(report, iana) {
				t.Fatal(report)
			}
			earlier := map[string]review.Item{}
			for _, id := range []string{"A", "B", "C", "D"} {
				earlier[userKey(id)] = review.Item{Action: review.Verify, ApprovalFor: id}
			}
			plan := run.Planned{Items: []review.Item{{Key: scheduleKey("P1"), PagerDuty: &review.Ref{Type: "schedule", ID: "P1"}}}}
			if err := step.stage(&plan, run.PlanInput{Earlier: earlier}, map[string]inventory{"P1": item}, nil); err != nil {
				t.Fatal(err)
			}
			var p proposal
			if plan.Items[0].Action != review.Create || json.Unmarshal(plan.Items[0].Payload, &p) != nil || p.body(nil).Zone != iana {
				t.Fatalf("staging: %+v, %v", plan.Items[0], plan.Messages)
			}
		})
	}
}

func TestLegacyV2ZoneWhenRenderFails(t *testing.T) {
	const alias, iana = "Eastern Time (US & Canada)", "America/New_York"
	raw, err := os.ReadFile("testdata/spring-overlap.json")
	if err != nil {
		t.Fatal(err)
	}
	detail := json.RawMessage(strings.ReplaceAll(string(raw), iana, alias))
	for _, listed := range []string{alias, ""} {
		t.Run("listed "+listed, func(t *testing.T) {
			pd := pdfake.New(t, "test-key")
			plain, rejected := pdfake.Fault{Status: 200, Body: detail}, pdfake.Fault{Status: 400}
			if listed == "" {
				pd.Fail("/schedules/P1", plain, rejected)
			} else {
				pd.Fail("/schedules/P1", rejected, plain)
			}
			item, err := (Step{PD: pd.Client()}).readSchedule(t.Context(), layerAPI, "P1", listed, at("2027-03-12T13:40:00Z"))
			if err != nil || item.Preview == nil || !strings.Contains(item.Preview.Problem, "could not render") {
				t.Fatal(item.Preview, err)
			}
			if item.Zone != iana || !strings.Contains(strings.Join(item.Preview.Notes, " "), alias) {
				t.Fatalf("zone=%q notes=%v", item.Zone, item.Preview.Notes)
			}
		})
	}
}

func TestRenderedJSONAcrossClockChange(t *testing.T) {
	source := pdfake.New(t, "test-key")
	serveSpringOverlap(t, source)
	now := at("2027-03-12T13:40:00Z")
	s := Step{PD: source.Client()}
	item, err := s.readSchedule(t.Context(), scheduleAPI{"/schedules", "schedule", "v2"}, "P1", "America/New_York", now)
	if err != nil || item.Preview == nil {
		t.Fatalf("%+v %v", item, err)
	}
	p := item.Preview
	if p.Problem != "" || len(p.Notes) != 0 || len(p.Rotations) != 2 || len(p.Overrides) != 1 {
		t.Fatalf("converted fixture: %+v", p)
	}
	if p.Rotations[1].Type != "weekly" || p.Rotations[1].Length != 1 {
		t.Fatal(p.Rotations[1])
	}
	reqs := source.Requests()
	if len(reqs) != 2 || reqs[0].Query.Get("since") != stamp(now) || reqs[0].Query.Get("until") != "2028-03-12T12:56:00Z" {
		t.Fatal(reqs)
	}
	q := reqs[1].Query
	if reqs[1].Path != "/schedules/P1/overrides" || len(q) != 3 || q.Get("since") != reqs[0].Query.Get("since") || q.Get("until") != "2028-03-12T12:40:00Z" || q.Get("overflow") != "true" {
		t.Fatal(reqs[1])
	}
	lines := strings.Join(p.details(item.Zone), "\n")
	for _, want := range []string{"modeled JSM rotations match PagerDuty", "Sunday 10:00–Sunday 12:00", "America/New_York local time", "UTC", "Ends 2027-03-16T04:00:00Z", "Whole-schedule override from 2027-03-14T15:30:00Z to 2027-03-14T16:30:00Z: D."} {
		if !strings.Contains(lines, want) {
			t.Errorf("missing %q in %s", want, lines)
		}
	}
}

func TestNextDayUpdatesTheReportAndPreservesPlanIdentity(t *testing.T) {
	src, site := pdfake.New(t, "test-key"), newSite(t)
	src.List("/schedules", "schedules", []any{reference{ID: "P1"}})
	src.List("/v3/schedules", "schedules", nil)
	serveSpringOverlap(t, src)
	site.List("GET", site.OpsPath("/v1/schedules"), "values", nil)
	s := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud")}
	jsm := read(t, s, review.JSM)
	var hashes, reports []string
	for _, date := range []string{"2027-03-13T23:59:59Z", "2027-03-15T00:01:00Z"} {
		pd, err := discover.Read(t.Context(), testkit.NewStore(t), review.PagerDuty, review.MigrationAccount{ID: "example.pagerduty.com"}, []discover.Reader{s}, func() time.Time { return at(date) })
		if err != nil || !pd.Complete() {
			t.Fatalf("source read: %v, %v", pd, err)
		}
		plan, err := s.Plan(t.Context(), run.PlanInput{PagerDuty: pd, JSM: jsm})
		if err != nil {
			t.Fatal(err)
		}
		hash, err := review.ContentHash(review.Plan{Version: 1, CreatedAt: pd.At(), Items: plan.Items, Messages: plan.Messages, Reads: []review.Read{pd.Read(), jsm.Read()}})
		if err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, hash)
		reports = append(reports, string(review.RenderSchedulePreviews(pd.Read(), plan.SchedulePreviews)))
	}
	if hashes[0] != hashes[1] || !strings.Contains(reports[0], "Whole-schedule override") || strings.Contains(reports[1], "Whole-schedule override") {
		t.Fatalf("hashes %v, reports %v", hashes, reports)
	}
}

func TestPreviewFailurePreservesReadableInventory(t *testing.T) {
	api := scheduleAPI{"/schedules", "schedule", "v2"}
	for _, tt := range []struct {
		name, zone string
		faults     []pdfake.Fault
		requests   int
		problem    string
		fail       bool
	}{
		{"unknown zone", "Unavailable/Zone", nil, 1, "Unavailable/Zone", false},
		{"render rejected", "Europe/London", []pdfake.Fault{{Status: 400}}, 2, "could not render", false},
		{"plain inventory already read", "", []pdfake.Fault{{Status: 200, Body: pdDetail("P1", "schedule")}, {Status: 400}}, 2, "could not render", false},
		{"zone changed", "Europe/Paris", nil, 1, "time zone changed", false},
		{"both refused", "Europe/London", []pdfake.Fault{{Status: 400}, {Status: 403}}, 2, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := pdfake.New(t, "test-key")
			src.Answer("/schedules/P1", pdDetail("P1", "schedule"))
			if len(tt.faults) > 0 {
				src.Fail("/schedules/P1", tt.faults...)
			}
			item, err := (Step{PD: src.Client()}).readSchedule(t.Context(), api, "P1", tt.zone, at("2027-03-12T13:40:00Z"))
			if n := len(src.Requests()); n != tt.requests {
				t.Fatalf("%d requests, want %d", n, tt.requests)
			}
			if tt.fail {
				if err == nil {
					t.Fatal("failed plain read accepted")
				}
				return
			}
			if err != nil || item.Partial || len(item.Owners) != 2 || len(item.Layers) != 2 || item.Preview == nil || !strings.Contains(item.Preview.Problem, tt.problem) {
				t.Fatalf("item=%+v err=%v", item, err)
			}
			if report := strings.Join(item.Preview.details(item.Zone), "\n"); !strings.Contains(report, "Coverage unverified.") || strings.Contains(report, "0001-01-01") {
				t.Fatal(report)
			}
		})
	}
}

func TestOmitExpiredLayersOverridesAndRoundingNotes(t *testing.T) {
	s, w := overlapFixture(false)
	w.Start = w.Start.Add(20 * time.Hour)
	s.Layers[0].End = w.Start.Add(-time.Hour)
	s.Layers[1].Start = s.Layers[1].Start.Add(13 * time.Minute)
	s.Final = s.Layers[1].rendered
	p := s.convert(w, s.Overrides.Entries)
	if p.Problem != "" || len(p.Notes) != 0 || len(p.Overrides) != 0 || len(p.Rotations) != 1 || p.Rotations[0].SuppressUntil != nil {
		t.Fatalf("%+v", p)
	}
}

func TestOverlappingRenderedEntriesAreUnverified(t *testing.T) {
	s, w := overlapFixture(false)
	s.Final.Entries = append(s.Final.Entries, s.Final.Entries[0])
	if p := s.convert(w, s.Overrides.Entries); !strings.Contains(p.Problem, "overlap within one layer") {
		t.Fatal(p)
	}
}
