package schedules

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

// The site enabled the parent but returned 422 and truncated a running
// override. Exercise both plans through the journal, including the actual
// request order and the live timeline after the handoff.
func TestCheckoutOngoingOverride(t *testing.T) {
	modes := []string{"success", "enabled despite rejection", "delayed start", "read interrupted", "historical split", "historical gap", "expired at enable", "missing final", "truncated detail", "stale list", "lost reply", "rejected enable", "uncertain enable", "rejected override", "unrelated drift"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) { testCheckoutHandoff(t, mode) })
	}
	// The default mode sends the same reviewed items to apply, so every
	// outcome of the enable must block, recover or pass as it does there.
	for _, mode := range modes {
		t.Run("auto "+mode, func(t *testing.T) { testCheckoutHandoff(t, "auto "+mode) })
	}
}

func TestResumeExpiredOverride(t *testing.T) {
	for _, mode := range []string{"resume at end", "resume after end", "resume with history gap", "resume with changed detail", "resume with conflicting list"} {
		t.Run(mode, func(t *testing.T) { testCheckoutHandoff(t, mode) })
		t.Run("auto "+mode, func(t *testing.T) { testCheckoutHandoff(t, "auto "+mode) })
	}
}

func TestStagedOverrideBeganDuringVerification(t *testing.T) {
	site := newSite(t)
	start := at("2027-01-04T10:58:00Z")
	end := start.Add(2 * time.Minute)
	now := start.Add(-time.Second)
	step := Step{Ops: ops.New(site.Client(), "cloud"), now: func() time.Time { return now }}
	alias := overrideBody{Alias: "cover", Start: start, End: end}
	path := schedulesPath + "/J"
	check := &timelineCheck{Expires: map[string]time.Time{"key": end}, StagedOverrides: map[string]assignment{"cover": {Start: start, End: end}}}
	deps := run.Results{"key": {State: review.Done, JSM: &review.Ref{Type: overrideKind, ID: "cover"}}}
	verify := func() error {
		site.List("GET", site.OpsPath(path+"/overrides"), "values", []any{alias})
		_, err := step.listAliases(t.Context(), path, proposal{Timeline: check}, deps)
		return err
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	now = start
	for _, reported := range []time.Time{start, start.Add(time.Minute)} {
		alias.Start = reported
		if err := verify(); err == nil || !strings.Contains(err.Error(), "cover") || !strings.Contains(err.Error(), stamp(end)) || !strings.Contains(err.Error(), "Wait") {
			t.Fatalf("running alias not identified: %v", err)
		}
	}
	now = end
	if err := verify(); err != nil {
		t.Fatal(err)
	}
}

func TestOngoingWholeOverrideFollowsGeneratedExclusion(t *testing.T) {
	first := at("2027-01-04T10:59:20Z")
	second := first.Add(time.Second)
	end := at("2027-01-04T11:00:00Z")
	w := period{first, end.Add(time.Hour)}
	check := timelineCheck{Pending: []remainder{
		{Key: "mask", Scope: "R", assignment: assignment{RotationKey: "rotation", End: end}},
		{Key: "winner", assignment: assignment{User: "B", Start: first.Add(-time.Minute), End: end}},
	}}
	base := timeline{{w, "A"}}
	// A resumes exactly when B ends. The later global override must win
	// over our generated exclusion without changing the adjacent interval.
	want := timeline{{period{first, end}, "B"}, {period{end, w.End}, "A"}}
	projected, err := check.project("R", w, base, base)
	if err != nil || difference("projected", w, want, projected) != "" {
		t.Fatal(projected, err)
	}
	check.writtenAt = map[string]time.Time{"mask": first, "winner": second}
	live := want.within(period{second, w.End})
	got, err := check.project("R", w, base, live)
	if err != nil || difference("handoff", w, want, got) != "" {
		t.Fatal(got, err)
	}
	if _, err := check.project("R", w, base, append(timeline{{period{first, second}, "A"}}, live...)); err == nil {
		t.Fatal("ignored a missing suppression")
	}
}

func testCheckoutHandoff(t *testing.T, mode string) {
	ctx := t.Context()
	// The default mode reaches the same handoff with no mode per pass: the
	// operator's choice of the schedule is all that asks for the enable.
	mode, auto := strings.CutPrefix(mode, "auto ")
	expiredOnResume := strings.HasPrefix(mode, "resume ")
	interruptRead := mode == "read interrupted" || expiredOnResume
	now := at("2027-01-04T10:59:20Z")
	clock := func() time.Time { return now }
	start, end := at("2027-01-04T10:58:00Z"), at("2027-01-04T11:00:00Z")
	first, last := at("2027-01-01T00:00:00Z"), at("2029-01-01T00:00:00Z")
	src, site := pdfake.New(t, "test-key"), newSite(t)
	entryFor := func(a, b time.Time, u string) entry { return entry{a, b, reference{u}} }
	over := entryFor(start, end, "D")
	f := teamFixture()
	f.Name = "Checkout"
	f.Layers = f.Layers[1:]
	f.Layers[0].Entries = []entry{entryFor(first, last, "B")}
	// The raw list has no precedence order. Only D wins the overlap,
	// and the render is clipped at discovery even with overflow enabled.
	f.Overrides.Entries = []entry{entryFor(now, end, "D")}
	f.Final.Entries = []entry{entryFor(first, start, "B"), over, entryFor(end, last, "B")}
	src.List("/schedules", "schedules", []any{reference{"S"}})
	src.List("/v3/schedules", "schedules", nil)
	src.Answer("/schedules/S", map[string]any{"schedule": f})
	src.Answer("/schedules/S/overrides", map[string]any{"overrides": []entry{entryFor(start, end.Add(-time.Second), "C"), over}})
	path := site.OpsPath(schedulesPath)
	target := path + "/J"
	step := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud"), Stage: true, now: clock}
	if auto {
		step.Stage, step.Auto, step.UsersVerified = false, true, true
	}
	engine := journalEngine(t, clock, verifiedUsers{}, mappedTeam{}, &step)
	plan := func() *run.PlanVersion { return refreshShiftPlan(t, engine) }
	apply := func(v *run.PlanVersion) review.Run {
		t.Helper()
		var choices []review.MappingDecision
		for _, u := range []string{"A", "B", "C", "D"} {
			choices = append(choices, review.MappingDecision{PagerDutyID: u, Decision: "accept", AccountID: "account-" + u})
		}
		if _, err := engine.SaveMappingApproval(ctx, v, "admin", choices); err != nil {
			t.Fatal(err)
		}
		result, err := engine.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "admin", At: now, Via: review.ViaFile})
		if err != nil {
			t.Fatal(err)
		}
		return result.Record
	}
	site.List("GET", path, "values", nil)
	v := plan()
	if len(v.Plan.Items) < 7 {
		t.Fatal(v.Plan.Messages)
	}
	p, err := decode(v.Plan.Items[6])
	if err != nil || p.Rotation == nil {
		t.Fatal(err, v.Plan.Messages)
	}
	rot := p.Rotation.body(run.Results{userKey("B"): {JSM: &review.Ref{Type: "user", ID: "account-B"}}})
	rot.ID = "R"
	parent := scheduleBody{ID: "J", Name: f.Name, Team: "JT", Zone: f.Zone, Description: stagedDescription + "S", Enabled: new(bool)}
	site.Answer("POST", path, 201, parent)
	site.Answer("GET", target, 200, parent)
	site.Answer("POST", target+"/rotations", 201, rot)
	site.Answer("GET", target+"/rotations/R", 200, rot)
	site.List("GET", target+"/rotations", "values", []any{rot})
	ovs := target + "/overrides"
	site.List("GET", ovs, "values", nil)
	var made overrideBody
	site.AnswerWith("POST", ovs, func(url.Values) (int, any) {
		if mode == "rejected override" {
			return 422, map[string]any{"message": "override rejected"}
		}
		reqs := site.Requests()
		if err := json.Unmarshal(reqs[len(reqs)-1].Body, &made); err != nil {
			t.Error(err)
		}
		made.Alias = "cover"
		if mode == "delayed start" {
			now = now.Add(1447 * time.Millisecond)
			made.Start = now
		}
		if mode != "stale list" {
			site.List("GET", ovs, "values", []any{made})
		}
		detail := made
		if mode == "truncated detail" {
			detail.End = made.Start.Add(time.Second)
		}
		site.Answer("GET", ovs+"/cover", 200, detail)
		if interruptRead {
			site.Answer("GET", ovs+"/cover", 503, nil)
		}
		if mode == "lost reply" {
			return 504, nil
		}
		return 201, made
	})
	site.AnswerWith("PATCH", target, func(url.Values) (int, any) {
		if mode == "rejected enable" {
			return 422, map[string]any{"message": "enable rejected"}
		}
		if mode == "uncertain enable" {
			return 504, nil
		}
		*parent.Enabled = true
		now = now.Add(time.Second)
		if mode == "expired at enable" {
			now = end
		}
		if made.Alias != "" {
			made.End = now
			return 422, map[string]any{"message": "cannot split running override"}
		}
		if mode == "enabled despite rejection" {
			return 422, nil
		}
		return 200, parent
	})
	checked := false
	site.AnswerWith("GET", target+"/timeline", func(q url.Values) (int, any) {
		from := at(q.Get("date"))
		months, _ := strconv.Atoi(q.Get("interval"))
		piece := func(a, b time.Time, user string) map[string]any {
			return map[string]any{"startDate": a, "endDate": b, "type": "base", "responder": responder{"user", "account-" + user}}
		}
		lane := func(periods ...any) any {
			return map[string]any{"rotations": []any{map[string]any{"id": "R", "periods": periods}}}
		}
		base := lane(piece(first, last, "B"))
		final := base
		if mode == "expired at enable" && *parent.Enabled {
			now = end.Add(time.Second)
			history := piece(end, now, "B")
			history["type"] = "historical"
			final = lane(history, piece(now, last, "B"))
		} else if mode == "unrelated drift" {
			final = lane(piece(first, end, "B"), piece(end.Add(time.Second), last, "B"))
		} else if made.Alias != "" && (mode == "historical split" || mode == "historical gap") {
			// JSM split the override at its service clock 6.324s after the write.
			split := made.Start.Add(6324 * time.Millisecond)
			now = split.Add(time.Second)
			history := piece(made.Start, split, "D")
			history["type"] = "historical"
			history["flattenedResponders"] = []responder{{"user", "account-D"}}
			if mode == "historical gap" {
				history["endDate"] = split.Add(-time.Millisecond)
			}
			live := piece(split, made.End, "D")
			live["type"] = "override"
			final = lane(piece(first, made.Start, "B"), history, live, piece(made.End, last, "B"))
		} else if made.Alias != "" && expiredOnResume {
			history := piece(made.Start, made.End, "D")
			history["type"] = "historical"
			if mode == "resume with history gap" {
				history["endDate"] = made.End.Add(-time.Millisecond)
			}
			final = lane(piece(first, made.Start, "B"), history, piece(made.End, last, "B"))
		} else if made.Alias != "" && mode != "missing final" {
			final = lane(piece(first, made.Start, "B"), piece(made.Start, made.End, "D"), piece(made.End, last, "B"))
		}
		checked = *parent.Enabled
		return 200, map[string]any{"startDate": from, "endDate": from.AddDate(0, months, 0), "baseTimeline": base, "finalTimeline": final}
	})
	if result := apply(v); result.Counts().Done != len(v.Plan.Items) {
		t.Fatalf("stage: %+v", result.Entries[5:])
	}
	if made.Alias != "" {
		t.Error("ongoing override sent to disabled parent before activation")
	}
	if len(v.Plan.Items) != 8 || v.Plan.Items[7].Action != review.Skip || !strings.Contains(v.Plan.Items[7].Summary, stamp(start)) || !strings.Contains(v.Plan.Items[7].Summary, "Estimated JSM start after enable "+stamp(now)) {
		t.Fatalf("missing source and estimated start: %v", v.Plan.Messages)
	}
	if !auto {
		step.Stage, step.Cutover = false, "verify"
	}
	site.List("GET", path, "values", []any{parent})
	if mode == "success" || mode == "missing final" {
		verify := apply(plan())
		row := verify.Entries[7]
		if row.State != review.Done || len(row.Messages) == 0 || row.Messages[0].Code != "schedule_timelines_projected" || *parent.Enabled || made.Alias != "" {
			t.Fatalf("read-only projection: %+v", row)
		}
	}
	// An explicit plan names its pass. The default mode takes none: the
	// recorded state chooses the recheck, and only the choice enables.
	cutover := func(pass string) {
		if !auto {
			step.Cutover = pass
		}
	}
	cutover("activate")
	if auto {
		step.Enable = map[string]bool{"S": true}
	}
	var cut *run.PlanVersion
	if mode == "missing final" {
		cut = planReadingOnly(t, engine, review.PagerDuty)
		if cut.PagerDutyRead <= cut.JSMRead {
			t.Fatal("activation must use the newer PagerDuty snapshot")
		}
	} else {
		cut = plan()
	}
	if len(cut.Plan.Items) < 10 || cut.Plan.Items[7].Key != "schedules/S/enable" || cut.Plan.Items[9].Key != "schedules/S/verify-handoff" {
		for _, it := range cut.Plan.Items {
			t.Log(it.Key, it.Action)
		}
		t.Fatalf("unexpected handoff plan: %v", cut.Plan.Messages)
	}
	result := apply(cut)
	// The choice was consent to that one plan.
	step.Enable = nil
	disabled := mode == "uncertain enable" || mode == "rejected enable"
	if disabled {
		resumed, err := engine.Resume(ctx)
		if err != nil || resumed.Record.State != review.Interrupted {
			t.Fatalf("settled before the read delay: %v %v", resumed.Record.State, err)
		}
		now = now.Add(time.Hour)
	}
	if interruptRead {
		if result.State != review.Interrupted {
			t.Fatalf("read was terminal: %+v", result.Entries[9])
		}
		detail := made
		if expiredOnResume {
			// JSM can omit an ended override from the list while retaining its detail.
			now = end.Add(time.Second)
			site.List("GET", ovs, "values", nil)
			switch mode {
			case "resume at end":
				now = end
			case "resume with changed detail":
				detail.Responder.ID = "account-B"
			case "resume with conflicting list":
				stale := made
				stale.Start = made.Start.Add(time.Second)
				site.List("GET", ovs, "values", []any{stale})
			}
		}
		site.Answer("GET", ovs+"/cover", 200, detail)
	}
	if disabled || interruptRead || mode == "lost reply" && result.State == review.Interrupted {
		recovered, err := engine.Resume(ctx)
		if err != nil {
			t.Fatal(err)
		}
		result = recovered.Record
	}
	var writes []string
	for _, q := range site.Requests() {
		if q.Method != "GET" {
			writes = append(writes, q.Method+" "+q.Path)
		}
	}
	switch mode {
	case "unrelated drift", "rejected enable", "uncertain enable":
		if disabled && (result.State == review.Interrupted || result.Entries[7].State != review.Failed || result.Entries[7].Attempts != 1) {
			t.Fatalf("disabled parent still blocks planning: %+v", result.Entries[7])
		}
		want := 2
		if mode != "unrelated drift" {
			want++
		}
		if *parent.Enabled || len(writes) != want || result.Entries[7].State == review.Done || result.Entries[9].State == review.Done {
			t.Fatalf("unsafe enable: %v %+v", writes, result.Entries[7:])
		}
		return
	case "expired at enable":
		row := result.Entries[8]
		if !checked || len(writes) != 3 || row.Attempts != 0 || len(row.Messages) != 1 || row.Messages[0].Code != "override_expired" || result.Entries[9].State != review.Done {
			t.Fatalf("expected expiry and live verification: %v %+v", writes, result.Entries[7:])
		}
		return
	case "resume with history gap", "resume with changed detail", "resume with conflicting list":
		row := result.Entries[9]
		want := "override cover differs"
		if mode == "resume with history gap" {
			want = "expected D, got nobody"
		}
		if len(writes) != 4 || row.State != review.Declined || len(row.Messages) != 1 || !strings.Contains(row.Messages[0].Text, want) {
			t.Fatalf("unsafe resume or wrong reason: %v %+v", writes, row)
		}
		return
	case "historical gap":
		row := result.Entries[9]
		if row.State != review.Declined || len(row.Messages) != 1 || !strings.Contains(row.Messages[0].Text, "from 2027-01-04T10:59:27.323Z to 2027-01-04T10:59:27.324Z: expected D, got nobody") {
			t.Fatalf("missed the 1ms gap: %+v", row)
		}
		return
	case "missing final", "truncated detail", "stale list", "rejected override":
		if !*parent.Enabled || len(writes) != 4 || result.Entries[9].State != review.Declined {
			t.Fatalf("unverified handoff: %v %+v", writes, result.Entries[7:])
		}
		step.PolicyTargets = func(context.Context, run.PlanInput) (map[string]bool, error) { return map[string]bool{"S": true}, nil }
		site.List("GET", path, "values", []any{parent})
		if mode == "missing final" {
			cutover("verify")
			requireFreshReads(t, planReadingOnly(t, engine, review.JSM), "S")
			cutover("activate")
		}
		after := plan()
		switch mode {
		case "rejected override", "stale list":
			// A missing receipt cannot be repaired by attaching a lookalike.
			if mode == "rejected override" {
				if !slices.ContainsFunc(after.Plan.Messages, func(m messages.Message) bool {
					return strings.Contains(m.Text, "Do not repeat the create")
				}) {
					t.Fatalf("lost warning about attempted write: %v", after.Plan.Messages)
				}
				other := overrideBody{Alias: "operator", Start: now, End: end, Responder: responder{"user", "account-D"}}
				site.List("GET", ovs, "values", []any{other})
				after = plan()
			}
			if after.Plan.Items[5].Action != review.Manual || !slices.ContainsFunc(after.Plan.Messages, func(m messages.Message) bool {
				return strings.Contains(m.Text, "Keep routing on PagerDuty") && strings.Contains(m.Text, stamp(end))
			}) {
				t.Fatalf("no guidance for missing alias or receipt: %v", after.Plan.Messages)
			}
			// Once the interval ends, the unconfirmed history is no longer
			// part of the fresh check. Never fill it with a new POST.
			now = end
			f.Overrides.Entries = []entry{}
			f.Final.Entries = []entry{entryFor(end, last, "B")}
			src.Answer("/schedules/S", map[string]any{"schedule": f})
			src.Answer("/schedules/S/overrides", map[string]any{"overrides": []entry{}})
			site.List("GET", ovs, "values", nil)
		case "missing final":
			// A new source interval has no create in the activation journal.
			later := entryFor(end.Add(time.Hour), end.Add(2*time.Hour), "C")
			changed := f
			changed.Overrides.Entries = []entry{over, later}
			changed.Final.Entries = []entry{entryFor(first, start, "B"), over, entryFor(end, later.Start, "B"), later, entryFor(later.End, last, "B")}
			src.Answer("/schedules/S", map[string]any{"schedule": changed})
			src.Answer("/schedules/S/overrides", map[string]any{"overrides": changed.Overrides.Entries})
			added := plan()
			if added.Plan.Items[5].Action != review.Manual || !slices.ContainsFunc(added.Plan.Messages, func(m messages.Message) bool {
				return strings.Contains(m.Text, "new or changed") && strings.Contains(m.Text, stamp(later.End)) && !strings.Contains(m.Text, "repeat the create")
			}) {
				t.Errorf("misleading recovery for a new override: %v", added.Plan.Messages)
			}
			src.Answer("/schedules/S", map[string]any{"schedule": f})
			src.Answer("/schedules/S/overrides", map[string]any{"overrides": []entry{entryFor(start, end.Add(-time.Second), "C"), over}})
			after = plan()
			failed := apply(recoveryPlan(t, after, "S"))
			check := recoveryEntry(t, failed, "S")
			if check.State != review.Declined || len(check.Messages) == 0 || !strings.Contains(check.Messages[0].Text, "expected D, got B") {
				t.Fatalf("persistent discrepancy lost: %+v", check)
			}
			mode = "repaired"
		case "truncated detail":
			failed := apply(recoveryPlan(t, after, "S"))
			if row := recoveryEntry(t, failed, "S"); row.State != review.Declined {
				t.Fatalf("accepted stale detail: %+v", row)
			}
			// Repair the detail in place. The alias and its original JSM
			// start survive a new, later PagerDuty discovery window.
			site.Answer("GET", ovs+"/cover", 200, made)
		}
		now = now.Add(3 * time.Second)
		cutover("verify")
		check := recoveryEntry(t, apply(recoveryPlan(t, plan(), "S")), "S")
		if check.State != review.Done || check.Attempts != 0 || !slices.ContainsFunc(check.Messages, func(m messages.Message) bool {
			return m.Code == "schedule_activation_recovered" && strings.Contains(m.Text, stamp(now))
		}) {
			t.Fatalf("repair not verified: %+v", check)
		}
		cutover("activate")
		next := plan()
		if !slices.ContainsFunc(next.Plan.Items, func(it review.Item) bool { return it.Key == RecipientKey("S") }) {
			t.Fatalf("fresh policy check unavailable: %v", next.Plan.Messages)
		}
		if mode == "truncated detail" {
			conflict := made
			conflict.Alias = "other"
			site.List("GET", ovs, "values", []any{made, conflict})
			changed := apply(next)
			if !slices.ContainsFunc(changed.Entries, func(e review.Entry) bool {
				return e.Key == RecipientKey("S") && e.State == review.Declined && len(e.Messages) > 0 && strings.Contains(e.Messages[0].Text, "other")
			}) {
				t.Fatal("an extra alias with the same responder escaped the policy check")
			}
		}
		count := 0
		for _, q := range site.Requests() {
			if q.Method != "GET" {
				count++
			}
		}
		if count != len(writes) {
			t.Fatal("recovery repeated a write")
		}
		return
	}
	if !*parent.Enabled || result.Counts().Done != len(cut.Plan.Items) || !checked {
		t.Fatalf("enable and final verification failed: %+v %+v", cut.Plan.Messages, result.Entries[5:])
	}
	if expiredOnResume {
		msg := result.Entries[9].Messages
		if len(msg) < 2 || msg[0].Code != "schedule_timelines_match" || !strings.Contains(msg[0].Text, stamp(made.Start)) || msg[1].Code != "override_verified" {
			t.Fatalf("missing verification from the original override start: %+v", msg)
		}
	}
	expectedStart := at("2027-01-04T10:59:21Z")
	if mode == "delayed start" {
		expectedStart = expectedStart.Add(1447 * time.Millisecond)
	}
	if !made.Start.Equal(expectedStart) || !made.End.Equal(end) || made.Responder.ID != "account-D" {
		t.Fatal(made)
	}
	if mode == "success" || mode == "delayed start" {
		msg := result.Entries[8].Messages
		if len(msg) != 1 || !strings.Contains(msg[0].Text, stamp(start)) || !strings.Contains(msg[0].Text, "Confirmed JSM start "+stamp(made.Start)) || !strings.Contains(msg[0].Text, stamp(end)) {
			t.Fatalf("missing handoff report: %v", msg)
		}
	}
	if mode == "success" || mode == "lost reply" {
		final := result.Entries[9].Messages
		if len(final) < 2 || final[0].Code != "schedule_timelines_match" || !strings.Contains(final[1].Text, stamp(made.Start)) {
			t.Fatalf("missing live evidence: %v", final)
		}
		// Policies still require a fresh live check in a separate plan.
		needed := map[string]bool{"S": true}
		step.PolicyTargets = func(context.Context, run.PlanInput) (map[string]bool, error) { return needed, nil }
		if mode == "success" {
			requireFreshReads(t, planReadingOnly(t, engine, review.JSM), "S")
		} else {
			// The prior JSM read still shows this schedule as disabled.
			requireFreshReads(t, planReadingOnly(t, engine, review.PagerDuty), "S")
		}
		after := plan()
		if !slices.ContainsFunc(after.Plan.Items, func(it review.Item) bool { return it.Key == RecipientKey("S") }) {
			t.Fatalf("missing active check after handoff: %+v", after.Plan.Messages)
		}
		if auto {
			// One read-only check serves every policy that lists the
			// schedule, and none is planned once no policy needs it.
			checks := 0
			for _, it := range after.Plan.Items {
				if it.Key == RecipientKey("S") {
					checks++
				}
				if it.Action == review.Update || it.Action == review.Create {
					t.Fatalf("a later default plan writes %s", it.Key)
				}
			}
			if recheck := apply(after); checks != 1 || recheck.Counts().Done != len(after.Plan.Items) {
				t.Fatalf("%d checks: %+v", checks, recheck.Entries)
			}
			needed = nil
			idle := plan()
			if slices.ContainsFunc(idle.Plan.Items, func(it review.Item) bool { return it.Key == RecipientKey("S") }) ||
				!slices.ContainsFunc(idle.Plan.Items, func(it review.Item) bool {
					return it.Key == "schedules/S" && it.Action == review.Skip && strings.Contains(it.Summary, "already active")
				}) {
				t.Fatalf("a check no policy needs: %+v", idle.Plan.Items)
			}
		}
	}
	if len(writes) != 4 || writes[2] != "PATCH "+target || writes[3] != "POST "+ovs {
		t.Fatal(strings.Join(writes, "\n"))
	}
}

func TestScopedHandoffHistoricalSplit(t *testing.T) {
	// The unaffected member's historical period crosses the override start.
	// The other member changes from a user to no one at that instant.
	enabled := at("2026-12-24T12:32:49.242Z")
	written := at("2026-12-24T12:32:55.400Z")
	split := at("2026-12-24T12:33:00.286Z")
	end := at("2026-12-24T13:45:00Z")
	start := at("2026-12-24T08:00:00Z")
	stop := start.Add(12 * time.Hour)
	event := newCutoverEvent(start, stop.Sub(start), "Etc/UTC", "FREQ=DAILY;COUNT=1", "A", "B")
	event.Strategy.Type, event.Strategy.Turns = "every_member_assignment_strategy", 0
	o := shiftOverride{reference: reference{"O"}, Rotation: "R1", Start: start.Add(4 * time.Hour), End: end, From: shiftMember{"user_member", "A"}, To: shiftMember{Type: "empty_member"}}
	source := eventFixture(event, []computedShift{assignmentAt(start, stop, "B"), assignmentAt(end, stop, "A")})
	source.ID, source.Type, source.Zone, source.Teams = "P1", "schedule_v3", "Etc/UTC", []reference{}
	src := pdfake.New(t, "test-key")
	src.Answer("/v3/schedules/P1", map[string]any{"schedule": source})
	src.Answer("/v3/schedules/P1/overrides", map[string]any{"overrides": []shiftOverride{o}})
	const member = "rotation/R1/event/E1/member/"
	p := proposal{destination: destination{Source: "P1", Model: "v3", Active: true, Zone: source.Zone, Window: period{start, start.AddDate(1, 0, 0)}},
		Timeline: &timelineCheck{
			Rotations: map[string]checkedRotation{"a": {Source: "rotation/R1", MemberSource: member + "A"}, "b": {Source: "rotation/R1", MemberSource: member + "B"}},
			Pending:   []remainder{{Scope: "a", Key: "O", assignment: assignment{Start: o.Start, End: end, User: noOne}}},
			writtenAt: map[string]time.Time{"O": written},
		}}
	accounts := map[string]string{"a": "A", "b": "B"}
	for _, tc := range []struct{ fault, want string }{
		{"intact", ""},
		{"clock skew", ""},
		{"missing peer", "from 2026-12-24T12:32:55.4Z to 2026-12-24T12:33:00.286Z: expected B, got nobody"},
		{"wrong expansion", "different expanded responders"},
		{"wrong member", "Final timeline for rotation/R1 differs from 2026-12-24T12:32:55.4Z to 2026-12-24T12:33:00.286Z: expected B, got A, B"},
		{"future history", "historical coverage beyond the timeline read"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			site := newSite(t)
			received := split.Add(time.Second)
			if tc.fault == "clock skew" {
				received = split.Add(-200 * time.Millisecond)
			}
			step := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud"), now: func() time.Time { return received }}
			site.AnswerWith("GET", site.OpsPath(schedulesPath+"/J/timeline"), func(q url.Values) (int, any) {
				from := at(q.Get("date"))
				months, _ := strconv.Atoi(q.Get("interval"))
				piece := func(a, b time.Time, kind, user string) map[string]any {
					who := responder{"user", user}
					if user == "" {
						who = responder{Type: "noone"}
					}
					v := map[string]any{"startDate": a, "endDate": b, "type": kind, "responder": who}
					if kind == "historical" && user != "" {
						v["flattenedResponders"] = []responder{who}
					}
					return v
				}
				layer := func(a, b []any) any {
					return map[string]any{"rotations": []any{map[string]any{"id": "a", "periods": a}, map[string]any{"id": "b", "periods": b}}}
				}
				peer := piece(enabled, split, "historical", "b")
				future := piece(split, stop, "base", "b")
				absence := piece(written, split, "historical", "")
				switch tc.fault {
				case "missing peer":
					peer["endDate"] = written
				case "wrong expansion":
					peer["flattenedResponders"] = []responder{{"user", "a"}}
				case "wrong member":
					absence = piece(written, split, "historical", "a")
				case "future history":
					peer["endDate"] = split.Add(time.Minute)
					future["startDate"] = peer["endDate"]
				}
				base := layer([]any{piece(start, stop, "base", "a")}, []any{piece(start, stop, "base", "b")})
				final := layer([]any{piece(enabled, written, "historical", "a"), absence, piece(split, end, "override", ""), piece(end, stop, "base", "a")}, []any{peer, future})
				return 200, map[string]any{"startDate": from, "endDate": from.AddDate(0, months, 0), "baseTimeline": base, "finalTimeline": final}
			})
			got, err := step.verifyTimelines(t.Context(), schedulesPath+"/J", p, accounts, written, time.UTC)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("want %q, got %v", tc.want, err)
				}
			} else if err != nil || !got.Start.Equal(written) {
				t.Fatalf("handoff from %s: %v", got.Start, err)
			}
		})
	}
}

func TestOngoingScopedOverridesKeepConcurrentResponder(t *testing.T) {
	now := at("2027-01-04T12:30:00Z")
	w := period{now, now.AddDate(1, 0, 0)}
	data, overrides := shiftFixture(t)
	model := preview{Window: w, ShiftBased: true}
	if err := model.convertShifts(data, overrides, time.UTC); err != nil {
		t.Fatal(err)
	}
	d := destination{Source: "P1", Window: w, Name: "Support", Zone: "Etc/UTC", Model: "v3"}
	parent := review.Ref{Type: staged, ID: "J"}
	in := run.PlanInput{Earlier: map[string]review.Item{userKey("B"): {Action: review.Verify, ApprovalFor: "B"}}}
	items, why, err := d.children(in, review.Item{Key: "schedules/P1", Action: review.Verify, JSM: &parent}, &model, inventory{})
	if err != nil || why != "" {
		t.Fatal(why, err)
	}
	group, pending, err := deferOngoing(items, now)
	if err != nil || len(group) != 4 || len(pending) != 2 {
		t.Fatalf("group=%d pending=%d err=%v", len(group), len(pending), err)
	}
	deps := run.Results{"users/B": {State: review.Done, JSM: &review.Ref{Type: "user", ID: "account-B"}}}
	for i, id := range []string{"early", "late", "custom"} {
		child := &group[i+1]
		child.Action, child.JSM = review.Verify, &review.Ref{Type: rotationKind, ID: id}
		deps[child.Key] = run.Result{State: review.Done, JSM: child.JSM}
	}
	group, why, err = d.planTimeline(group[1:], "activate", parent, "", model, pending...)
	if err != nil || why != "" || len(group) != 7 {
		t.Fatal(why, err, len(group))
	}
	for i, scope := range []string{"early", "custom"} {
		p, err := decode(group[4+i])
		if err != nil {
			t.Fatal(err)
		}
		body := p.Override.body(deps, now)
		if !p.Active || len(body.RotationIDs) != 1 || body.RotationIDs[0] != scope || !body.Start.Equal(now) ||
			!body.End.Equal(overrides[i].End) || !strings.Contains(group[4+i].Summary, stamp(overrides[i].Start)) {
			t.Fatalf("scope or start lost: %+v", body)
		}
		if i == 0 && body.Responder != (responder{"user", "account-B"}) || i == 1 && body.Responder.Type != "noone" {
			t.Fatal(body)
		}
	}
	accounts := map[string]string{"a": "A", "b": "B", "c": "C", "d": "D"}
	window := period{now, overrides[1].End}
	// Late must remain staffed while Early swaps A for B and the custom
	// shift is empty. Any change outside those two lanes must still fail.
	lanes := func(early, late, custom string) timelineLayer {
		var rows []any
		for id, user := range map[string]string{"early": early, "late": late, "custom": custom} {
			var periods []any
			if user != "" {
				periods = append(periods, map[string]any{"startDate": now, "endDate": window.End, "type": "base", "responder": responder{"user", user}})
			}
			rows = append(rows, map[string]any{"id": id, "periods": periods})
		}
		body, err := json.Marshal(map[string]any{"rotations": rows})
		if err != nil {
			t.Fatal(err)
		}
		var layer timelineLayer
		if err := json.Unmarshal(body, &layer); err != nil {
			t.Fatal(err)
		}
		return layer
	}
	want := coverageLayers{base: map[string]timeline{"rotation/R1": {{window, "A"}}, "rotation/R2": {{window, "C"}}, "custom/CS": {{window, "D"}}},
		final: map[string]timeline{"rotation/R1": {{window, "B"}}, "rotation/R2": {{window, "C"}}}}
	for _, i := range []int{3, 6} {
		p, err := decode(group[i])
		if err != nil {
			t.Fatal(err)
		}
		page := timelinePage{Base: lanes("a", "c", "d")}
		page.Final = page.Base
		if p.Active {
			if err := page.compare(p, accounts, want, window, time.UTC); err == nil {
				t.Fatal("projection leaked into live verification")
			}
			page.Final = lanes("b", "c", "")
		}
		if err := page.compare(p, accounts, want, window, time.UTC); err != nil {
			t.Fatal(err)
		}
		if p.Active {
			// The requests finish one second apart. Only the time before
			// the second write may still show the custom shift's base.
			later := now.Add(time.Second)
			p.Timeline.writtenAt = map[string]time.Time{group[4].Key: now, group[5].Key: later}
			page.Final = lanes("b", "c", "d")
			for j, r := range page.Final.Rotations {
				if r.ID == "custom" {
					page.Final.Rotations[j].Periods[0].End = later
				}
			}
			if err := page.compare(p, accounts, want, window, time.UTC); err != nil {
				t.Fatal(err)
			}
			page.Final = lanes("a", "c", "d")
			if err := page.compare(p, accounts, want, period{now, later}, time.UTC); err == nil {
				t.Fatal("late write concealed drift on the earlier rotation")
			}
			p.Timeline.writtenAt = nil
		}
		if p.Active {
			page.Final = lanes("b", "", "")
		} else {
			page.Final = lanes("a", "", "d")
		}
		if err := page.compare(p, accounts, want, window, time.UTC); err == nil || !strings.Contains(err.Error(), "rotation/R2") {
			t.Fatal("lost concurrent responder")
		}
		page.Final = lanes("b", "c", "a")
		if err := page.compare(p, accounts, want, window, time.UTC); err == nil {
			t.Fatal("unreviewed drift on pending lane")
		}
	}
}

func TestFutureOverridesDuringSuppression(t *testing.T) {
	now := at("2027-01-01T00:00:00Z")
	change := now.Add(48 * time.Hour)
	d := destination{Source: "S", Name: "Support", Model: "v2", Zone: "Etc/UTC", Window: period{now, now.AddDate(1, 0, 0)}}
	mask := "schedules/S/rotation/B/suppress"
	rot := strings.TrimSuffix(mask, "/suppress")
	makeItem := func(key string, o assignment, deps ...string) review.Item {
		t.Helper()
		it, err := (proposal{destination: d, Override: &o}).item(run.PlanInput{}, key, overrideKind, key, deps)
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	items := []review.Item{makeItem(mask, assignment{RotationKey: rot, End: change}, rot)}
	for i, who := range []string{"C", "D", "E"} {
		start := change.Add(time.Duration(i-2) * time.Hour)
		items = append(items, makeItem("schedules/S/"+who, assignment{User: who, Start: start, End: start.Add(time.Hour), MaskEnds: map[string]time.Time{mask: change}}, rot, mask, userKey(who)))
	}
	stagedItems, pending, err := deferOngoing(items, now)
	if err != nil || len(stagedItems) != 1 || stagedItems[0].Key != "schedules/S/E" || len(stagedItems[0].DependsOn) != 2 || len(pending) != 3 {
		t.Fatalf("expected only the adjacent interval to be staged: %v staged, %v deferred, %v", len(stagedItems), len(pending), err)
	}
	if !strings.Contains(pending[0].Summary, "policies") {
		t.Error("missing policy warning on suppression")
	}
	r := review.Item{Key: rot, JSM: &review.Ref{ID: "B", Type: rotationKind}}
	check := timelineCheck{}
	if reason, err := check.prepareHandoff([]review.Item{r}, pending, map[string]bool{}); reason != "" || err != nil {
		t.Fatal(reason, err)
	}
	w := period{now, change}
	base := timeline{{w, "B"}}
	want := timeline{{period{change.Add(-2 * time.Hour), change.Add(-time.Hour)}, "C"}, {period{change.Add(-time.Hour), change}, "D"}}
	projected, err := check.project("B", w, base, base)
	if err != nil || difference("projected", w, want, projected) != "" {
		t.Fatal(projected, err)
	}
	if _, err := check.project("B", w, base, want); err == nil {
		t.Fatal("unreviewed drift projected away")
	}
	site := newSite(t)
	path := schedulesPath + "/J"
	step := Step{Ops: ops.New(site.Client(), "cloud"), now: func() time.Time { return now }}
	deps := run.Results{rot: {JSM: r.JSM}}
	var saved []any
	check.Expires = map[string]time.Time{}
	site.List("GET", site.OpsPath(path+"/rotations"), "values", []any{reference{"B"}})
	for i, it := range pending {
		p, err := decode(it)
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			if len(it.DependsOn) != 3 || it.DependsOn[1] != mask {
				t.Fatal(it.DependsOn)
			}
			deps[userKey(p.Override.User)] = run.Result{JSM: &review.Ref{Type: "user", ID: p.Override.User}}
		}
		got := p.Override.body(deps, now)
		got.Alias = "cover" + strconv.Itoa(i)
		ovs := site.OpsPath(path + "/overrides")
		site.List("GET", ovs, "values", saved)
		site.Answer("POST", ovs, 201, got)
		out, err := step.createOverride(t.Context(), path, *p.Override, deps, true)
		if err != nil || out.JSM == nil {
			t.Fatal(out.Messages, err)
		}
		saved = append(saved, got)
		site.Answer("GET", ovs+"/"+got.Alias, 200, got)
		deps[it.Key] = run.Result{State: review.Done, JSM: out.JSM}
		check.Expires[it.Key] = got.End
	}
	site.List("GET", site.OpsPath(path+"/overrides"), "values", saved)
	d.Active = true
	start, err := step.handoffStart(t.Context(), path, proposal{destination: d, Timeline: &check}, deps, now.Add(time.Minute))
	if err != nil || !start.Equal(now) {
		t.Fatal(start, err)
	}
	got, err := check.project("B", w, base, nil)
	if err != nil || len(got) != 0 {
		t.Fatal("missing future overrides were projected after enable", got, err)
	}
}

func TestOverrideEndedBetweenReads(t *testing.T) {
	now := at("2027-01-01T00:00:00Z")
	p := proposal{destination: destination{Source: "S", Name: "Support", Zone: "Etc/UTC"}, Override: &assignment{User: "C", Start: now.Add(-time.Hour), End: now}}
	it, err := p.item(run.PlanInput{}, "schedules/S/C", overrideKind, "expired", nil)
	if err != nil {
		t.Fatal(err)
	}
	group, pending, err := deferOngoing([]review.Item{it}, now)
	if err != nil || len(group)+len(pending) != 0 {
		t.Fatalf("expired override still requires staging: %d %d %v", len(group), len(pending), err)
	}
}
