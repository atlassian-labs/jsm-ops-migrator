package schedules

import (
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func TestV2OverrideWinnersAndHorizon(t *testing.T) {
	start := at("2027-01-01T00:00:00Z")
	w := period{start, start.Add(24 * time.Hour)}
	e := func(a, b int, who string) entry {
		return entry{start.Add(time.Duration(a) * time.Hour), start.Add(time.Duration(b) * time.Hour), reference{who}}
	}
	// B wins in the middle of A, then A resumes. Another record for B
	// starts at the same instant, and C is entirely shadowed.
	records := []entry{e(8, 10, "B"), e(-3, 26, "A"), e(8, 9, "C"), e(10, 12, "B"), e(8, 11, "B"),
		e(-3, 0, "Expired"), e(24, 31, "Later")}
	winners := []entry{e(-3, 8, "A"), e(8, 12, "B"), e(12, 26, "A")}
	resolved := rendered{Entries: append(slices.Clone(winners), e(-4, -3, "Expired"), e(26, 31, "Later"))}
	source := pdSchedule{Zone: "Etc/UTC", Overrides: resolved, Final: resolved}
	for range 2 {
		p := source.convert(w, records)
		if p.Problem != "" || !slices.Equal(p.Overrides, winners) {
			t.Fatalf("want only resolved assignments with original dates, got %+v", p)
		}
		slices.Reverse(records)
	}
	for _, tc := range []struct {
		name           string
		list, rendered []entry
		want           string
	}{
		{"raw without render", []entry{e(1, 5, "A")}, []entry{e(1, 4, "A")}, "do not cover"},
		{"render without raw", []entry{}, []entry{e(1, 3, "A")}, "does not cover"},
		{"wrong responder", []entry{e(1, 3, "B")}, []entry{e(1, 3, "A")}, "rendered responder A"},
		{"gap between records", []entry{e(1, 2, "A"), e(2, 3, "B"), e(3, 4, "A")}, []entry{e(1, 4, "A")}, "rendered responder A"},
		{"unsupported overflow", []entry{e(17, 26, "A")}, []entry{e(17, 27, "A")}, "does not cover"},
		{"live comparison ends during override", []entry{e(17, 26, "A")}, []entry{e(17, 24, "A")}, ""},
		{"empty at both edges", []entry{e(-2, 0, "A"), e(24, 26, "B")}, []entry{}, ""},
		{"exact end", []entry{e(17, 24, "A")}, []entry{e(17, 24, "A")}, ""},
		{"handoff at exclusive end", []entry{e(17, 24, "A"), e(24, 25, "A")}, []entry{e(17, 24, "A")}, ""},
		{"coalesced within window", []entry{e(17, 21, "A"), e(21, 26, "A")}, []entry{e(17, 24, "A")}, ""},
		{"shadowed across end", []entry{e(17, 26, "A"), e(17, 24, "B")}, []entry{e(17, 24, "B")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (rendered{Entries: tc.rendered}).reconcileOverrides(w, tc.list)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

// PagerDuty clips the resolved render even with overflow=true. The list
// returns the original intervals, but only those touching the query window.
func serveOverrideWindow(src *pdfake.Fake, zone string, records, winners []entry) {
	within := func(q url.Values, entries []entry, clip bool) []entry {
		since, until := at(q.Get("since")), at(q.Get("until"))
		out := []entry{}
		for _, v := range entries {
			if !v.Start.Before(until) || !v.End.After(since) {
				continue
			}
			if clip {
				if v.Start.Before(since) {
					v.Start = since
				}
				if v.End.After(until) {
					v.End = until
				}
			}
			out = append(out, v)
		}
		return out
	}
	src.AnswerWith("/schedules/P1/overrides", func(q url.Values) any {
		return map[string]any{"overrides": within(q, records, false)}
	})
	src.AnswerWith("/schedules/P1", func(q url.Values) any {
		render := rendered{Entries: within(q, winners, true)}
		return map[string]any{"schedule": pdSchedule{ID: "P1", Name: "Support", Type: "schedule", Zone: zone, Layers: []layer{}, Teams: []reference{}, Final: render, Overrides: render}}
	})
}

func TestDiscoveryUsesCutoverPageLimitForCrossingOverride(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	last := time.Date(2029, 1, 1, 0, 0, 0, 0, loc).UTC()
	for _, tc := range []struct {
		name       string
		start, end time.Time
		allowed    bool
	}{
		{"last exact page", last.Add(-730 * 24 * time.Hour), last, true},
		{"next page by a millisecond", last.Add(-730 * 24 * time.Hour), last.Add(time.Millisecond), false},
		{"day 729 needs another page", at("2026-12-22T00:00:00Z"), at("2028-12-20T00:00:00Z"), false},
		{"override exceeds limit", last.Add(-730 * 24 * time.Hour), last.AddDate(0, 0, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			horizon := tc.start.In(loc).AddDate(1, 0, 0).UTC()
			over := entry{horizon.Add(-time.Hour), tc.end, reference{"ResponderA"}}
			pd := pdfake.New(t, "test-key")
			serveOverrideWindow(pd, loc.String(), []entry{over}, []entry{over})
			step := Step{PD: pd.Client(), Stage: true}
			item, err := step.readSchedule(t.Context(), layerAPI, "P1", loc.String(), tc.start)
			if err != nil || item.Preview == nil {
				t.Fatalf("discovery: %+v %v", item, err)
			}
			check := proposal{destination: destination{Window: period{tc.start, horizon}}, Timeline: &timelineCheck{Until: tc.end}}
			_, err = check.verificationWindow(tc.start, loc)
			if (err == nil) != tc.allowed {
				t.Fatalf("cutover: %v", err)
			}
			if tc.allowed {
				if item.Preview.Problem != "" || !slices.Equal(item.Preview.Overrides, []entry{over}) {
					t.Fatalf("last page: %+v", item.Preview)
				}
				return
			}
			plan := run.Planned{Items: []review.Item{{Key: scheduleKey("P1"), PagerDuty: &review.Ref{Type: "schedule", ID: "P1"}}}}
			if err := step.stage(&plan, run.PlanInput{}, map[string]inventory{"P1": item}, nil); err != nil || len(plan.Messages) != 1 || plan.Items[0].Action != review.Manual {
				t.Fatalf("plan=%+v err=%v", plan, err)
			}
			for _, msg := range []string{item.Preview.Problem, plan.Messages[0].Text} {
				for _, want := range []string{"730-day verification limit", over.User.ID, stamp(over.End), "shorten", "manually"} {
					if !strings.Contains(msg, want) {
						t.Errorf("missing %q in %q", want, msg)
					}
				}
			}
			if len(pd.Requests()) != 2 {
				t.Errorf("read beyond the limit: %v", pd.Requests())
			}
		})
	}
}

func TestV2AdjacentOverridesAtWindowEdges(t *testing.T) {
	start := at("2026-12-22T00:00:00Z")
	end := start.AddDate(1, 0, 0)
	edge := func(t time.Time, offset int) time.Time { return t.Add(time.Duration(offset) * time.Hour) }
	user := reference{"A"}
	records := []entry{
		{edge(start, -3), edge(start, -1), user}, {edge(start, -1), edge(start, 1), user},
		{edge(end, -1), edge(end, 1), user}, {edge(end, 1), edge(end, 2), user},
	}
	winners := []entry{{records[0].Start, records[1].End, user}, {records[2].Start, records[3].End, user}}
	src := pdfake.New(t, "test-key")
	serveOverrideWindow(src, "Etc/UTC", records, winners)
	step := Step{PD: src.Client()}
	item, err := step.readSchedule(t.Context(), layerAPI, "P1", "Etc/UTC", start)
	want := []entry{{start, records[1].End, user}, records[2]}
	if err != nil || item.Preview == nil || item.Preview.Problem != "" || !slices.Equal(item.Preview.Overrides, want) || !item.Preview.Window.End.Equal(records[2].End) {
		t.Errorf("want only the two intersecting overrides: %+v, %v", item.Preview, err)
	}
	// Rounding needs the next layer handoff, but it must not pull the
	// same responder's next override into the comparison.
	w := period{start, records[2].End}
	p := proposal{Source: "P1", Model: "v2", Zone: "Etc/UTC", Timeline: &timelineCheck{}}
	live, err := step.sourceTimelines(t.Context(), p, w, time.UTC)
	if err != nil || live.final[""].at(w.End.Add(-time.Second)) != "A" || live.final[""].at(w.End) != "" {
		t.Fatalf("comparison at the adjacent handoff: %+v, %v", live, err)
	}
}

func TestV2DiscoveryRereadsClippedOverrideThroughItsEnd(t *testing.T) {
	start := at("2026-12-22T00:00:00Z")
	horizon := start.AddDate(1, 0, 0)
	e := func(a, b int, who string) entry {
		return entry{horizon.Add(time.Duration(a) * time.Hour), horizon.Add(time.Duration(b) * time.Hour), reference{who}}
	}
	clipped := []entry{e(-3, 0, "A")}
	crossing, nested := e(-3, 3, "A"), e(1, 2, "B")
	winners := []entry{e(-3, 1, "A"), nested, e(2, 3, "A")}
	detail := func(entries []entry) pdfake.Fault {
		render := rendered{Entries: entries}
		return pdfake.Fault{Status: 200, Body: map[string]any{"schedule": pdSchedule{
			ID: "P1", Type: "schedule", Zone: "Etc/UTC", Layers: []layer{}, Final: render, Overrides: render,
		}}}
	}
	list := func(records ...entry) pdfake.Fault {
		return pdfake.Fault{Status: 200, Body: map[string]any{"overrides": records}}
	}
	for _, tc := range []struct {
		name            string
		render, records pdfake.Fault
		problem         string
	}{
		{"tail changes winner", detail(winners), list(nested, crossing), ""},
		{"render still clipped", detail(clipped), list(crossing), "do not cover"},
		{"render denied", pdfake.Fault{Status: 403}, list(crossing), "403"},
		{"incomplete second list", detail(winners), pdfake.Fault{Status: 200, Body: map[string]any{}}, "incomplete v2 override list"},
		{"crossing disappeared", detail([]entry{}), pdfake.Fault{Status: 200, Body: map[string]any{"overrides": []entry{}}}, "changed"},
		{"duplicate on reread", detail(winners), list(crossing, crossing, nested), "overrides changed"},
		{"identity changed", pdfake.Fault{Status: 200, Body: map[string]any{"schedule": pdSchedule{ID: "P2", Type: "schedule", Zone: "Etc/UTC", Layers: []layer{}}}}, list(crossing), "identity, model, layers or time zone changed"},
		{"zone changed", pdfake.Fault{Status: 200, Body: map[string]any{"schedule": pdSchedule{ID: "P1", Type: "schedule", Zone: "Europe/Berlin", Layers: []layer{}}}}, list(crossing), "identity, model, layers or time zone changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := pdfake.New(t, "test-key")
			src.Fail("/schedules/P1", detail(clipped), tc.render)
			src.Fail("/schedules/P1/overrides", list(crossing), tc.records)
			item, err := (Step{PD: src.Client()}).readSchedule(t.Context(), layerAPI, "P1", "Etc/UTC", start)
			if err != nil || item.Preview == nil {
				t.Fatalf("read schedule: %v, preview=%+v", err, item.Preview)
			}
			p := item.Preview
			if tc.problem != "" {
				if !strings.Contains(p.Problem, tc.problem) {
					t.Fatalf("want %q, got %q", tc.problem, p.Problem)
				}
				return
			}
			if p.Problem != "" || !p.Window.End.Equal(crossing.End) || !slices.Equal(p.Overrides, winners) {
				t.Fatalf("expected all three confirmed winners through %s, got %+v", crossing.End, p)
			}
			req := src.Requests()
			if len(req) != 4 {
				t.Fatalf("want two bounded pairs of reads, got %+v", req)
			}
			for i, until := range []time.Time{horizon.Add(16 * time.Minute), horizon, crossing.End.Add(16 * time.Minute), crossing.End} {
				path, zone := "/schedules/P1", "Etc/UTC"
				if i%2 == 1 {
					path, zone = path+"/overrides", ""
				}
				if q := req[i].Query; req[i].Path != path || q.Get("time_zone") != zone || q.Get("since") != stamp(start) || q.Get("until") != stamp(until) || q.Get("overflow") != "true" {
					t.Errorf("unexpected query %v", q)
				}
			}
		})
	}
	t.Run("a second crossing has a subsecond end", func(t *testing.T) {
		later := e(1, 4, "B")
		later.End = later.End.Add(time.Millisecond)
		want := []entry{e(-3, 1, "A"), later}
		src := pdfake.New(t, "test-key")
		src.Fail("/schedules/P1", detail(clipped), detail([]entry{want[0], e(1, 3, "B")}), detail(want))
		src.Fail("/schedules/P1/overrides", list(crossing), list(later, crossing), list(crossing, later))
		item, err := (Step{PD: src.Client()}).readSchedule(t.Context(), layerAPI, "P1", "Etc/UTC", start)
		if err != nil || item.Preview == nil || item.Preview.Problem != "" || !item.Preview.Window.End.Equal(later.End) || !slices.Equal(item.Preview.Overrides, want) {
			t.Fatalf("preview=%+v error=%v", item.Preview, err)
		}
		req := src.Requests()
		if len(req) != 6 || req[4].Query.Get("until") != "2027-12-22T04:16:01Z" || req[5].Query.Get("until") != "2027-12-22T04:00:01Z" {
			t.Fatalf("want enclosing whole-second reads through the last override end, got %+v", req)
		}
	})
}

func TestIncompleteV2OverrideReadRequiresManualStaging(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   any
		want   string
	}{
		{"denied", 403, nil, "reading PagerDuty v2 overrides"},
		{"missing list", 200, map[string]any{}, "incomplete v2 override list"},
		{"null list", 200, map[string]any{"overrides": nil}, "incomplete v2 override list"},
		{"more results", 200, map[string]any{"overrides": []entry{}, "more": true}, "incomplete v2 override list"},
		{"missing rows", 200, map[string]any{"overrides": []entry{}, "total": 1}, "incomplete v2 override list"},
		{"missing first page", 200, map[string]any{"overrides": []entry{}, "offset": 1}, "incomplete v2 override list"},
		{"invalid record", 200, map[string]any{"overrides": []entry{{}}}, "invalid interval or responder"},
		{"empty list contradicts render", 200, map[string]any{"overrides": []entry{}}, "does not cover rendered responder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := pdfake.New(t, "test-key")
			serveSpringOverlap(t, src)
			src.Fail("/schedules/P1/overrides", pdfake.Fault{Status: tc.status, Body: tc.body})
			step := Step{PD: src.Client(), Stage: true}
			item, err := step.readSchedule(t.Context(), layerAPI, "P1", "America/New_York", at("2027-03-12T13:40:00Z"))
			if err != nil || item.Model != "v2" || item.Preview == nil || !strings.Contains(item.Preview.Problem, tc.want) {
				t.Fatalf("inventory=%+v preview=%+v error=%v", item, item.Preview, err)
			}
			plan := run.Planned{Items: []review.Item{{Key: scheduleKey("P1"), PagerDuty: &review.Ref{Type: "schedule", ID: "P1"}}}}
			if err := step.stage(&plan, run.PlanInput{}, map[string]inventory{"P1": item}, nil); err != nil || len(plan.Items) != 1 || plan.Items[0].Action != review.Manual {
				t.Fatalf("staging plan=%+v error=%v", plan, err)
			}
		})
	}
}
