package escalations

import (
	"net/url"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
)

func TestResumeSoleSchedule(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		fill        bool
	}{
		{"v2 last layer ended", "v2", false},
		{"v3 only empty member left", "v3", false},
		{"v2 upcoming override after last layer", "v2", true},
		{"v3 upcoming override fills empty member", "v3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(time.Date(2027, 1, 1, 16, 0, 0, 0, time.UTC)))
				w := newWorld(t)
				w.known("U1")
				w.policies(policyOf("P1", "On call", 0, rule(5, schedule("1"))))
				s := w.finiteSchedule(tc.model, tc.fill)
				e := w.engine(w.users, s)
				v := versionWith(t, e)
				if it := itemOf(t, v.Plan, "P1"); it.Action != review.Create {
					t.Fatal(it)
				}
				stop := make(chan struct{})
				e.Interrupted = stop
				e.Progress = func(p run.Progress) {
					if p.Entry.Key == s.item.Key {
						if p.Entry.State != review.Done {
							t.Fatalf("initial verification: %+v", p.Entry)
						}
						close(stop)
					}
				}
				result, err := e.Apply(t.Context(), v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now()})
				if err != nil || result.Info.State != review.Paused || len(w.writes(0)) != 0 {
					t.Fatalf("pause before policy create: %v %+v", err, result.Record)
				}
				e.Interrupted, e.Progress = nil, nil
				time.Sleep(2 * time.Hour)
				result, err = e.Resume(t.Context())
				if err != nil || result.Info.State != review.Completed {
					t.Fatalf("resume: %v %+v", err, result.Record)
				}
				got, writes := entryOf(t, result.Record, "P1"), w.writes(0)
				if tc.fill {
					if got.State != review.Done || len(writes) != 1 || writes[0].Method != "POST" || writes[0].Path != w.escalationsPath("") {
						t.Fatalf("future override: %+v, writes=%v", got, writes)
					}
				} else if got.State != review.Declined || len(writes) != 0 || len(got.Messages) != 1 || got.Messages[0].Code != "no_remaining_responders" {
					t.Fatalf("no remaining responder: policy=%s, writes=%d, messages=%v", got.State, len(writes), got.Messages)
				}
			})
		})
	}
}

func TestPlanRequiresRemainingCoverage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2027, 1, 1, 17, 0, 0, 0, time.UTC)))
		w := newWorld(t)
		w.known("U1")
		w.policies(
			policyOf("P1", "Empty", 0, rule(5, schedule("1"))),
			policyOf("P2", "Ended", 0, rule(5, schedule("1"), schedule("2"))),
			policyOf("P3", "Later", 0, rule(5, schedule("2"), schedule("3"))),
			policyOf("P4", "Mixed", 0, rule(5, schedule("1"), user("U1"))),
		)
		src, dst := w.read()
		empty := activeItem(t, "1", "")
		ended := activeItem(t, "2", "", [2]string{"2027-01-01T09:00:00Z", "2027-01-01T17:00:00Z"})
		later := activeItem(t, "3", "", [2]string{"2027-01-01T19:00:00Z", "2027-01-01T20:00:00Z"})
		p, err := w.step.Plan(t.Context(), run.PlanInput{PagerDuty: src, JSM: dst, Earlier: map[string]review.Item{
			empty.Key: empty, ended.Key: ended, later.Key: later,
		}})
		if err != nil || len(p.Items) != 4 {
			t.Fatal(err, p)
		}
		got := planned{t: t, Planned: p}
		for _, id := range []string{"P1", "P2"} {
			got.manual(id)
			if codes := got.codes(id); codes != "manual_task:no_remaining_responders" {
				t.Errorf("%s: %s", id, codes)
			}
		}
		for _, id := range []string{"P3", "P4"} {
			if it := got.item(id); it.Action != review.Create {
				t.Errorf("%s: %s", id, it.Summary)
			}
		}
	})
}

func TestLastResponderExpiresDuringPolicyRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2027, 1, 1, 16, 0, 0, 0, time.UTC)))
		w := newWorld(t)
		w.policies(policyOf("P1", "On call", 0, rule(5, schedule("1"), schedule("2"))))
		a := activeItem(t, "1", "")
		b := activeItem(t, "2", "", [2]string{"2027-01-01T09:00:00Z", "2027-01-01T17:00:00Z"})
		src, dst := w.read()
		p, err := w.step.Plan(t.Context(), run.PlanInput{PagerDuty: src, JSM: dst, Earlier: map[string]review.Item{a.Key: a, b.Key: b}})
		if err != nil || len(p.Items) != 1 || p.Items[0].Action != review.Create {
			t.Fatal(err, p)
		}
		w.site.Answer("GET", w.site.OpsPath(activeSchedulePath), 200, scheduleMetadata(""))
		w.site.AnswerWith("GET", w.site.OpsPath("/v1/schedules/J2"), func(url.Values) (int, any) {
			time.Sleep(time.Second)
			body := scheduleMetadata("")
			body["id"], body["description"] = "J2", "Staged by jsm-ops-migrator from PagerDuty schedule 2"
			return 200, body
		})
		w.site.Answer("POST", w.escalationsPath(""), 201, map[string]string{"id": "EP1"})
		deps := run.Results{a.Key: {State: review.Done, JSM: a.JSM}}
		for _, remaining := range []time.Duration{time.Second, time.Minute} {
			deps[b.Key] = run.Result{State: review.Done, JSM: b.JSM, LastCoverageEnd: time.Now().Add(remaining)}
			before := len(w.site.Requests())
			out, err := w.step.Apply(t.Context(), p.Items[0], deps)
			expired := remaining == time.Second
			if err != nil || out.Declined != expired || (len(w.writes(before)) == 0) != expired {
				t.Fatalf("remaining=%v: %+v %v", remaining, out, err)
			}
		}
	})
}

// Both APIs agree throughout. Base coverage ends at 17:00, followed in
// v3 by an empty turn. An optional override adds coverage at 19:00.
func (w *world) finiteSchedule(model string, fill bool) *plannedSchedule {
	const start, end = "2027-01-01T09:00:00Z", "2027-01-01T17:00:00Z"
	const later, until = "2027-01-01T19:00:00Z", "2027-01-01T20:00:00Z"
	coverage := [][2]string{{start, end}}
	rotations := map[string]any{"R": map[string]string{"Source": "L"}}
	period := func(from, to, kind string) map[string]any {
		return map[string]any{"startDate": from, "endDate": to, "type": kind, "responder": map[string]string{"type": "user", "id": "account-U1"}}
	}
	staffed := map[string]any{"id": "R", "periods": []any{period(start, end, "base")}}
	base, final := []any{staffed}, []any{staffed}
	if fill {
		coverage = append(coverage, [2]string{later, until})
	}
	src := map[string]any{"id": "1", "time_zone": "Etc/UTC", "teams": []any{}}
	if model == "v2" {
		user := map[string]string{"id": "U1"}
		entries := []any{map[string]any{"start": start, "end": end, "user": user}}
		src["type"] = "schedule"
		src["schedule_layers"] = []any{map[string]any{
			"id": "L", "start": start, "end": end, "rotation_virtual_start": start, "rotation_turn_length_seconds": 86400,
			"users": []any{map[string]any{"user": user}}, "restrictions": []any{}, "rendered_schedule_entries": entries,
		}}
		overrides := []any{}
		if fill {
			overrides = append(overrides, map[string]any{"start": later, "end": until, "user": user})
			final[0] = map[string]any{"id": "R", "periods": []any{period(start, end, "base"), period(later, until, "override")}}
		}
		src["final_schedule"] = map[string]any{"rendered_schedule_entries": append(entries, overrides...)}
		src["overrides_subschedule"] = map[string]any{"rendered_schedule_entries": overrides}
		w.pd.Answer("/schedules/1", map[string]any{"schedule": src})
		w.pd.Answer("/schedules/1/overrides", map[string]any{"overrides": overrides})
	} else {
		user := map[string]string{"type": "user_member", "user_id": "U1"}
		shift := func(id, from, to string, member map[string]string) map[string]any {
			return map[string]any{"id": id, "start_time": from, "end_time": to, "assignments": []any{map[string]any{"member": member}}}
		}
		assignment := func(id, from, to string) map[string]any {
			return map[string]any{"start_time": from, "end_time": to, "member": user, "source": map[string]string{"shift_id": id}}
		}
		rotations["R"] = map[string]string{"Source": "custom/A"}
		rotations["E"] = map[string]string{"Source": "custom/B"}
		base = append(base, map[string]any{"id": "E", "periods": []any{}})
		assignments := []any{assignment("A", start, end)}
		periods := []any{}
		if fill {
			assignments = append(assignments, assignment("B", later, until))
			periods = append(periods, period(later, until, "override"))
		}
		final = append(final, map[string]any{"id": "E", "periods": periods})
		src["type"], src["rotations"] = "schedule_v3", []any{}
		src["custom_shifts"] = []any{shift("A", start, end, user), shift("B", end, until, map[string]string{"type": "empty_member"})}
		src["final_schedule"] = map[string]any{"computed_shift_assignments": assignments}
		w.pd.Answer("/v3/schedules/1", map[string]any{"schedule": src})
	}
	w.site.Answer("GET", w.site.OpsPath(activeSchedulePath), 200, scheduleMetadata(""))
	w.site.AnswerWith("GET", w.site.OpsPath(activeSchedulePath+"/timeline"), func(q url.Values) (int, any) {
		date, err := time.Parse(time.RFC3339, q.Get("date"))
		if err != nil {
			w.t.Fatal(err)
		}
		n, err := strconv.Atoi(q.Get("interval"))
		if err != nil {
			w.t.Fatal(err)
		}
		return 200, map[string]any{"startDate": date, "endDate": date.AddDate(0, n, 0),
			"baseTimeline": map[string]any{"rotations": base}, "finalTimeline": map[string]any{"rotations": final}}
	})
	w.site.Answer("POST", w.escalationsPath(""), 201, map[string]string{"id": "EP1"})
	item := timelineItem(w.t, "1", "", model, rotations, coverage...)
	item.DependsOn = append(item.DependsOn, "users/U1")
	return &plannedSchedule{Step: schedules.Step{PD: w.step.PD, Ops: w.step.Ops}, item: item}
}
