package run_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

func mappingEngine(w *workspace) *run.Engine {
	step := newStep("users", &remote{})
	step.plan = func(run.PlanInput) (run.Planned, error) {
		item := review.Item{
			Key: "users/P1", Action: review.Manual,
			PagerDuty:   &review.Ref{Type: "user", ID: "P1"},
			UserMapping: &review.UserMapping{Decision: "review_ambiguous"},
		}
		return run.Planned{Items: []review.Item{item}}, nil
	}
	return w.engine(step)
}

// The CLI words the command an error tells the operator to run: it knows the
// workspace the command has to name.
func TestApprovalRefusalNamesTheCommandAsTheCLIWordsIt(t *testing.T) {
	w := newWorkspace(t)
	e := mappingEngine(w)
	v := w.plan(e).Version
	want := func(tool string) string {
		return "run '" + tool + " plan review-mappings' in a terminal, or edit its mapping.csv and run '" + tool + " plan approve-mappings'"
	}
	if err := e.CheckPlanSteps(t.Context(), v); err == nil || !strings.Contains(err.Error(), want("jsm-ops-migrator")) {
		t.Errorf("without a command: %v", err)
	}
	e.Command = func(args string) string { return `jsm-ops-migrator --workspace "/c d/w" ` + args }
	if err := e.CheckPlanSteps(t.Context(), v); err == nil || !strings.Contains(err.Error(), want(`jsm-ops-migrator --workspace "/c d/w"`)) {
		t.Errorf("with a command: %v", err)
	}
}

// A plan with calls that was built from a JSM read in another format has to
// be made again, and the new plan's users reviewed again. So apply says that
// before it asks for a review, the review can ask the same before it opens,
// and the menu's status, which has no key, agrees with both.
func TestAPlanToMakeAgainIsRefusedBeforeItsReview(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			ctx := t.Context()
			w := newWorkspace(t)
			users := newStep("users", &remote{objects: map[string]int{}})
			users.plan = func(run.PlanInput) (run.Planned, error) {
				return run.Planned{Items: []review.Item{
					{Key: "users/access/P1", Action: review.Create, ApprovalFor: "P1", Summary: "Invite P1"},
					{Key: "users/P1", Action: review.Manual, PagerDuty: &review.Ref{Type: "user", ID: "P1"},
						UserMapping: &review.UserMapping{Decision: "review_ambiguous"}},
				}}, nil
			}
			older := []run.Step{&versionedStep{fakeStep: users, version: 1}}
			newer := []run.Step{&versionedStep{fakeStep: users, version: 2}}
			v := w.plan(w.engine(older...)).Version
			if legacy {
				// A read made before a read recorded its steps.
				if _, err := w.st.DB().ExecContext(ctx, `UPDATE snapshot_reads SET readers = NULL`); err != nil {
					t.Fatal(err)
				}
			}
			plan := func() *run.PlanSummary {
				t.Helper()
				s, err := run.ReadStatus(ctx, w.ws)
				if err != nil || s.Plan == nil || !s.Plan.NeedsMappingApproval {
					t.Fatalf("status %+v, %v", s.Plan, err)
				}
				return s.Plan
			}

			e := w.engine(newer...)
			refused := func(err error) bool {
				return messagesExit(err) == messages.ExitValidationFailed && strings.Contains(err.Error(), "read formats; run plan again")
			}
			if err := e.CheckPlanRead(ctx, v); !refused(err) {
				t.Errorf("the review's check of a plan in the older format: %v", err)
			}
			if err := e.CheckPlanSteps(ctx, v); !refused(err) {
				t.Errorf("apply's check asks for something else first: %v", err)
			}
			if !plan().UnusableRead(run.ReadFormats(newer)) {
				t.Error("the status takes the plan for one these steps can run")
			}
			// The review of the whole plan has no step to ask: it goes by
			// the formats, as the status does, and says what apply says.
			if err := e.CheckReadFormats(ctx, v, run.ReadFormats(newer), ""); !refused(err) {
				t.Errorf("the check by formats of a plan in the older format: %v", err)
			}
			if err := e.CheckReadFormats(ctx, v); err != nil {
				t.Errorf("the check by formats, with none to go by: %v", err)
			}

			// The steps that made the read can run the plan, so its users
			// are what is left to review.
			same := w.engine(older...)
			if legacy {
				if err := same.CheckPlanRead(ctx, v); !refused(err) {
					t.Errorf("a read that recorded no steps: %v", err)
				}
				if !plan().UnusableRead(run.ReadFormats(older)) {
					t.Error("the status takes a read that recorded no steps for these steps' own")
				}
				if err := same.CheckReadFormats(ctx, v, run.ReadFormats(older)); !refused(err) {
					t.Errorf("the check by formats of a read that recorded no steps: %v", err)
				}
				return
			}
			if err := same.CheckPlanRead(ctx, v); err != nil {
				t.Errorf("the review's check of the steps' own plan: %v", err)
			}
			if err := same.CheckPlanSteps(ctx, v); messagesExit(err) != messages.ExitAwaitingInput || !strings.Contains(err.Error(), "needs reviewed user mappings") {
				t.Errorf("apply's check of the steps' own plan: %v", err)
			}
			if plan().UnusableRead(run.ReadFormats(older)) {
				t.Error("the status takes the steps' own plan for one to make again")
			}
			// One of several formats is enough, as for the status.
			if err := same.CheckReadFormats(ctx, v, run.ReadFormats(newer), run.ReadFormats(older)); err != nil {
				t.Errorf("the check by formats of the steps' own plan: %v", err)
			}
		})
	}
}

// A plan without calls looks nothing up in its JSM read, so apply runs it
// whatever made the read, and its review opens.
func TestAPlanWithoutCallsNeedsNoNewRead(t *testing.T) {
	ctx := t.Context()
	w := newWorkspace(t)
	e := mappingEngine(w)
	v := w.plan(e).Version
	if _, err := w.st.DB().ExecContext(ctx, `UPDATE snapshot_reads SET readers = 'users@7'`); err != nil {
		t.Fatal(err)
	}
	if err := e.CheckPlanRead(ctx, v); err != nil {
		t.Errorf("the review's check: %v", err)
	}
	s, err := run.ReadStatus(ctx, w.ws)
	if err != nil || s.Plan == nil || s.Plan.UnusableRead(run.ReadFormats(e.Steps)) {
		t.Errorf("status %+v, %v", s.Plan, err)
	}
	if err := e.CheckReadFormats(ctx, v, run.ReadFormats(e.Steps)); err != nil {
		t.Errorf("the check by formats: %v", err)
	}
}

func TestMappingApprovalHistoryAndReceiptRepair(t *testing.T) {
	w := newWorkspace(t)
	e := mappingEngine(w)
	v := w.plan(e).Version
	needApproval := func(want bool) {
		t.Helper()
		s, err := run.ReadStatus(t.Context(), w.ws)
		if err != nil || s.Plan == nil || s.Plan.NeedsMappingApproval != want {
			t.Fatalf("menu status %+v, %v", s, err)
		}
	}
	needApproval(true)
	if err := e.CheckPlanSteps(t.Context(), v); err == nil {
		t.Fatal("plan ready before approval")
	}
	save := func(who, decision string) *run.MappingApproval {
		t.Helper()
		a, err := e.SaveMappingApproval(t.Context(), v, who, []review.MappingDecision{{PagerDutyID: "P1", Decision: decision}})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	first := save("admin-a", "defer")
	needApproval(false)
	if err := e.CheckPlanSteps(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	w.wait(time.Minute)
	second := save("admin-a", "skip")
	w.wait(time.Minute)
	last := save("admin-b", "skip")
	expected := []run.MappingRevision{
		{ApprovedBy: first.ApprovedBy, ApprovedAt: first.ApprovedAt, Decisions: first.Decisions},
		{ApprovedBy: second.ApprovedBy, ApprovedAt: second.ApprovedAt, Decisions: second.Decisions},
	}
	if !reflect.DeepEqual(second.History, expected[:1]) || !reflect.DeepEqual(last.History, expected) {
		t.Fatalf("history: %+v", last)
	}
	path := filepath.Join(w.ws.ArtifactsDir(), last.Artifact)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	w.reopen()
	e = mappingEngine(w)
	w.wait(time.Minute)
	repaired := save("admin-b", "skip")
	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, back) || !reflect.DeepEqual(last, repaired) {
		t.Fatal("retry changed the approval or lost a revision")
	}
	var receipt run.MappingApproval
	if err := json.Unmarshal(back, &receipt); err != nil || len(receipt.History) != 2 {
		t.Fatalf("invalid receipt: %v", err)
	}
}

func TestLegacyMappingExportNeedsFreshPlan(t *testing.T) {
	w := newWorkspace(t)
	e := mappingEngine(w)
	v := w.plan(e).Version
	ctx := t.Context()
	// Existing rows have NULL in the column added by the review-format migration.
	if _, err := w.st.DB().ExecContext(ctx, "UPDATE plan_versions SET requires_mapping_review = NULL WHERE version = ?", v.Version); err != nil {
		t.Fatal(err)
	}
	old := w.mustLatest(e)
	status, err := run.ReadStatus(ctx, w.ws)
	if err != nil || !old.LegacyMappingExport || status.Plan == nil || !status.Plan.LegacyMappingExport {
		t.Fatalf("legacy plan status %+v, %v", status, err)
	}
	if err := e.CheckPlanSteps(ctx, old); err == nil || !strings.Contains(err.Error(), "run plan again") {
		t.Fatalf("legacy approval hint: %v", err)
	}
	// Simulate an already-approved plan from the earlier CLI.
	if _, err := e.SaveMappingApproval(ctx, old, "admin", []review.MappingDecision{{PagerDutyID: "P1", Decision: "defer"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.CheckPlanSteps(ctx, old); err != nil {
		t.Fatal(err)
	}
	status, err = run.ReadStatus(ctx, w.ws)
	if err != nil || status.Plan == nil || status.Plan.LegacyMappingExport || status.Plan.NeedsMappingApproval {
		t.Fatalf("previously approved plan status %+v, %v", status, err)
	}
	next := w.plan(e)
	if next.Unchanged || next.Version.Version != old.Version+1 || next.Version.LegacyMappingExport {
		t.Fatal("plan did not create a fresh mapping export for identical source data")
	}
	if err := e.CheckPlanSteps(ctx, next.Version); err == nil || !strings.Contains(err.Error(), "approve-mappings") {
		t.Fatalf("new plan approval hint: %v", err)
	}
}
