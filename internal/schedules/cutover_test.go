package schedules

import (
	"encoding/json"
	"maps"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

type liveCase struct {
	mode, model, fault, wantDiff string
}

func TestCutoverComparesBothLiveLayersBeforeActivation(t *testing.T) {
	for _, tc := range []liveCase{
		{"verify", "v2", "", ""}, {"activate", "v2", "", ""}, {"verify", "v3", "", ""}, {"activate", "v3", "", ""},
		{activeCheck, "v2", "", ""}, {activeCheck, "v3", "", ""},
		{activeCheck, "v2", "new gap on both sides", "lost reviewed coverage"},
		{activeCheck, "v3", "new gap on both sides", "lost reviewed coverage"},
		{activeCheck, "v2", "lower layer leaks", "Base timeline differs"},
		{activeCheck, "v3", "scoped override suppresses peer", "Final timeline for rotation/R2 differs"},
		{activeCheck, "v2", "disabled during verification", "enabled state"},
		{"activate", "v2", "legacy zone", ""},
		{"activate", "v2", "different legacy zone", "time zone changed"},
		{"verify", "v2", "different legacy zone", "time zone changed"},
		{activeCheck, "v2", "different legacy zone", "time zone changed"},
		{activeCheck, "v3", "different zone", "time zone changed"},
		{"activate", "v2", "different summer offset", "time zone"},
		{"activate", "v2", "reviewed rounding", ""},
		{"activate", "v2", "reviewed rounding with other drift", "Final timeline differs"},
		{"activate", "v2", "unreviewed rounding", "unreviewed time change"},
		{"activate", "v2", "lower layer leaks", "Base timeline differs"},
		{"activate", "v2", "longer live layer cycle", "rotation cycle"},
		{"activate", "v2", "explicit team still eligible", ""},
		{"activate", "v2", "implicit team now ambiguous", "owner"},
		{"verify", "v2", "source teams omitted", "owner"},
		{"activate", "v2", "short drift", "Final timeline differs"},
		{"verify", "v2", "override read denied", "read error"},
		{"activate", "v2", "override read denied", "No enable request was sent"},
		{"activate", "v2", "override list incomplete", "incomplete v2 override list"},
		{"activate", "v2", "override missing from list", "does not cover rendered responder"},
		{"verify", "v2", "override missing from render", "do not cover the listed override"},
		{"activate", "v2", "override absent from final", "PagerDuty layer replay differs"},
		{"activate", "v2", "override ends at cutoff", ""},
		{"activate", "v2", "override ends at fractional cutoff", ""},
		{"activate", "v2", "override crosses cutoff", "beyond the verification window"},
		{"activate", "v2", "override crosses fractional cutoff", "beyond the verification window"},
		{"activate", "v2", "missing base", "omitted"},
		{"activate", "v2", "unexpected expanded responder", "different expanded responders"},
		{"activate", "v3", "scoped override suppresses peer", "Final timeline for rotation/R2 differs"},
		{"activate", "v3", "wrong override scope", "Final timeline for custom/CS differs"},
		{"activate", "v3", "incomplete last page", "incomplete"},
		{"activate", "v3", "child declined", "unavailable"},
		{"verify", "v2", "active at read", ""}, {"activate", "v2", "active at read", ""},
		{"activate", "v2", "gap after read", "Final timeline differs"},
		{"activate", "v2", "running alias", "cover-now"},
		{"activate", "v2", "override inventory failed", "No enable request was sent"},
		{"activate", "v2", "page exceeds limit", "730 days"},
		{"verify", "v2", "window in future", "has not started"},
		{"activate", "v2", "window expired", "has expired"},
		{"activate", "v2", "PagerDuty read failed", "No enable request was sent"},
		{"verify", "v2", "PagerDuty read failed", "read error"},
		{"activate", "v2", "timeline read failed", "No enable request was sent"},
		{"activate", "v2", "parent read failed", "No enable request was sent"},
		{"activate", "v2", "second parent read failed", "No enable request was sent"},
	} {
		t.Run(tc.model+"/"+tc.mode+"/"+tc.fault, func(t *testing.T) { testLiveCutover(t, tc) })
	}
}

func testLiveCutover(t *testing.T, tc liveCase) {
	t.Helper()
	pd, site := pdfake.New(t, "test-key"), newSite(t)
	now := at("2027-01-03T00:00:00Z")
	if strings.HasSuffix(tc.fault, "fractional cutoff") {
		now = now.Add(-500 * time.Millisecond)
	}
	zone := "Etc/UTC"
	if tc.model == "v2" {
		zone = "America/New_York"
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	d := destination{Source: "P1", Name: "Support", Model: tc.model, Zone: zone, Window: period{now, now.In(loc).AddDate(1, 0, 0)}}
	d.Active = tc.mode == activeCheck
	switch tc.fault {
	case "window in future":
		d.Window.Start = now.Add(time.Second)
	case "window expired":
		d.Window.Start, d.Window.End = now.AddDate(-1, 0, 0), now
	case "page exceeds limit":
		d.Window.End = now.AddDate(2, 0, -1)
	}
	parent := review.Ref{Type: staged, ID: "target"}
	parentKey := scheduleKey(d.Source)
	deps := run.Results{parentKey: {State: review.Done, JSM: &parent}}
	data := func(o any) json.RawMessage {
		t.Helper()
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	ownerChoice := ""
	if tc.fault == "explicit team still eligible" || tc.fault == "implicit team now ambiguous" {
		d.OwnerKey = "teams/T/operations"
		deps[d.OwnerKey] = run.Result{State: review.Done, JSM: &review.Ref{Type: "team", ID: "jsm-team"}}
		if tc.fault == "explicit team still eligible" {
			ownerChoice = "T"
		}
	}
	parentItem := review.Item{Key: parentKey, Action: review.Verify, PagerDuty: &review.Ref{Type: "schedule", ID: d.Source}, JSM: &parent, Payload: data(proposal{destination: d})}
	if d.OwnerKey != "" {
		parentItem.DependsOn = append(parentItem.DependsOn, d.OwnerKey)
	}
	for _, user := range []string{"A", "B", "C", "D"} {
		key := userKey(user)
		deps[key] = run.Result{State: review.Done, JSM: &review.Ref{Type: "user", ID: "account-" + user}}
		parentItem.DependsOn = append(parentItem.DependsOn, key)
	}
	group := []review.Item{parentItem}
	sourceIDs := []string{"rotation/R1", "rotation/R2", "custom/CS"}
	if tc.model == "v2" {
		sourceIDs = sourceIDs[:2]
	}
	for j, key := range sourceIDs {
		r := rotation{Layer: key, SourceKey: key, Participants: []string{"A"}, Type: "daily", Length: 1, StartDate: now}
		child := review.Item{Key: parentKey + "/" + key, Action: review.Verify, PagerDuty: sourceRef(parentKey+"/"+key, rotationKind),
			JSM: &review.Ref{Type: rotationKind, ID: "J" + strconv.Itoa(j+1)}, Payload: data(proposal{destination: d, Rotation: &r})}
		group = append(group, child)
		deps[child.Key] = run.Result{State: review.Done, JSM: child.JSM}
	}
	var timing timingChanges
	if strings.HasPrefix(tc.fault, "reviewed rounding") {
		start := at("2027-01-04T09:00:00Z")
		timing = timingChanges{{Source: "R1", Edge: "start", From: start.Add(10 * time.Minute), To: start}}
	}
	approved := preview{Timing: timing}
	if tc.fault == "new gap on both sides" {
		approved.Coverage = []period{d.Window}
	}
	plan, reason, err := d.planTimeline(group, tc.mode, parent, ownerChoice, approved)
	if err != nil || reason != "" {
		t.Fatal(reason, err)
	}
	item := plan[len(plan)-1]
	if tc.fault == "child declined" {
		deps[group[1].Key] = run.Result{State: review.Declined}
	}
	// The site generated its first page between the request and its receipt.
	observed := now
	if tc.fault == "active at read" || tc.fault == "gap after read" {
		observed = now.Add(1100 * time.Millisecond)
	}
	step := Step{PD: pd.Client(), Ops: ops.New(site.Client(), "cloud"), now: func() time.Time {
		for _, req := range site.Requests() {
			if strings.HasSuffix(req.Path, "/timeline") {
				return observed
			}
		}
		return now
	}}
	target := site.OpsPath(schedulesPath + "/target")
	body := d.body(deps)
	body.ID = "target"
	*body.Enabled = d.Active
	if tc.fault == "different summer offset" {
		body.Zone = "America/Bogota"
	}
	site.Answer("GET", target, 200, body)
	switch tc.fault {
	case "running alias":
		site.List("GET", target+"/overrides", "values", []any{overrideBody{Alias: "cover-now", Start: now, End: now.Add(time.Hour)}})
	case "override inventory failed":
		site.Answer("GET", target+"/overrides", 403, nil)
	default:
		site.List("GET", target+"/overrides", "values", nil)
	}
	site.Answer("PATCH", target, 200, map[string]any{"id": parent.ID, "enabled": true})
	hour := func(n int) time.Time { return at("2027-01-04T00:00:00Z").Add(time.Duration(n) * time.Hour) }
	piece := func(a, b int, user string) map[string]any {
		return map[string]any{"startDate": hour(a), "endDate": hour(b), "type": "base", "responder": responder{Type: "user", ID: "account-" + user}}
	}
	rot := func(id string, entries ...map[string]any) map[string]any {
		if len(entries) == 0 {
			return map[string]any{"id": id}
		}
		return map[string]any{"id": id, "periods": entries}
	}
	var base, final []map[string]any
	cutoff := int(at("2028-01-03T00:00:00Z").Sub(hour(0)) / time.Hour)
	if tc.model == "v2" {
		entryAt := func(a, b int, u string) entry { return entry{hour(a), hour(b), reference{u}} }
		source := pdSchedule{ID: "P1", Type: "schedule", Zone: zone, Teams: []reference{}, Layers: []layer{
			{reference: reference{"R1"}, rendered: rendered{Entries: []entry{entryAt(9, 17, "A")}}},
			{reference: reference{"R2"}, rendered: rendered{Entries: []entry{entryAt(12, 20, "C")}}},
		}, Final: rendered{Entries: []entry{entryAt(9, 13, "A"), entryAt(13, 15, "B"), entryAt(15, 17, "A"), entryAt(17, 20, "C")}}}

		for j := range source.Layers {
			l := &source.Layers[j]
			e := l.Entries[0]
			l.Start, l.Anchor, l.End = e.Start, e.Start, e.End
			l.Turn, l.Users, l.Restrictions = 86400, []layerUser{{e.User}}, []restriction{}
		}
		switch tc.fault {
		case "legacy zone":
			source.Zone = "Eastern Time (US & Canada)"
		case "different legacy zone":
			source.Zone = "Central Time (US & Canada)"
		case "explicit team still eligible", "implicit team now ambiguous":
			source.Teams = []reference{{"extra"}, {"T"}}
		case "reviewed rounding", "reviewed rounding with other drift", "unreviewed rounding":
			later := hour(9).Add(10 * time.Minute)
			source.Layers[0].Start = later
			source.Layers[0].Entries[0].Start = later
			source.Final.Entries[0].Start = later
		case "source teams omitted":
			source.Teams = nil
		case "longer live layer cycle":
			// A 400-day participant cycle outlasts the approved one-year read.
			layer := &source.Layers[0]
			layer.End = time.Time{}
			layer.Turn, layer.Users = 200*86400, []layerUser{{reference{"A"}}, {reference{"B"}}}
		}
		base = []map[string]any{rot("J1", piece(9, 17, "A")), rot("J2", piece(17, 20, "C"))}
		if tc.fault == "lower layer leaks" {
			base[1] = rot("J2", piece(12, 20, "C"))
		}
		late := piece(17, 20, "C")
		if tc.fault == "unexpected expanded responder" {
			late["flattenedResponders"] = []responder{{"user", "account-D"}}
		}
		if tc.fault == "short drift" || tc.fault == "reviewed rounding with other drift" {
			late["startDate"] = hour(17).Add(time.Second)
		}
		final = []map[string]any{rot("J1", piece(9, 13, "A"), piece(13, 15, "B"), piece(15, 17, "A")), rot("J2", late)}
		if observed.After(now) {
			active := entry{now.Add(-time.Hour), now.Add(time.Hour), reference{"A"}}
			source.Layers[0].Entries = append(source.Layers[0].Entries, active)
			source.Final.Entries = append(source.Final.Entries, active)
			current := func(start time.Time) map[string]any {
				return map[string]any{"startDate": start, "endDate": active.End, "type": "base", "responder": responder{"user", "account-A"}}
			}
			base[0]["periods"] = append(base[0]["periods"].([]map[string]any), current(active.Start))
			serverNow := now.Add(943 * time.Millisecond)
			if tc.fault == "gap after read" {
				serverNow = observed.Add(time.Millisecond)
			}
			final[0]["periods"] = append(final[0]["periods"].([]map[string]any), current(serverNow))
		}
		source.Overrides.Entries = []entry{entryAt(13, 15, "B")}
		pd.Answer("/schedules/P1/overrides", map[string]any{"overrides": source.Overrides.Entries})
		switch tc.fault {
		case "override read denied":
			pd.Fail("/schedules/P1/overrides", pdfake.Fault{Status: 403})
		case "override list incomplete":
			pd.Answer("/schedules/P1/overrides", map[string]any{"overrides": source.Overrides.Entries, "more": true})
		case "override missing from list":
			pd.Answer("/schedules/P1/overrides", map[string]any{"overrides": []entry{}})
		case "override missing from render":
			source.Overrides.Entries = []entry{}
		case "override absent from final":
			source.Final.Entries[1].User = reference{"A"}
		}
		if strings.HasSuffix(tc.fault, "cutoff") {
			// The rendered override stops at midnight for either request cutoff.
			l := &source.Layers[0]
			l.End = hour(cutoff + 4)
			l.Entries = append(l.Entries, entryAt(cutoff-3, cutoff+4, "A"))
			clipped := entryAt(cutoff-2, cutoff, "B")
			source.Overrides.Entries = append(source.Overrides.Entries, clipped)
			source.Final.Entries = append(source.Final.Entries, entryAt(cutoff-3, cutoff-2, "A"), clipped)
			listed := clipped
			if strings.Contains(tc.fault, "crosses") {
				listed.End = hour(cutoff + 3)
			}
			pd.Answer("/schedules/P1/overrides", map[string]any{"overrides": []entry{entryAt(13, 15, "B"), listed}})
		}
		pd.Answer("/schedules/P1", map[string]any{"schedule": source})
	} else {
		source := shiftJSON(t, "based")
		if tc.fault == "different zone" {
			source = json.RawMessage(strings.Replace(string(source), "Etc/UTC", "Europe/Berlin", 1))
		}
		pd.Answer("/v3/schedules/P1", source)
		pd.Answer("/v3/schedules/P1/overrides", shiftJSON(t, "overrides"))
		base = []map[string]any{rot("J1", piece(9, 17, "A"), piece(57, 65, "B")), rot("J2", piece(12, 16, "C")), rot("J3", piece(10, 14, "D"))}
		final = []map[string]any{rot("J1", piece(9, 11, "A"), piece(11, 13, "B"), piece(13, 17, "A"), piece(57, 65, "B")),
			rot("J2", piece(12, 16, "C")), rot("J3", piece(10, 12, "D"), piece(13, 14, "D"))}
		if tc.fault == "scoped override suppresses peer" {
			final[1] = rot("J2", piece(13, 16, "C"))
		}
		if tc.fault == "wrong override scope" {
			// Swapping two rotations leaves the responder union intact.
			final[1]["periods"], final[2]["periods"] = final[2]["periods"], final[1]["periods"]
		}
	}
	month := time.Date(now.In(loc).Year(), now.In(loc).Month(), 1, 0, 0, 0, 0, loc)
	for i, n := range []int{6, 6, 1} {
		end := month.AddDate(0, n, 0)
		b, f := base, final
		if i > 0 {
			b = nil
			for j := range sourceIDs {
				b = append(b, rot("J"+strconv.Itoa(j+1)))
			}
			f = b
		}
		if i == 2 && strings.HasSuffix(tc.fault, "cutoff") {
			b = []map[string]any{rot("J1", piece(cutoff-3, cutoff+4, "A")), rot("J2")}
			f = []map[string]any{rot("J1", piece(cutoff-3, cutoff-2, "A"), piece(cutoff-2, cutoff, "B"), piece(cutoff, cutoff+4, "A")), rot("J2")}
		}
		page := map[string]any{"startDate": month, "endDate": end, "baseTimeline": map[string]any{"rotations": b}, "finalTimeline": map[string]any{"rotations": f}}
		if tc.fault == "incomplete last page" && i == 2 {
			page["endDate"] = end.Add(-time.Hour)
		}
		if tc.fault == "missing base" && i == 0 {
			delete(page, "baseTimeline")
		}
		if tc.fault == "timeline read failed" && i == 0 {
			site.Fail("GET", target+"/timeline", jsmfake.Fault{Status: 403})
		} else {
			site.Fail("GET", target+"/timeline", jsmfake.Fault{Status: 200, Body: page})
		}
		month = end
	}
	switch tc.fault {
	case "PagerDuty read failed":
		pd.Fail("/schedules/P1", pdfake.Fault{Status: 403})
	case "parent read failed":
		site.Fail("GET", target, jsmfake.Fault{Status: 403})
	case "disabled during verification":
		disabled := body
		disabled.Enabled = new(bool)
		site.Fail("GET", target, jsmfake.Fault{Status: 200, Body: body}, jsmfake.Fault{Status: 200, Body: disabled})
	case "second parent read failed":
		site.Fail("GET", target, jsmfake.Fault{Status: 200, Body: body}, jsmfake.Fault{Status: 403})
	}
	out, err := step.Apply(t.Context(), item, deps)
	if strings.HasSuffix(tc.fault, "cutoff") {
		reqs := pd.Requests()
		if len(reqs) != 2 || reqs[1].Query.Get("until") != stamp(hour(cutoff)) {
			t.Fatalf("expected midnight override cutoff, got %v", reqs)
		}
	}
	if tc.wantDiff == "read error" {
		if err == nil || out.Declined {
			t.Fatal("verify must leave the failed read available for resume", out, err)
		}
		for _, req := range site.Requests() {
			if req.Method != "GET" {
				t.Fatal(req)
			}
		}
		return
	}
	if err != nil || out.Declined != (tc.wantDiff != "") {
		t.Fatalf("outcome %+v, error %v", out, err)
	}
	if tc.wantDiff != "" && (len(out.Messages) == 0 || !strings.Contains(out.Messages[0].Text, tc.wantDiff)) {
		t.Fatal(out.Messages)
	}
	if tc.mode == activeCheck && out.Declined && strings.Contains(out.Messages[0].Text, "Cutover blocked") {
		t.Fatal("an enabled schedule is not awaiting cutover", out.Messages)
	}
	switch tc.fault {
	case "different legacy zone", "different zone":
		if !strings.Contains(out.Messages[0].Text, "plan again") {
			t.Fatalf("changed zone requires a fresh plan: %v", out.Messages)
		}
	case "override missing from list", "override missing from render", "override absent from final":
		if !strings.Contains(out.Messages[0].Text, "Run the check again") || !strings.Contains(out.Messages[0].Text, "refresh PagerDuty and plan again") {
			t.Fatalf("missing recovery steps: %v", out.Messages)
		}
	}
	if tc.fault == "gap after read" && !strings.Contains(out.Messages[0].Text, stamp(observed)+" to "+stamp(observed.Add(time.Millisecond))) {
		t.Fatal(out.Messages)
	}
	if tc.wantDiff == "" && (out.JSM == nil || *out.JSM != parent || len(out.Messages) == 0 || out.Messages[0].Code != "schedule_timelines_match") {
		t.Fatal(out)
	}
	var writes, reads int
	for _, req := range site.Requests() {
		if req.Method == "GET" && req.Path == target+"/timeline" {
			reads++
			if req.Query.Get("expand") != "base" || req.Query.Get("intervalUnit") != "months" {
				t.Fatal(req)
			}
		}
		if req.Method != "GET" {
			writes++
			var got map[string]bool
			if req.Method != "PATCH" || req.Path != target || json.Unmarshal(req.Body, &got) != nil || !maps.Equal(got, map[string]bool{"enabled": true}) {
				t.Fatal(req)
			}
		}
	}
	if tc.mode == "activate" && tc.wantDiff == "" {
		if writes != 1 {
			t.Fatalf("writes = %d", writes)
		}
	} else if writes != 0 {
		t.Fatalf("wrote despite read-only check or failed gate: %d", writes)
	}
	if tc.wantDiff == "" {
		if reads != 3 {
			t.Fatalf("timeline reads = %d", reads)
		}
		q := pd.Requests()[0].Query
		end := observed.In(loc).AddDate(1, 0, 0)
		if !strings.Contains(out.Messages[0].Text, stamp(observed)+" to "+stamp(end)) {
			t.Fatal(out.Messages)
		}
		renderEnd := end.Add(16 * time.Minute)
		if q.Get("time_zone") != zone || q.Get("since") != stamp(observed.Truncate(time.Second)) || q.Get("until") != stamp(ceilSecond(renderEnd)) || q.Get("overflow") != "true" || q.Has("include[]") != (tc.model == "v3") {
			t.Fatal(q)
		}
		if tc.model == "v2" {
			reqs := pd.Requests()
			if len(reqs) != 2 || reqs[1].Path != "/schedules/P1/overrides" || reqs[1].Query.Get("since") != q.Get("since") || reqs[1].Query.Get("until") != stamp(ceilSecond(end)) || reqs[1].Query.Get("overflow") != "true" {
				t.Fatal(reqs)
			}
		}
	}
}

func TestExplainedBaseSuppressionRequiresTheExpectedResponder(t *testing.T) {
	// The no-one override is still in effect when the next JSM page begins.
	w := period{at("2027-06-30T23:00:00Z"), at("2027-07-01T03:00:00Z")}
	boundary := at("2027-07-01T00:00:00Z")
	until := boundary.Add(time.Hour)
	r := rotation{Layer: "source", Type: "daily", Length: 1, StartDate: w.Start, Participants: []string{"A"}, SuppressUntil: &until}
	p := proposal{Timeline: &timelineCheck{Rotations: map[string]checkedRotation{"rotation": checkRotation(&r, time.UTC)}}}
	var layer timelineLayer
	raw := `{"rotations":[{"id":"rotation","periods":[{"startDate":"2027-06-30T23:00:00Z","endDate":"2027-07-01T03:00:00Z","type":"base","responder":{"type":"user","id":"account"}}]}]}`
	if err := json.Unmarshal([]byte(raw), &layer); err != nil {
		t.Fatal(err)
	}
	for _, page := range []period{{w.Start, boundary}, {boundary, w.End}} {
		got, err := layer.lanes(p, map[string]string{"account": "A"}, page, time.UTC, true, nil)
		if err != nil || got[""].at(page.Start) != "" || (page.End.After(until) && got[""].at(until) != "A") {
			t.Fatal(page, got, err)
		}
		if _, err := layer.lanes(p, map[string]string{"account": "B"}, page, time.UTC, true, nil); err == nil {
			t.Fatal("unexplained raw base accepted", page)
		}
		got, err = layer.lanes(p, map[string]string{"account": "A"}, page, time.UTC, false, nil)
		if err != nil || got[""].at(page.Start) != "A" {
			t.Fatal("final coverage was masked", page, got, err)
		}
	}
}

func TestRestrictedRotationIncludesRestrictionPhase(t *testing.T) {
	start := at("2027-01-04T00:00:00Z")
	for _, tc := range []struct {
		daily                         bool
		turnHours, members, wantHours int
	}{
		{true, 36, 1, 72}, {false, 10 * 24, 2, 140 * 24}, {false, 10 * 24, 20, 1400 * 24},
	} {
		r := rotation{StartDate: start, Type: "hourly", Length: tc.turnHours, Participants: make([]string, tc.members),
			Restrictions: restrictions{Daily: tc.daily, Windows: []window{{0, 16}}}}
		end := checkRotation(&r, time.UTC).cycleEnd(start, time.UTC)
		// Durations beyond the supported horizon can saturate at three years.
		if tc.wantHours > 2*366*24 {
			if !end.After(start.AddDate(2, 0, 0)) {
				t.Errorf("%+v: cycle stayed within two years", tc)
			}
		} else if !end.Equal(start.Add(time.Duration(tc.wantHours) * time.Hour)) {
			t.Errorf("%+v: got %v", tc, end.Sub(start))
		}
	}
}

// This page preserves the timestamps and shape of a disabled schedule read.
func TestDisabledScheduleAtReceipt(t *testing.T) {
	raw, err := os.ReadFile("testdata/disabled-current-page.json")
	if err != nil {
		t.Fatal(err)
	}
	var page timelinePage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	w := period{at("2026-12-17T12:49:00.900Z"), page.End}
	lane := map[string]timeline{"": {{w, "A"}}}
	p := proposal{Timeline: &timelineCheck{Rotations: map[string]checkedRotation{"rotation-A": {}}}}
	if err := page.compare(p, map[string]string{"account-A": "A"}, coverageLayers{base: lane, final: lane}, w, time.UTC); err != nil {
		t.Fatal(err)
	}
}

func TestCutoverPageEndLimitInScheduleZone(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	last := time.Date(2029, 1, 1, 0, 0, 0, 0, loc)
	start := last.Add(-730 * 24 * time.Hour)
	p := proposal{destination: destination{Window: period{start, start.AddDate(1, 0, 0)}}, Timeline: &timelineCheck{Until: last}}
	if w, err := p.verificationWindow(start, loc); err != nil || !w.End.Equal(last) {
		t.Fatal(w, err)
	}
	p.Timeline.Until = last.Add(time.Millisecond)
	if _, err := p.verificationWindow(start, loc); err == nil {
		t.Fatal("partial month past the last permissible page accepted")
	}
}

func TestCutoverReceiptDiagnosticsAndExpiredOverride(t *testing.T) {
	now := at("2027-01-04T00:00:00Z")
	parent := review.Ref{Type: staged, ID: "target"}
	p := proposal{destination: destination{Source: "P1", OwnerKey: "teams/T1"}, Timeline: &timelineCheck{Expires: map[string]time.Time{"schedules/P1/override/O1": now}}}
	it := review.Item{JSM: &parent, DependsOn: []string{"schedules/P1", "teams/T1", "users/A", "users/B", "schedules/P1/override/O1"}}
	for _, tc := range []struct {
		key     string
		state   review.EntryState
		ref     *review.Ref
		missing string
	}{
		{"", review.Done, nil, ""},
		{"users/B", review.Done, &review.Ref{Type: "user", ID: "A"}, "users/A"},
		{"users/A", review.Done, &review.Ref{Type: "team", ID: "A"}, "users/A"},
		{"schedules/P1", review.Done, &review.Ref{Type: staged, ID: "different"}, "schedules/P1"},
		{"teams/T1", review.Done, &review.Ref{Type: "user", ID: "A"}, "teams/T1"},
		{"schedules/P1/override/O1", review.Declined, nil, "schedules/P1/override/O1"},
	} {
		deps := run.Results{"schedules/P1": {State: review.Done, JSM: &parent}, "teams/T1": {State: review.Done, JSM: &review.Ref{Type: "team", ID: "team"}},
			"users/A": {State: review.Done, JSM: &review.Ref{Type: "user", ID: "A"}}, "users/B": {State: review.Done, JSM: &review.Ref{Type: "user", ID: "B"}},
			"schedules/P1/override/O1": {State: review.Done}}
		if tc.key != "" {
			deps[tc.key] = run.Result{State: tc.state, JSM: tc.ref}
		}
		_, reason := p.checkInputs(it, deps, now)
		if tc.missing == "" {
			if reason != "" {
				t.Fatal(reason)
			}
			if _, reason = p.checkInputs(it, deps, now.Add(-time.Millisecond)); reason == "" {
				t.Fatal("unexpired override without receipt accepted")
			}
		} else if reason == "" || !strings.Contains(reason, tc.missing) || !strings.Contains(reason, "plan again") {
			t.Errorf("%s: %v", tc.key, reason)
		}
	}
}

func TestActivationLookupAfterLostResponse(t *testing.T) {
	site := newSite(t)
	step := Step{Ops: ops.New(site.Client(), "cloud")}
	w := period{at("2027-01-01T00:00:00Z"), at("2028-01-01T00:00:00Z")}
	d := destination{Source: "P1", Name: "Support", Model: "v2", Zone: "Etc/UTC", Window: w}
	ref := review.Ref{Type: staged, ID: "target"}
	parentKey := scheduleKey(d.Source)
	payload, err := json.Marshal(proposal{destination: d, Timeline: &timelineCheck{Until: w.End, Rotations: map[string]checkedRotation{}}})
	if err != nil {
		t.Fatal(err)
	}
	key := parentKey + "/activate"
	it := review.Item{Action: review.Update, Key: key, PagerDuty: sourceRef(key, timelineKind), JSM: &ref, DependsOn: []string{parentKey}, Payload: payload}
	deps := run.Results{parentKey: {State: review.Done, JSM: &ref}}
	// A pre-upgrade plan can still reconcile an outstanding PATCH, but its
	// shorter saved cycles cannot authorize another verification or enable.
	out, err := step.Apply(t.Context(), it, deps)
	if err != nil || !out.Declined || len(out.Messages) == 0 || !strings.Contains(out.Messages[0].Text, "plan again") || len(site.Requests()) != 0 {
		t.Fatal(out, err)
	}
	for _, tc := range []struct {
		enabled, renamed bool
		want             run.LookupOutcome
	}{
		{true, false, run.LookupFound}, {false, false, run.LookupNotFound}, {true, true, run.LookupUnattributed},
	} {
		body := d.body(deps)
		body.ID = ref.ID
		*body.Enabled = tc.enabled
		if tc.renamed {
			body.Name = "Changed"
		}
		site.Answer("GET", site.OpsPath(schedulesPath+"/target"), 200, body)
		got, err := step.Lookup(t.Context(), it, deps, nil)
		if err != nil || got.Outcome != tc.want {
			t.Fatal(tc, got, err)
		}
	}
	for _, req := range site.Requests() {
		if req.Method != "GET" {
			t.Fatal(req)
		}
	}
}

func TestCutoverRequiresStagingReceipts(t *testing.T) {
	d := destination{Source: "P1", Zone: "Etc/UTC"}
	for _, action := range []review.Action{review.Create, review.Manual} {
		for _, mode := range []string{"verify", "activate"} {
			items, why, err := d.planTimeline([]review.Item{{Action: action}}, mode, review.Ref{}, "", preview{})
			if err != nil || len(items) != 0 || !strings.Contains(why, "incomplete") {
				t.Fatal(items, why, err)
			}
		}
	}
}
