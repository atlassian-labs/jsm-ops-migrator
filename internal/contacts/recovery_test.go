package contacts

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func (f contactFixture) engine(t *testing.T) *run.Engine {
	t.Helper()
	ws, err := store.OpenWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), ws, testkit.NewMemoryKeyProvider(), store.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f.s.store = st
	return &run.Engine{Store: st, Workspace: ws, Steps: []run.Step{f.s}, Accounts: map[review.Side]review.MigrationAccount{review.PagerDuty: {ID: "example.pagerduty.com"}, review.JSM: {ID: "cloud", OrgID: "org"}}}
}

func TestGuardRecoveryInRecordedRun(t *testing.T) {
	ctx := t.Context()
	raw := pdContact{ID: "C1", Type: "email_contact_method", Address: "secondary@example.org"}
	f := newContactFixture(t, raw)
	f.defaultRules(t, true)
	f.p.List("/services", "services", []any{})
	f.p.Answer("/users/P1/notification_rules", map[string]any{"notification_rules": []any{map[string]any{"id": "R1", "type": "assignment_notification_rule", "urgency": "high", "start_delay_in_minutes": 0, "contact_method": map[string]string{"id": "C1"}}}})
	e := f.engine(t)
	pdRead, err := e.Read(ctx, review.PagerDuty)
	if err != nil {
		t.Fatal(err)
	}
	plan := func() *run.PlanVersion {
		t.Helper()
		read, err := e.Read(ctx, review.JSM)
		if err != nil {
			t.Fatal(err)
		}
		result, err := e.Plan(ctx, pdRead, read)
		if err != nil {
			t.Fatal(err)
		}
		return result.Version
	}
	v := plan()
	if len(v.Plan.Messages) != 1 || v.Plan.Messages[0].Code != "disable_new_alert" {
		t.Fatalf("expected one per-user warning: %+v", v.Plan.Messages)
	}
	confirm := review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now(),
		Accepted: []review.Accepted{{ID: v.Plan.Messages[0].ID(), Reason: "Test planned contact creation"}}}
	ruleID := "rule-create-alert"
	rulesPath := f.j.OpsPath("/v1/notification-rules")
	f.j.Answer("PATCH", rulesPath+"/"+ruleID, 200, map[string]any{})
	f.j.Answer("POST", f.j.OpsPath("/v1/users/contacts"), 422, map[string]string{"message": "invalid destination"})
	e.Progress = func(progress run.Progress) {
		if progress.Entry.JSM == nil || progress.Entry.JSM.Type != defaultRuleType || progress.Entry.State != review.Done {
			return
		}
		// The first GET still shows the old enabled rule. The subsequent GET
		// shows the PATCH, alongside an unrelated edit by the operator.
		modified := untouchedRules(t)
		for i := range modified {
			switch modified[i].ActionType {
			case "create-alert":
				disabled := false
				modified[i].Enabled = &disabled
				modified[i].Name = "My New Alert"
			case "schedule-start":
				modified[i].Name = "My Schedule Start"
			}
		}
		f.j.Answer("GET", rulesPath, 200, map[string]any{"values": modified})
		f.j.Fail("GET", rulesPath, jsmfake.Fault{Status: 200, Body: map[string]any{"values": untouchedRules(t)}})
	}
	res, err := e.Apply(ctx, v, confirm)
	if err != nil {
		t.Fatal(err)
	}
	writes := f.writes(t)
	if len(writes) != 2 || writes[0].Method != "PATCH" || writes[1].Method != "POST" || writes[1].Query.Get("addToDefaultRule") != "false" || res.Record.Counts().Failed != 1 {
		t.Fatalf("expected one PATCH and one rejected POST: %v, %+v", writes, res.Record.Counts())
	}
	report, err := os.ReadFile(filepath.Join(e.Workspace.ArtifactsDir(), res.Info.Record))
	if err != nil || !strings.Contains(string(report), "All dependent contact creates failed") || !strings.Contains(string(report), "PagerDuty user P1") {
		t.Fatalf("missing recovery task in run report: %v, %s", err, report)
	}
	guard := itemFor(t, run.Planned{Items: v.Plan.Items}, "disable-new-alert", review.Update)
	// Looking up this PATCH must not depend on access to contacts.
	beforeLookup := len(f.j.Requests())
	lookup, err := f.s.Lookup(ctx, guard, nil, nil)
	if err != nil || lookup.Outcome != run.LookupFound || *lookup.JSM != *guard.JSM {
		t.Fatalf("edited rule set hid guard: %+v, %v", lookup, err)
	}
	reads := f.j.Requests()[beforeLookup:]
	if len(reads) != 1 || reads[0].Path != rulesPath {
		t.Fatalf("guard lookup read unrelated resources: %v", reads)
	}
	next := plan()
	rows := run.Planned{Items: next.Plan.Items}
	checkRows(t, rows.Items, map[string]string{"rules": "still off", "rule/high/R1": "Review this event"})
	create := itemFor(t, rows, "contact/C1", review.Create)
	op, _, err := f.s.operation(create)
	if err != nil || !op.ReplaceAlerts || op.RuleID != ruleID || len(create.DependsOn) != 0 {
		t.Fatalf("replan lost previous guard: %+v, %v", op, err)
	}
}

func TestFreeHandoffUsesRuleStateBeforeContactCreation(t *testing.T) {
	for _, before := range []string{"defaults", "custom"} {
		t.Run(before, func(t *testing.T) {
			ctx := t.Context()
			email := pdContact{ID: "C1", Type: "email_contact_method", Address: "secondary@example.org"}
			f := newContactFixture(t, email)
			e := f.engine(t)
			f.s.tier = "free"
			f.p.List("/services", "services", []any{})
			f.p.Answer("/users/P1/oncall_handoff_notification_rules", map[string]any{"oncall_handoff_notification_rules": []any{
				map[string]any{"id": "H1", "handoff_type": "oncall", "notify_advance_in_minutes": 60, "contact_method": map[string]string{"id": email.ID}},
			}})
			path := f.j.OpsPath("/v1/notification-rules")
			rules := untouchedRules(t)
			if before == "custom" {
				for i := range rules {
					if rules[i].ActionType == "acknowledged-alert" {
						rules[i].Name = "Operator name"
					}
				}
			}
			f.j.Answer("GET", path, 200, map[string]any{"values": rules})
			pdRead, err := e.Read(ctx, review.PagerDuty)
			if err != nil {
				t.Fatal(err)
			}
			plan := func() *run.PlanVersion {
				t.Helper()
				jsmRead, err := e.Read(ctx, review.JSM)
				if err != nil {
					t.Fatal(err)
				}
				result, err := e.Plan(ctx, pdRead, jsmRead)
				if err != nil {
					t.Fatal(err)
				}
				return result.Version
			}
			v := plan()
			f.j.Answer("POST", f.j.OpsPath("/v1/users/contacts"), 201, map[string]any{"data": map[string]string{"id": "added"}})
			confirm := review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: "operator", At: time.Now(),
				Accepted: []review.Accepted{{ID: "contacts/P1/contact/C1/default_contact_step", Reason: "Reviewed the new contact step"}}}
			res, err := e.Apply(ctx, v, confirm)
			if err != nil || res.Record.Counts().Failed != 0 || len(f.writes(t)) != 1 {
				t.Fatalf("contact creation: %v, writes: %v", err, f.writes(t))
			}

			// Both accounts now look the same, including the step JSM added.
			rules = untouchedRules(t)
			for i := range rules {
				if rules[i].ActionType == "create-alert" {
					added := rules[i].Steps[0]
					added.Contact.To = email.Address
					rules[i].Steps = append(rules[i].Steps, added)
				}
			}
			f.j.Answer("GET", path, 200, map[string]any{"values": rules})
			f.target(map[string]any{"id": "added", "method": "email", "to": email.Address})
			f.s.activate = true
			next := plan()
			if before == "custom" {
				itemFor(t, run.Planned{Items: next.Plan.Items}, "rules", review.Skip)
				if next.Calls != 0 {
					t.Fatalf("customized user has %d planned writes", next.Calls)
				}
			} else {
				itemFor(t, run.Planned{Items: next.Plan.Items}, "notification-rule/schedule-start", review.Update)
			}
		})
	}
}

func TestRecoveryReportTracksOnlyTheAffectedUser(t *testing.T) {
	for _, tc := range []struct {
		state review.EntryState
		want  string
	}{{review.Failed, "All dependent"}, {review.Declined, "All dependent"}, {review.Pending, "confirmed yet"}, {review.Unknown, "confirmed yet"}, {review.Done, ""}} {
		t.Run(string(tc.state), func(t *testing.T) {
			gkey := "contacts/P1/disable-new-alert"
			ref := &review.Ref{Type: defaultRuleType, ID: "alert-rule"}
			plan := review.Plan{Items: []review.Item{{Key: gkey, Action: review.Update}, {Key: "contacts/P1/contact/A", Action: review.Create, DependsOn: []string{gkey}}, {Key: "contacts/P1/contact/B", Action: review.Create, DependsOn: []string{gkey}}, {Key: "contacts/P2/contact/C", Action: review.Create}}}
			record := review.Run{State: review.Interrupted, Entries: []review.Entry{{Key: gkey, State: review.Done, JSM: ref, PagerDuty: &review.Ref{Type: "user", ID: "P1"}}, {State: review.Failed}, {State: tc.state}, {State: review.Done}}}
			new(Step).AnnotateRun(plan, &record)
			msgs := record.Entries[1].Messages
			if tc.want == "" {
				if len(msgs) != 0 {
					t.Fatal(msgs)
				}
				return
			}
			if len(msgs) != 1 || msgs[0].Class != messages.ManualTask || !strings.Contains(msgs[0].Text, tc.want) {
				t.Fatalf("missing recovery guidance: %+v", msgs)
			}
		})
	}
}

func TestAliasReadErrorsRetainSafeClasses(t *testing.T) {
	a := pdContact{ID: "C1", Type: "email_contact_method", Address: "secondary@example.org"}
	b := a
	b.ID = "C2"
	f := newContactFixture(t, a, b)
	alias := itemFor(t, f.plan(t), "contact/C2", review.Verify)
	key := alias.DependsOn[0]
	deps := run.Results{key: {State: review.Done, JSM: &review.Ref{Type: "contact", ID: "created"}}}
	for _, tc := range []struct {
		status int
		kind   error
	}{{401, httperr.ErrUnauthorized}, {403, httperr.ErrForbidden}} {
		f.p.Fail("/users/P1/contact_methods", pdfake.Fault{Status: tc.status, Body: map[string]string{"message": a.Address}})
		_, err := f.s.Apply(t.Context(), alias, deps)
		if !errors.Is(err, tc.kind) || strings.Contains(err.Error(), a.Address) {
			t.Fatalf("source read lost classification or privacy: %v", err)
		}
		f.j.Fail(http.MethodGet, f.j.OpsPath("/v1/users/contacts"), jsmfake.Fault{Status: tc.status, Body: map[string]string{"message": a.Address}})
		_, err = f.s.readTarget(t.Context(), f.u)
		if !errors.Is(err, tc.kind) || strings.Contains(err.Error(), a.Address) {
			t.Fatalf("target read lost classification or privacy: %v", err)
		}
	}
	for _, ref := range []*review.Ref{nil, {Type: "user", ID: "wrong"}, {Type: "contact", ID: ""}} {
		deps[key] = run.Result{State: review.Done, JSM: ref}
		if _, err := f.s.Apply(t.Context(), alias, deps); !errors.Is(err, httperr.ErrInvalid) {
			t.Fatalf("accepted invalid dependency: %v", err)
		}
	}
	if slices.ContainsFunc(f.j.Requests(), func(r jsmfake.Request) bool { return r.Method != "GET" }) {
		t.Fatal("alias wrote to JSM")
	}
}
