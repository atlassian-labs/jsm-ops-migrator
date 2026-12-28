package contacts

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

func stagedRuleFixture(t *testing.T) (contactFixture, sourceInventory, *targetInventory, func(review.Ref, string) (review.Ref, bool)) {
	t.Helper()
	raw := pdContact{ID: "C1", Type: "email_contact_method", Address: "primary@example.org"}
	f := newContactFixture(t, raw)
	c, _ := f.s.decodeContact(f.u.source, raw)
	src := sourceInventory{Contacts: []contact{c}, Rules: []rule{
		{"R2", "C1", "high", 5}, {"R1", "C1", "high", 0}, {"R3", "C1", "low", 12}, {"H1", "C1", "both", 20}}}
	dst, err := f.s.readTarget(t.Context(), f.u)
	if err != nil {
		t.Fatal(err)
	}
	mapped := func(pd review.Ref, kind string) (review.Ref, bool) {
		return review.Ref{Type: "contact", ID: "primary"}, pd == (review.Ref{Type: "contact", ID: "C1"}) && kind == "contact"
	}
	return f, src, dst, mapped
}

func TestStagePaidRulesAndReconcile(t *testing.T) {
	f, src, dst, mapped := stagedRuleFixture(t)
	f.s.initialRules = map[identity]string{f.u: dst.RuleState}
	items, err := planRuleGroups(f.u, src, *dst, "standard", mapped)
	if err != nil || len(items) != 4 {
		t.Fatalf("items %d: %v", len(items), err)
	}
	// These are the same payloads written to plan.json and the encrypted workspace.
	plan := review.Plan{Version: 1, Items: items}
	if err := plan.Check(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(items)
	if err != nil || strings.Contains(string(data), "primary@example.org") {
		t.Fatal("destination escaped into plan")
	}
	path := f.j.OpsPath("/v1/notification-rules")
	deps := run.Results{}
	var rules []opsRule
	for i, it := range items {
		id := []string{"high", "low", "end", "start"}[i]
		if i == 1 {
			// The first POST was acknowledged, but the next list still omits it.
			f.j.Fail("GET", path, jsmfake.Fault{Status: 200, Body: map[string]any{"values": []any{}}})
		}
		f.j.Answer("POST", path, 201, map[string]string{"id": id})
		out, err := f.s.Apply(t.Context(), it, deps)
		if err != nil || out.JSM == nil || out.JSM.ID != id {
			t.Fatalf("%s: %+v %v", it.Key, out, err)
		}
		requests := f.writes(t)
		var r opsRule
		if err := json.Unmarshal(requests[len(requests)-1].Body, &r); err != nil {
			t.Fatal(err)
		}
		if r.Enabled == nil || *r.Enabled || r.Criteria.Type != "match-all" || len(r.Steps) == 0 || r.Steps[0].Contact.To != "primary@example.org" {
			t.Fatalf("bad rule: %+v", r)
		}
		if got := requests[len(requests)-1].Create; got != "notification_rule" {
			t.Fatalf("%s: the create named the kind %q, want notification_rule", it.Key, got)
		}
		if i < 2 {
			var fields struct{ Order *int }
			if err := json.Unmarshal(requests[len(requests)-1].Body, &fields); err != nil || fields.Order == nil || *fields.Order != i {
				t.Fatalf("order %v: %v", fields.Order, err)
			}
			if i == 0 && (len(r.Steps) != 2 || *r.Steps[0].SendAfter != 0 || *r.Steps[1].SendAfter != 5) {
				t.Fatalf("high urgency steps: %v", r.Steps)
			}
		} else if !slices.Equal(r.NotificationTime, []string{"15-minutes-ago"}) || r.Steps[0].SendAfter != nil {
			t.Fatalf("handoff: %+v", r)
		}
		r.ID = id
		rules = append(rules, r)
		f.j.Answer("GET", path, 200, map[string]any{"values": rules})
		got, err := f.s.Lookup(t.Context(), it, deps, nil)
		if err != nil || got.Outcome != run.LookupFound || *got.JSM != *out.JSM {
			t.Fatalf("lookup: %+v %v", got, err)
		}
		deps[it.Key] = run.Result{State: review.Done, JSM: out.JSM}
	}
	duplicate := rules[0]
	duplicate.ID = "duplicate"
	f.j.Answer("GET", path, 200, map[string]any{"values": []opsRule{rules[0], duplicate}})
	got, err := f.s.Lookup(t.Context(), items[0], nil, nil)
	if err != nil || got.Outcome != run.LookupUnknown {
		t.Fatalf("ambiguous create: %+v %v", got, err)
	}
	if got := len(f.writes(t)); got != 4 {
		t.Fatalf("%d writes", got)
	}
}

func TestRuleLookupAfterUncertainCreate(t *testing.T) {
	f, src, dst, mapped := stagedRuleFixture(t)
	items, err := planRuleGroups(f.u, src, *dst, "standard", mapped)
	if err != nil {
		t.Fatal(err)
	}
	item := items[0]
	path := f.j.OpsPath("/v1/notification-rules")
	f.j.Answer("POST", path, 503, map[string]string{"message": "temporarily unavailable"})
	if _, err := f.s.Apply(t.Context(), item, nil); err == nil {
		t.Fatal("expected an uncertain create")
	}
	var created opsRule
	writes := f.writes(t)
	if len(writes) != 1 {
		t.Fatalf("expected one create, got %d", len(writes))
	}
	if err := json.Unmarshal(writes[0].Body, &created); err != nil {
		t.Fatal(err)
	}
	created.ID = "created"
	renamed := created
	renamed.Name = "Edited in JSM"
	for _, tc := range []struct {
		name  string
		rules []opsRule
		want  run.LookupOutcome
	}{
		{"not visible", []opsRule{}, run.LookupNotFound},
		{"visible", []opsRule{created}, run.LookupFound},
		{"edited", []opsRule{renamed}, run.LookupUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.j.Answer("GET", path, 200, map[string]any{"values": tc.rules})
			got, err := f.s.Lookup(t.Context(), item, nil, nil)
			if err != nil || got.Outcome != tc.want {
				t.Fatalf("lookup: %+v %v", got, err)
			}
		})
	}
	if got := len(f.writes(t)); got != 1 {
		t.Fatalf("lookup repeated the create: %d writes", got)
	}
}

func TestRuleStageProtectsExistingSettingsAndMappings(t *testing.T) {
	f, src, dst, mapped := stagedRuleFixture(t)
	for _, tc := range []struct {
		name, tier, state string
		known             bool
	}{
		{"free", "free", "empty", true}, {"missing-mapping", "standard", "empty", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := *dst
			target.RuleState = tc.state
			items, err := planRuleGroups(f.u, src, target, tc.tier, func(pd review.Ref, kind string) (review.Ref, bool) {
				ref, known := mapped(pd, kind)
				return ref, known && tc.known
			})
			if err != nil || len(items) == 0 {
				t.Fatalf("plan: %v: %v", items, err)
			}
			for _, it := range items {
				if it.Action.Calls() {
					t.Fatalf("unexpected call: %s", it.Key)
				}
			}
		})
	}
	items, err := planRuleGroups(f.u, src, *dst, "standard", mapped)
	if err != nil {
		t.Fatal(err)
	}
	f.j.Answer("GET", f.j.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": []map[string]any{{"id": "custom", "name": "Edited"}}})
	if _, err = f.s.Apply(t.Context(), items[0], nil); err == nil {
		t.Fatal("unexpected target edit accepted")
	}
	f.j.Answer("GET", f.j.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": []any{}})
	f.j.Answer("GET", f.j.OpsPath("/v1/users/contacts"), 200, map[string]any{"values": []map[string]any{{"id": "primary", "method": "email", "to": "changed@example.org"}}})
	if _, err = f.s.Apply(t.Context(), items[0], nil); err == nil {
		t.Fatal("changed contact accepted")
	}
	if len(f.writes(t)) != 0 {
		t.Fatal("wrote with stale inputs")
	}
}

func TestContactOmissionsAndMissingMappings(t *testing.T) {
	f, src, dst, mapped := stagedRuleFixture(t)
	src.Contacts = append(src.Contacts, contact{ID: "C2", Method: "sms", Match: "third"}, contact{ID: "C3", Method: "voice", Match: "missing"})
	dst.Existing["sms"] = []existingContact{{ID: "one", Match: "first"}, {ID: "two", Match: "second"}}
	src.Rules = append(src.Rules, rule{"R4", "C2", "high", 2}, rule{"R5", "C3", "low", 3})
	rows, err := f.s.planRules(f.u, src, *dst, mapped, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan := run.Planned{Items: rows}
	high := itemFor(t, plan, "notification-rule/high", review.Create)
	if !strings.Contains(high.Summary, "C2") || !strings.Contains(high.Summary, "two contact slots") {
		t.Fatal(high.Summary)
	}
	low := itemFor(t, plan, "notification-rule/low", review.Manual)
	if !strings.Contains(low.Summary, "C3") {
		t.Fatal(low.Summary)
	}
	itemFor(t, plan, "notification-rule/schedule-end-H1", review.Create)
	dst.Rules["high-rule"] = ruleView{Event: "create-alert", Content: "reviewed", Ready: true, Enabled: new(bool)}
	recorded := func(pd review.Ref, kind string) (review.Ref, bool) {
		if kind == notificationRuleType && pd.ID == "P1/high" {
			return review.Ref{Type: kind, ID: "high-rule"}, true
		}
		return mapped(pd, kind)
	}
	f.s.activate = true
	rows, err = f.s.planRules(f.u, src, *dst, recorded, map[string]string{"high-rule": "high"})
	if err != nil {
		t.Fatal(err)
	}
	plan.Items = rows
	itemFor(t, plan, "notification-rule/high", review.Update)
	itemFor(t, plan, "notification-rule/low", review.Manual)

}

func TestRoundedHandoffsKeepExistingReceipt(t *testing.T) {
	f, src, dst, contacts := stagedRuleFixture(t)
	src.Rules = []rule{{"Hnew", "C1", "both", 10}, {"Hold", "C1", "oncall", 20}}
	dst.Rules["old"] = ruleView{Event: "schedule-start"}
	mapped := func(pd review.Ref, kind string) (review.Ref, bool) {
		if kind == notificationRuleType && pd.ID == "P1/schedule-start-Hold" {
			return review.Ref{Type: kind, ID: "old"}, true
		}
		return contacts(pd, kind)
	}
	for i := 0; i < 2; i++ {
		rows, err := planRuleGroups(f.u, src, *dst, "standard", mapped)
		if err != nil || len(rows) != 2 {
			t.Fatalf("handoff rows: %+v %v", rows, err)
		}
		start := itemFor(t, run.Planned{Items: rows}, "notification-rule/schedule-start-Hold", review.Create)
		if !strings.Contains(start.Summary, "rounded from 10 minutes to 15") || !strings.Contains(start.Summary, "rounded from 20 minutes to 15") {
			t.Fatal(start.Summary)
		}
		slices.Reverse(src.Rules)
	}
}
