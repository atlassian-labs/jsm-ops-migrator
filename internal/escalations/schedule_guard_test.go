package escalations

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
)

const activeSchedulePath = "/v1/schedules/J1"

func activeItem(t *testing.T, id, owner string, coverage ...[2]string) review.Item {
	t.Helper()
	return timelineItem(t, id, owner, "v3", map[string]any{"R": map[string]any{}}, coverage...)
}

func timelineItem(t *testing.T, id, owner, model string, rotations map[string]any, coverage ...[2]string) review.Item {
	t.Helper()
	var spans []map[string]string
	for _, span := range coverage {
		spans = append(spans, map[string]string{"Start": span[0], "End": span[1]})
	}
	data, err := json.Marshal(map[string]any{
		"Active": true, "Name": "On call", "Zone": "Etc/UTC", "Source": id, "Model": model, "OwnerKey": owner,
		"Window":   map[string]string{"Start": "2027-01-01T00:00:00Z", "End": "2028-01-01T00:00:00Z"},
		"Timeline": map[string]any{"Version": 6, "Rotations": rotations, "Until": "2028-01-01T00:00:00Z", "Coverage": spans},
	})
	if err != nil {
		t.Fatal(err)
	}
	return review.Item{Key: schedules.RecipientKey(id), Action: review.Verify, Summary: "Verify live coverage", JSM: &review.Ref{Type: "staged_schedule", ID: "J" + id},
		DependsOn: []string{"schedules/" + id}, PagerDuty: &review.Ref{Type: "schedule_timeline", ID: id + "/verify-active"}, Payload: data}
}

func TestFirstLevelCoverage(t *testing.T) {
	const begin, cut, end = "2027-01-01T00:00:00Z", "2027-01-01T09:00:00Z", "2028-01-01T00:00:00Z"
	w := newWorld(t)
	w.known("U1")
	first := activeItem(t, "1", "", [2]string{cut, end})
	second := activeItem(t, "2", "", [2]string{begin, cut})
	short := activeItem(t, "3", "", [2]string{begin, "2027-01-01T08:59:59.999999999Z"})
	for _, tc := range []struct {
		name     string
		duration int
		targets  []map[string]any
		manual   bool
	}{
		{"gap with backup", 10, []map[string]any{schedule("1")}, true},
		{"one nanosecond gap", 10, []map[string]any{schedule("1"), schedule("3")}, true},
		{"complementary schedules", 10, []map[string]any{schedule("1"), schedule("2")}, false},
		{"direct user", 10, []map[string]any{schedule("1"), user("U1")}, false},
		{"simultaneous backup", 0, []map[string]any{schedule("1")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.policies(policyOf("P1", "On call", 0, rule(tc.duration, tc.targets...), rule(5, user("U1"))))
			src, dst := w.read()
			result, err := w.step.Plan(t.Context(), run.PlanInput{PagerDuty: src, JSM: dst, Earlier: map[string]review.Item{first.Key: first, second.Key: second, short.Key: short}})
			if err != nil || len(result.Items) != 1 {
				t.Fatal(err, result)
			}
			it := result.Items[0]
			if tc.manual {
				if it.Action != review.Manual || !strings.Contains(it.Summary, "coverage gap") || len(it.DependsOn) != 0 {
					t.Fatalf("uncovered level with delayed fallback: %s %s", it.Action, it.Summary)
				}
			} else if it.Action != review.Create {
				t.Fatalf("%s: %v", it.Summary, result.Messages)
			}
		})
	}
}

func TestScheduleCoverageBeforeDelayedSuccessor(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	check := activeItem(t, "1", "")
	w.policies(
		policyOf("P1", "Middle level", 0, rule(5, user("U1")), rule(10, schedule("1")), rule(5, user("U1"))),
		policyOf("P2", "Last level", 0, rule(5, user("U1")), rule(10, schedule("1"))),
	)
	src, dst := w.read()
	got, err := w.step.Plan(t.Context(), run.PlanInput{PagerDuty: src, JSM: dst, Earlier: map[string]review.Item{check.Key: check}})
	if err != nil || len(got.Items) != 2 || got.Items[0].Action != review.Manual || !strings.Contains(got.Items[0].Summary, "rule 2 has a coverage gap") || got.Items[1].Action != review.Create {
		t.Fatal(err, got)
	}
}

// Plan through the engine so that duplicate manual task IDs fail the test.
func TestMultipleScheduleGapsStayManual(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	s := stubSchedule(t)
	s.item = activeItem(t, "1", "", [2]string{"2027-01-01T09:00:00Z", "2028-01-01T00:00:00Z"})
	w.policies(
		policyOf("P1", "Two gaps", 0, rule(10, schedule("1")), rule(15, schedule("1")), rule(5, user("U1"))),
		policyOf("P2", "Independent", 0, rule(5, user("U1"))),
	)
	p := planWith(t, w.engine(w.users, s))
	got := planned{t: t, Planned: run.Planned{Items: p.Items, Messages: p.Messages}}
	if codes := got.codes("P1"); codes != "manual_task:schedule_coverage_gap" {
		t.Fatal(codes)
	}
	summary, task := got.manual("P1"), got.text("P1", "schedule_coverage_gap")
	for _, detail := range []string{"rule 1", "10 minutes", "rule 2", "15 minutes"} {
		if !strings.Contains(summary, detail) || !strings.Contains(task, detail) {
			t.Errorf("missing %q in %q or %q", detail, summary, task)
		}
	}
	if it := got.item("P2"); it.Action != review.Create {
		t.Fatal(it)
	}
}

func scheduleMetadata(team string) map[string]any {
	return map[string]any{"id": "J1", "name": "On call", "teamId": team, "enabled": true, "timezone": "Etc/UTC", "description": "Staged by jsm-ops-migrator from PagerDuty schedule 1"}
}

func TestTeamScheduleRecipient(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(policyOf("P1", "Mixed", 0, rule(5, schedule("1"), user("U1"))))
	src, dst := w.read()
	const owner = "teams/T1/operations"
	check := activeItem(t, "1", owner)
	input := run.PlanInput{PagerDuty: src, JSM: dst, Earlier: map[string]review.Item{check.Key: check}}
	p, err := w.step.Plan(t.Context(), input)
	if err != nil || p.Items[0].Action != review.Manual {
		t.Fatal(err, p)
	}
	input.Earlier[owner] = review.Item{JSM: &review.Ref{Type: "team", ID: "JT"}}
	p, err = w.step.Plan(t.Context(), input)
	if err != nil || p.Items[0].Action != review.Create {
		t.Fatal(err, p)
	}
	deps := w.accounts()
	deps[check.Key] = run.Result{State: review.Done, JSM: check.JSM}
	w.site.Answer("POST", w.escalationsPath(""), 201, map[string]string{"id": "EP1"})
	for _, team := range []string{"JT", "", "other"} {
		w.site.Answer("GET", w.site.OpsPath(activeSchedulePath), 200, scheduleMetadata(team))
		before := len(w.site.Requests())
		out, err := w.step.Apply(t.Context(), p.Items[0], deps)
		if err != nil || out.Declined != (team != "JT") || (len(w.site.Requests())-before == 2) != (team == "JT") {
			t.Fatalf("team=%q: %+v %v", team, out, err)
		}
	}
}

// Start with an already activated schedule and its reviewed verification item.
type plannedSchedule struct {
	schedules.Step
	item review.Item
}

func (*plannedSchedule) Read(context.Context, review.Side, *discover.Writer) error { return nil }

func (s *plannedSchedule) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	return run.Planned{Items: []review.Item{
		{Key: "schedules/1", Action: review.Map, Summary: "Already active", PagerDuty: &review.Ref{Type: "schedule", ID: "1"}, JSM: s.item.JSM}, s.item,
	}}, nil
}

type checkedSchedule struct {
	plannedSchedule
	now   time.Time
	user  string
	reads int
}

func stubSchedule(t *testing.T) *checkedSchedule {
	t.Helper()
	return &checkedSchedule{plannedSchedule: plannedSchedule{item: activeItem(t, "1", "")}, now: time.Date(2027, 1, 1, 16, 0, 0, 0, time.UTC), user: "A"}
}

func (s *checkedSchedule) Apply(_ context.Context, it review.Item, _ run.Results) (run.Outcome, error) {
	s.reads++
	if s.now.Hour() >= 17 || s.user != "A" {
		return run.Outcome{Declined: true}, nil
	}
	return run.Outcome{JSM: it.JSM, LastCoverageEnd: time.Now().Add(time.Hour)}, nil
}

func TestPolicyResumeAfterScheduleCheck(t *testing.T) {
	for _, fault := range []string{"responder changed", "expired", "unchanged", "stopped during read"} {
		t.Run(fault, func(t *testing.T) {
			w := newWorld(t)
			w.known("U1")
			w.policies(policyOf("P1", "Mixed", 0, rule(5, schedule("1"), user("U1"))))
			s := stubSchedule(t)
			e := w.engine(w.users, s)
			v := versionWith(t, e)
			if it := itemOf(t, v.Plan, "P1"); it.Action != review.Create {
				t.Fatal(it)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stop := make(chan struct{})
			e.Interrupted = stop
			e.Progress = func(progress run.Progress) {
				if progress.Entry.Key == s.item.Key && fault != "stopped during read" {
					close(stop)
				}
			}
			w.site.AnswerWith("GET", w.site.OpsPath(activeSchedulePath), func(url.Values) (int, any) {
				if fault == "stopped during read" {
					cancel()
				}
				return 200, scheduleMetadata("")
			})
			w.site.Answer("POST", w.escalationsPath(""), 201, map[string]string{"id": "EP1"})
			result, err := e.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now()})
			if err != nil || s.reads != 1 {
				t.Fatal(err, s.reads)
			}
			e.Interrupted, e.Progress = nil, nil
			switch fault {
			case "responder changed":
				s.user = "B"
			case "expired":
				s.now = s.now.Add(2 * time.Hour)
			}
			if result.Info.State != review.Completed {
				result, err = e.Resume(t.Context())
				if err != nil {
					t.Fatal(err)
				}
			}
			got := entryOf(t, result.Record, "P1")
			if fault == "stopped during read" && (len(got.Messages) == 0 || got.Messages[0].Code != "escalation_not_sent") {
				t.Fatalf("unsent create: %+v", got)
			}
			writes := 0
			for _, req := range w.site.Requests() {
				if req.Method == "POST" {
					writes++
				}
			}
			if fault == "unchanged" {
				if got.State != review.Done || writes != 1 || s.reads != 2 {
					t.Fatalf("state=%s writes=%d checks=%d", got.State, writes, s.reads)
				}
			} else if got.State != review.Declined || writes != 0 || result.Info.State != review.Completed {
				t.Fatalf("state=%s writes=%d checks=%d run=%s messages=%v", got.State, writes, s.reads, result.Info.State, got.Messages)
			}
		})
	}
}

func TestScheduleTargetsIgnoreUnsupportedLevels(t *testing.T) {
	w := newWorld(t)
	odd := rule(5, schedule("Bad"))
	odd["escalation_rule_assignment_strategy"] = "least_busy"
	w.policies(policyOf("P1", "Supported", 0, rule(5, schedule("One"), schedule("Two"))), policyOf("P2", "Unsupported", 0, odd))
	src, dst := w.read()
	ids, err := ScheduleTargets(t.Context(), run.PlanInput{PagerDuty: src, JSM: dst})
	if err != nil || len(ids) != 2 || !ids["One"] || !ids["Two"] {
		t.Fatal(err, ids)
	}
	p := w.plan()
	if got := p.text("P2", "target_not_migrated"); !strings.Contains(got, "unsupported assignment strategy") || strings.Contains(got, "activate") {
		t.Fatal(got)
	}
}

type activationHistory struct {
	*checkedSchedule
	mode   string
	active bool
}

func (s *activationHistory) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	p, err := s.checkedSchedule.Plan(ctx, in)
	if err != nil {
		return p, err
	}
	s.active, _ = schedules.ActivationStatus(in.Mappings, "1")
	child := &p.Items[1]
	child.Key, child.Action = "schedules/1/"+s.mode, review.Update
	child.PagerDuty = &review.Ref{Type: "schedule_timeline", ID: "1/" + s.mode}
	return p, nil
}

func TestNewEnableInvalidatesOldActivation(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	s := &activationHistory{checkedSchedule: stubSchedule(t), mode: "activate"}
	e := w.engine(w.users, s)
	applyWith(t, e)
	s.mode = "enable"
	applyWith(t, e)
	if !s.active {
		t.Fatal("missing initial activation")
	}
	planWith(t, e)
	if s.active {
		t.Fatal("an older activation authorized a handoff without verification")
	}
}

func TestPolicyPointsToIncompleteActivation(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	s := &activationHistory{checkedSchedule: stubSchedule(t), mode: "enable"}
	e := w.engine(w.users, s)
	applyWith(t, e)
	w.policies(policyOf("P1", "Mixed", 0, rule(5, schedule("1"), user("U1"))))
	s.item.Key = "schedules/1/reconcile/v1"
	s.item.PagerDuty = &review.Ref{Type: "schedule_timeline", ID: "1/reconcile/v1"}
	e.Steps[1] = s.checkedSchedule
	p := planWith(t, e)
	it := itemOf(t, p, "P1")
	for _, m := range p.Messages {
		if m.Item == it.Key && m.Code == "target_not_migrated" {
			if it.Action != review.Manual || !strings.Contains(m.Text, s.item.Key) || !strings.Contains(m.Text, "Keep routing on PagerDuty") || strings.Contains(m.Text, "Activate schedules") {
				t.Fatalf("policy should point to the recheck: %s %s", it.Action, m.Text)
			}
			return
		}
	}
	t.Fatal("no blocked policy message", p.Messages)
}

// First record a real activation receipt. On the next plan a targeted
// schedule needs attention, while a schedule with no eligible policy is skipped.
type activatedSchedule struct{ *checkedSchedule }

func (s activatedSchedule) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	p, err := s.checkedSchedule.Plan(ctx, in)
	if err != nil {
		return p, err
	}
	if active, _ := schedules.ActivationStatus(in.Mappings, "1"); !active {
		child := &p.Items[1]
		child.Key, child.Action = "schedules/1/activate", review.Update
		child.PagerDuty = &review.Ref{Type: "schedule_timeline", ID: "1/activate"}
		return p, nil
	}
	targets, err := ScheduleTargets(ctx, in)
	if err != nil {
		return p, err
	}
	p.Items = p.Items[:1]
	p.Items[0].Action = review.Skip
	if targets["1"] {
		p.Items[0].Action = review.Manual
	}
	return p, nil
}

func TestPolicyOnlyRequestsActionOnRelevantScheduleChecks(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	e := w.engine(w.users, activatedSchedule{stubSchedule(t)})
	applyWith(t, e)
	odd := rule(5, schedule("2"))
	odd["escalation_rule_assignment_strategy"] = "least_busy"
	unknown := rule(5, map[string]any{"id": "X1", "type": "webhook"})
	w.policies(
		policyOf("P1", "Unsupported strategy", 0, rule(5, schedule("1")), odd),
		policyOf("P2", "Unknown target", 0, rule(5, schedule("1")), unknown),
	)
	p := planWith(t, e)
	for _, id := range []string{"P1", "P2"} {
		it := itemOf(t, p, id)
		if it.Action != review.Manual || strings.Contains(it.Summary, "active schedule checks") {
			t.Errorf("%s: %s", id, it.Summary)
		}
		for _, m := range p.Messages {
			if m.Item == it.Key && (strings.Contains(m.Text, "schedules/1") || strings.Contains(m.Text, "--schedules activate")) {
				t.Errorf("no check to resolve: %s", m.Text)
			}
		}
	}
	w.policies(policyOf("P3", "Supported", 0, rule(5, schedule("1"))))
	p = planWith(t, e)
	it := itemOf(t, p, "P3")
	if it.Action != review.Manual || !strings.Contains(it.Summary, "active schedule checks to review") || !strings.Contains(it.Summary, "schedules/1") {
		t.Fatalf("missing actionable check: %s", it.Summary)
	}
}

// Two policies can share a check. A lost response must still be reconciled
// against the original request when a new check would block the second one.
func TestResumeWithSharedScheduleAndLostCreateResponse(t *testing.T) {
	synctest.Test(t, resumeWithSharedSchedule)
}

func resumeWithSharedSchedule(t *testing.T) {
	time.Sleep(time.Until(time.Date(2027, 1, 1, 16, 0, 0, 0, time.UTC)))
	w := newWorld(t)
	w.known("U1")
	w.policies(policyOf("P1", "First", 0, rule(5, schedule("1"))), policyOf("P2", "Second", 0, rule(5, schedule("1"))))
	s := stubSchedule(t)
	s.item = activeItem(t, "1", "", [2]string{"2027-01-01T09:00:00Z", "2027-01-01T17:00:00Z"})
	e := w.engine(w.users, s)
	v := versionWith(t, e)
	w.site.Answer("GET", w.site.OpsPath(activeSchedulePath), 200, scheduleMetadata(""))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w.site.AnswerWith("POST", w.escalationsPath(""), func(url.Values) (int, any) {
		cancel()
		return 503, map[string]string{"message": "lost"}
	})
	first, err := e.Apply(ctx, v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now()})
	if err != nil || first.Info.State != review.Interrupted {
		t.Fatal(err, first.Info)
	}
	var sent createRequest
	for _, req := range w.site.Requests() {
		if req.Method == "POST" {
			if err := json.Unmarshal(req.Body, &sent); err != nil {
				t.Fatal(err)
			}
		}
	}
	if sent.Name != "First" {
		t.Fatal(sent)
	}
	w.escalations("", map[string]any{"id": "EP1", "name": sent.Name, "description": sent.Description, "enabled": true, "rules": sent.Rules})
	s.user = "B"
	result, err := e.Resume(t.Context())
	if err != nil || entryOf(t, result.Record, "P1").State != review.Done {
		t.Fatalf("lost response was not reconciled: %v %+v", err, result.Record)
	}
	if result.Info.State != review.Interrupted || s.reads != 1 || entryOf(t, result.Record, "P2").State != review.Pending {
		t.Fatalf("shared receipt was replaced before lookup: %+v", result.Record)
	}
	held := entryOf(t, result.Record, "P2")
	if len(held.Messages) != 1 || !strings.Contains(held.Messages[0].Text, "escalations/P1") || !strings.Contains(held.Messages[0].Text, s.item.Key) {
		t.Fatalf("missing reason to resume: %+v", held)
	}
	result, err = e.Resume(t.Context())
	if err != nil || result.Info.State != review.Completed || entryOf(t, result.Record, "P2").State != review.Declined {
		t.Fatalf("unsent create was not blocked: %v %+v", err, result.Record)
	}
	var writes int
	for _, req := range w.site.Requests() {
		if req.Method == "POST" {
			writes++
		}
	}
	if writes != 1 {
		t.Fatalf("sent %d creates", writes)
	}
}

// Two policies that list one schedule, one beside a user, wait for the
// same check, so apply reads the schedule once and then creates both. A
// policy whose schedule was never enabled says how to enable it.
func TestPoliciesShareOneScheduleCheck(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(
		policyOf("P1", "Mixed", 0, rule(5, schedule("1"), user("U1"))),
		policyOf("P2", "Schedule only", 0, rule(5, schedule("1"))),
		policyOf("P3", "Waiting", 0, rule(5, schedule("9"))),
	)
	s := stubSchedule(t)
	s.item = activeItem(t, "1", "", [2]string{"2027-01-01T00:00:00Z", "2028-01-01T00:00:00Z"})
	e := w.engine(w.users, s)
	v := versionWith(t, e)
	for _, id := range []string{"P1", "P2"} {
		if it := itemOf(t, v.Plan, id); it.Action != review.Create || !slices.Contains(it.DependsOn, s.item.Key) {
			t.Fatalf("%s does not wait for the shared check: %+v", id, it)
		}
	}
	waiting := planned{t: t, Planned: run.Planned{Items: v.Plan.Items, Messages: v.Plan.Messages}}
	if got := waiting.text("P3", "target_not_migrated"); !strings.Contains(got, "--activate-schedules") || !strings.Contains(got, "default schedule mode") {
		t.Fatal(got)
	}
	w.site.Answer("GET", w.site.OpsPath(activeSchedulePath), 200, scheduleMetadata(""))
	w.site.Answer("POST", w.escalationsPath(""), 201, map[string]string{"id": "EP1"})
	result, err := e.Apply(t.Context(), v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	creates := 0
	for _, req := range w.site.Requests() {
		if req.Method == "POST" {
			creates++
		}
	}
	if s.reads != 1 || creates != 2 || entryOf(t, result.Record, "P1").State != review.Done || entryOf(t, result.Record, "P2").State != review.Done {
		t.Fatalf("checks=%d creates=%d %+v", s.reads, creates, result.Record.Entries)
	}
}

// Two policies of one team that list the same schedule, one beside a user,
// both go to that team and wait for the one check of the schedule.
func TestPoliciesOfOneTeamShareOneScheduleCheck(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.site.Answer("GET", w.site.OpsPath("/v1/teams"), 200, []any{map[string]any{"teamId": "team-1"}})
	w.escalations("team-1")
	owned := func(id, name string, targets ...map[string]any) map[string]any {
		p := policyOf(id, name, 0, rule(5, targets...))
		p["teams"] = []any{map[string]any{"id": "T1", "type": "team_reference"}}
		return p
	}
	w.policies(owned("P1", "Mixed", schedule("1"), user("U1")), owned("P2", "Schedule only", schedule("1")))
	s := stubSchedule(t)
	s.item = activeItem(t, "1", "", [2]string{"2027-01-01T00:00:00Z", "2028-01-01T00:00:00Z"})
	e := w.engine(w.users, linked{name: "teams", kind: "team", to: map[string]string{"T1": "team-1"}}, s)
	// The first run records the team's link, which the next plan finds.
	applyWith(t, e)
	v := versionWith(t, e)
	for _, id := range []string{"P1", "P2"} {
		it := itemOf(t, v.Plan, id)
		got, err := payloadOf(it)
		if err != nil || it.Action != review.Create || got.Team != "team-1" || !slices.Contains(it.DependsOn, s.item.Key) {
			t.Fatalf("%s: %s in %q after %v, %v", id, it.Action, got.Team, it.DependsOn, err)
		}
	}
	w.site.Answer("GET", w.site.OpsPath(activeSchedulePath), 200, scheduleMetadata(""))
	w.site.Answer("POST", w.escalationsPath("team-1"), 201, map[string]string{"id": "EP1"})
	checks, before := s.reads, len(w.site.Requests())
	result, err := e.Apply(t.Context(), v, review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	sent := w.writes(before)
	if s.reads-checks != 1 || len(sent) != 2 || sent[0].Path != w.escalationsPath("team-1") || sent[1].Path != sent[0].Path ||
		entryOf(t, result.Record, "P1").State != review.Done || entryOf(t, result.Record, "P2").State != review.Done {
		t.Fatalf("checks=%d sent=%v %+v", s.reads-checks, sent, result.Record.Entries)
	}
}
