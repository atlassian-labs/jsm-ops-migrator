package schedules

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func newCutoverEvent(start time.Time, width time.Duration, zone, rule string, users ...string) shiftEvent {
	e := shiftEvent{reference: reference{"E1"}, Start: shiftTime{start, zone}, End: shiftTime{start.Add(width), zone},
		Since: start, Recurrence: []string{"RRULE:" + rule}, Strategy: shiftStrategy{Type: "rotating_member_assignment_strategy", Turns: 1}}
	for _, u := range users {
		e.Strategy.Members = append(e.Strategy.Members, shiftMember{"user_member", u})
	}
	return e
}

type cutoverTimes struct {
	planned, start time.Time
	afterEnable    bool
	lastPage       time.Time // Optional clock advance on receipt of the final timeline page.
}

// Apply the approved event against fresh source data and independently supplied
// JSM intervals. Count PATCHes so a misleading run message cannot pass the test.
func checkChangedEvent(t *testing.T, times cutoverTimes, approved, live shiftEvent, teams []reference, pdEntries, jsmEntries []entry, reason string) {
	t.Helper()
	lane := map[string][]entry{"rotation/R1/event/E1": jsmEntries}
	checkEventCutover(t, times, approved, live, teams, pdEntries, stagedEvent{base: lane, final: lane}, reason)
}

type stagedEvent struct {
	base, final map[string][]entry // Independently supplied intervals per staged rotation.
	overrides   []shiftOverride
}

func checkEventCutover(t *testing.T, times cutoverTimes, approved, live shiftEvent, teams []reference, pdEntries []entry, stagedData stagedEvent, reason string) {
	t.Helper()
	loc, err := time.LoadLocation(approved.Start.Zone)
	if err != nil {
		t.Fatal(err)
	}
	d := destination{Source: "P1", Name: "Support", Model: "v3", Zone: loc.String(), Window: period{times.planned, times.planned.In(loc).AddDate(1, 0, 0)}}
	p := preview{Window: d.Window}
	rotations, err := p.eventRotations("R1", approved, loc, new([]string))
	if err != nil {
		t.Fatal(err)
	}
	parent := review.Ref{Type: staged, ID: "target"}
	parentKey := scheduleKey(d.Source)
	deps := run.Results{parentKey: {State: review.Done, JSM: &parent}}
	var children []review.Item
	rotationIDs := map[string]string{}
	for i, r := range rotations {
		jrot := review.Ref{Type: rotationKind, ID: "J" + strconv.Itoa(i+1)}
		rotationIDs[r.SourceKey] = jrot.ID
		key := parentKey + "/" + r.SourceKey
		payload, err := json.Marshal(proposal{destination: d, Rotation: &r})
		if err != nil {
			t.Fatal(err)
		}
		child := review.Item{Key: key, Action: review.Verify, PagerDuty: sourceRef(key, rotationKind), JSM: &jrot, Payload: payload, DependsOn: []string{parentKey}}
		users := append([]string(nil), r.Participants...)
		for _, o := range stagedData.overrides {
			users = append(users, o.To.User)
		}
		for _, u := range users {
			if u == noOne {
				continue
			}
			child.DependsOn = append(child.DependsOn, userKey(u))
			deps[userKey(u)] = run.Result{State: review.Done, JSM: &review.Ref{Type: "user", ID: "account-" + u}}
		}
		children = append(children, child)
		deps[key] = run.Result{State: review.Done, JSM: &jrot}
	}
	items, why, err := d.planTimeline(children, "activate", parent, "", p)
	if err != nil || why != "" {
		t.Fatal(why, err)
	}
	pd, site := pdfake.New(t, "test-key"), newSite(t)
	src := pdSchedule{ID: d.Source, Name: d.Name, Type: "schedule_v3", Zone: d.Zone, Teams: teams, Rotations: []shiftRotation{{reference{"R1"}, []shiftEvent{live}}}, Custom: []customShift{}, Final: rendered{Assignments: []computedShift{}}}
	for _, e := range pdEntries {
		assignment := computedShift{Start: e.Start, End: e.End, Member: shiftMember{"user_member", e.User.ID}}
		assignment.Source.Rotation = "R1"
		src.Final.Assignments = append(src.Final.Assignments, assignment)
	}
	pd.Answer("/v3/schedules/P1/overrides", map[string]any{"overrides": append([]shiftOverride{}, stagedData.overrides...)})
	pd.AnswerWith("/v3/schedules/P1", func(q url.Values) any {
		window := period{at(q.Get("since")), at(q.Get("until"))}
		snapshot := src
		snapshot.Final.Assignments = []computedShift{}
		for _, assignment := range src.Final.Assignments {
			if _, ok := intersect(period{assignment.Start, assignment.End}, window); ok {
				snapshot.Final.Assignments = append(snapshot.Final.Assignments, assignment)
			}
		}
		return map[string]any{"schedule": snapshot}
	})
	target := site.OpsPath(schedulesPath + "/target")
	body := d.body(deps)
	body.ID = parent.ID
	site.Answer("GET", target, 200, body)
	mockActivationRotations(t, site, target, children, deps)
	site.AnswerWith("PATCH", target, func(url.Values) (int, any) { *body.Enabled = true; return 200, body })
	site.List("GET", target+"/overrides", "values", nil)
	var receivedLastPage atomic.Bool
	site.AnswerWith("GET", target+"/timeline", func(q url.Values) (int, any) {
		start := at(q.Get("date")).In(loc)
		months, err := strconv.Atoi(q.Get("interval"))
		if err != nil {
			return 400, nil
		}
		end := start.AddDate(0, months, 0)
		if (!times.afterEnable || *body.Enabled) && !times.lastPage.IsZero() && !end.Before(times.start.In(loc).AddDate(1, 0, 0)) {
			receivedLastPage.Store(true)
		}
		layer := func(entries map[string][]entry) map[string]any {
			var rows []map[string]any
			for key, id := range rotationIDs {
				var periods []map[string]any
				for _, e := range entries[key] {
					if span, ok := intersect(period{e.Start, e.End}, period{start, end}); ok {
						periods = append(periods, map[string]any{"startDate": span.Start, "endDate": span.End, "type": "base", "responder": responder{"user", "account-" + e.User.ID}})
					}
				}
				rows = append(rows, map[string]any{"id": id, "periods": periods})
			}
			return map[string]any{"rotations": rows}
		}
		return 200, map[string]any{"startDate": start, "endDate": end, "baseTimeline": layer(stagedData.base), "finalTimeline": layer(stagedData.final)}
	})
	step := Step{PD: pd.Client(), Ops: ops.New(site.Client(), "cloud"), now: func() time.Time {
		if receivedLastPage.Load() {
			return times.lastPage
		}
		return times.start
	}}
	out, err := step.Apply(t.Context(), items[len(items)-1], deps)
	patches := 0
	for _, req := range site.Requests() {
		if req.Method == "PATCH" {
			patches++
		}
	}
	if !times.lastPage.IsZero() && !receivedLastPage.Load() {
		t.Fatal("verification did not reach the last page")
	}
	if times.afterEnable {
		if patches != 1 || out.Declined || out.JSM != nil || out.Status != 200 || err != nil || !out.UpdateMismatch || len(out.Messages) == 0 || !strings.Contains(out.Messages[len(out.Messages)-1].Text, reason) {
			t.Fatalf("activation accepted after expiry: %+v %v", out, err)
		}
		return
	}
	if reason == "" {
		if err != nil || patches != 1 || out.Declined || out.JSM == nil {
			t.Fatalf("enable PATCHes = %d, outcome = %+v, error = %v", patches, out, err)
		}
		return
	}
	if err != nil || patches != 0 || !out.Declined || len(out.Messages) == 0 || !strings.Contains(out.Messages[0].Text, reason) {
		t.Fatalf("enable PATCHes = %d, outcome = %+v, error = %v", patches, out, err)
	}
}

func TestCutoverRechecksLiveCycle(t *testing.T) {
	now := at("2027-01-04T00:00:00Z")
	start := at("2027-12-20T00:00:00Z")
	handoff := start.AddDate(0, 0, 28)
	end := handoff.AddDate(0, 0, 28)
	approved := newCutoverEvent(start, 7*24*time.Hour, "Etc/UTC", "FREQ=WEEKLY", "A")
	live := newCutoverEvent(start, 7*24*time.Hour, "Etc/UTC", "FREQ=WEEKLY", "A", "B")
	live.Strategy.Turns = 4
	checkChangedEvent(t, cutoverTimes{planned: now, start: now}, approved, live, []reference{}, []entry{{start, handoff, reference{"A"}}, {handoff, end, reference{"B"}}}, []entry{{start, end, reference{"A"}}}, "cycle")
}

func TestCutoverRechecksSourceOwner(t *testing.T) {
	now := at("2027-01-05T00:00:00Z")
	start := now.AddDate(0, 0, 1)
	e := newCutoverEvent(start, time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "A")
	entries := []entry{{start, start.Add(time.Hour), reference{"A"}}}
	checkChangedEvent(t, cutoverTimes{planned: now, start: now}, e, e, []reference{{"new-team"}}, entries, entries, "owner")
}

func TestCutoverChecksLastTurnAfterRepeatedHour(t *testing.T) {
	now := at("2026-11-07T08:30:00Z")
	start := at("2027-11-07T06:30:00Z") // Second 01:30 in New York.
	e := newCutoverEvent(start, time.Hour, "America/New_York", "FREQ=HOURLY", "A", "B", "C", "D")
	var entries []entry
	for i, u := range []string{"A", "B", "C", "D"} {
		begin := start.Add(time.Duration(i) * time.Hour)
		entries = append(entries, entry{begin, begin.Add(time.Hour), reference{u}})
	}
	checkChangedEvent(t, cutoverTimes{planned: now, start: now}, e, e, []reference{}, entries, entries[:3], "2027-11-07T09:30:00Z to 2027-11-07T10:30:00Z")
}

func TestCutoverRechecksRemainingShifts(t *testing.T) {
	planned := at("2027-01-05T00:00:00Z")
	e := newCutoverEvent(planned.AddDate(0, 0, 1), time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "A")
	checkChangedEvent(t, cutoverTimes{planned: planned, start: planned.AddDate(0, 0, 2)}, e, e, []reference{}, nil, nil, "No active or upcoming shifts")
}

func TestCutoverSpringForwardOverride(t *testing.T) {
	now := at("2026-03-13T12:00:00Z")
	start := at("2027-03-12T07:30:00Z") // 02:30 EST. Two local days later, 02:30 does not exist.
	e := newCutoverEvent(start, 12*time.Hour, "America/New_York", "FREQ=HOURLY;INTERVAL=12", "A", "B", "C", "D")
	gap := at("2027-03-14T06:30:00Z")
	jump := at("2027-03-14T07:00:00Z")
	end := start.Add(48 * time.Hour)
	var base []entry
	for i, user := range []string{"A", "B", "C"} {
		begin := start.Add(time.Duration(i) * 12 * time.Hour)
		base = append(base, entry{begin, begin.Add(12 * time.Hour), reference{user}})
	}
	// The clocks jump during D's turn. Only PagerDuty has the C override.
	last := start.Add(36 * time.Hour)
	next := entry{jump, end, reference{"A"}}
	final := append([]entry(nil), base...)
	final = append(final, entry{last, gap, reference{"D"}}, entry{gap, jump, reference{"C"}}, next)
	base = append(base, entry{last, jump, reference{"D"}}, next)
	checkChangedEvent(t, cutoverTimes{planned: now, start: now}, e, e, []reference{}, final, base,
		"Final timeline for rotation/R1 differs from 2027-03-14T06:30:00Z to 2027-03-14T07:00:00Z: expected C, got D")
}

func TestCutoverLastShiftExpiresDuringVerification(t *testing.T) {
	planned := at("2027-01-05T00:00:00Z")
	start := planned.AddDate(0, 0, 1)
	end := start.Add(time.Hour)
	e := newCutoverEvent(start, time.Hour, "Etc/UTC", "FREQ=DAILY;COUNT=1", "A")
	entries := []entry{{start, end, reference{"A"}}}
	t.Run("expires on post-enable read", func(t *testing.T) {
		times := cutoverTimes{planned: planned, start: end.Add(-time.Second), lastPage: end, afterEnable: true}
		checkChangedEvent(t, times, e, e, []reference{}, entries, entries, "No active or upcoming shifts")
	})
	for _, tc := range []struct {
		name   string
		finish time.Time
		reason string
	}{
		{"before end", end.Add(-time.Nanosecond), ""},
		{"at end", end, "No active or upcoming shifts"},
		{"after end", end.Add(time.Second), "No active or upcoming shifts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			times := cutoverTimes{planned: planned, start: end.Add(-time.Second), lastPage: tc.finish}
			checkChangedEvent(t, times, e, e, []reference{}, entries, entries, tc.reason)
		})
	}
}

func TestCutoverExpiryUsesLiveShiftCoverage(t *testing.T) {
	planned := at("2027-01-05T00:00:00Z")
	start := planned.AddDate(0, 0, 1)
	end := start.Add(time.Hour)
	approved := newCutoverEvent(start, time.Hour, "Etc/UTC", "FREQ=DAILY", "A")
	times := cutoverTimes{planned: planned, start: end.Add(-time.Second), lastPage: end.Add(time.Second)}
	entries := []entry{{start, end, reference{"A"}}}
	t.Run("effective until falls after the last assignment", func(t *testing.T) {
		live := approved
		live.Until = end.Add(time.Hour)
		checkChangedEvent(t, times, approved, live, []reference{}, entries, entries, "No active or upcoming shifts")
	})
	t.Run("another finite shift is upcoming", func(t *testing.T) {
		live := approved
		live.Until = end.AddDate(0, 0, 1)
		both := []entry{entries[0], {start.AddDate(0, 0, 1), live.Until, reference{"A"}}}
		checkChangedEvent(t, times, approved, live, []reference{}, both, both, "")
	})
}
