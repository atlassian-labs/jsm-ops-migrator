package contacts

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func TestMappedUserPreview(t *testing.T) {
	ctx := context.Background()
	p := pdfake.New(t, "pd-key")
	j := jsmfake.New(t, jsmfake.Account{CloudID: "cloud-1", Email: "admin@example.org", Token: "token"}, jsmfake.PageSize(1))
	s := Step{pd: p.Client(), ops: ops.New(j.Client(), "cloud-1"), cipher: testkit.NewStore(t).Cipher(), tier: "standard"}
	u := identity{"P1", "org:account"}
	num := strings.Repeat("0", 8)
	email := "personal@example.org"
	p.Answer("/users/P1/contact_methods", map[string]any{"contact_methods": []any{
		map[string]any{"id": "C1", "type": "email_contact_method", "address": email},
		map[string]any{"id": "C2", "type": "sms_contact_method", "country_code": 1, "address": num},
		map[string]any{"id": "C3", "type": "push_notification_contact_method", "label": "private-device-label"},
	}})
	p.Answer("/users/P1/notification_rules", map[string]any{"notification_rules": []any{
		map[string]any{"id": "R1", "type": "assignment_notification_rule", "urgency": "low", "start_delay_in_minutes": 3, "contact_method": map[string]string{"id": "C2"}},
	}})
	p.Answer("/users/P1/oncall_handoff_notification_rules", map[string]any{"oncall_handoff_notification_rules": []any{
		map[string]any{"id": "H1", "handoff_type": "both", "notify_advance_in_minutes": 20, "contact_method": map[string]string{"id": "C1"}},
	}})
	p.Answer("/users/P1/status_update_notification_rules", map[string]any{"status_update_notification_rules": []any{map[string]string{"id": "R2"}}})
	j.List("GET", j.OpsPath("/v1/users/contacts"), "values", []any{
		map[string]any{"id": "J1", "method": "email", "to": strings.ToUpper(email), "applyOrder": 0},
		map[string]any{"id": "J2", "method": "sms", "to": "1-" + num, "status": map[string]bool{"enabled": false}},
	})
	j.Answer("GET", j.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": []any{}})

	source, err := s.readSource(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	target, err := s.readTarget(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range p.Requests() {
		if req.Path == "/users/P1/notification_rules" && req.Query.Get("urgency") != "all" {
			t.Fatal("the read omits low urgency")
		}
	}
	for _, req := range j.Requests() {
		if req.Method != "GET" || req.Query.Get("targetAccountId") != u.target {
			t.Fatalf("wrong target or method for %s", req.Path)
		}
	}
	items := plannedItems(t, *source, *target, s.tier)
	checkRows(t, items, map[string]string{
		"contact/C1": "Reuse the matching destination", "contact/C2": "contact is disabled",
		"contact/C3": "Device-bound", "rule/low/R1": "delay 3 minutes", "rule/both/H1": "Rounded from 20",
		"rule/status-update/R2": "no JSM equivalent",
	})
	for _, data := range []any{source, target, items} {
		b, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{email, num, "private-device-label"} {
			if strings.Contains(strings.ToLower(string(b)), secret) {
				t.Fatal("a contact destination or device label escaped into the snapshot or review")
			}
		}
		if err := review.ScreenPayload(b); err != nil {
			t.Fatal(err)
		}
	}

	// A source account without urgencies can still have high-urgency rules.
	p.Fail("/users/P1/notification_rules", pdfake.Fault{Status: 402})
	p.Answer("/users/P1/notification_rules", map[string]any{"notification_rules": []any{
		map[string]any{"id": "R1", "type": "assignment_notification_rule", "start_delay_in_minutes": 0, "contact_method": map[string]string{"id": "C1"}},
	}})
	fallback, err := s.readSource(ctx, u)
	if err != nil || !fallback.HighOnly {
		t.Fatalf("high-only fallback: %v", err)
	}
	checkRows(t, plannedItems(t, *fallback, *target, s.tier), map[string]string{"urgency": "only high-urgency", "rule/high/R1": "High urgency"})
	p.Answer("/users/P1/contact_methods", map[string]any{"contact_methods": nil})
	if _, err := s.readSource(ctx, u); err == nil {
		t.Fatal("null contact list was accepted")
	}
}

func plannedItems(t *testing.T, src sourceInventory, dst targetInventory, tier string) []review.Item {
	t.Helper()
	p, err := planUser(identity{"P1", "org:account"}, src, dst, tier)
	if err != nil {
		t.Fatal(err)
	}
	return p.Items
}

func checkRows(t *testing.T, items []review.Item, want map[string]string) {
	t.Helper()
	for _, item := range items {
		if strings.Contains(item.Key, "/rule/") && (item.Action.Calls() || len(item.Payload) != 0) {
			t.Fatal("notification-rule proposal contains a write")
		}
		key := strings.TrimPrefix(item.Key, "contacts/P1/")
		if fragment, ok := want[key]; ok {
			if !strings.Contains(item.Summary, fragment) {
				t.Errorf("%s: %q lacks %q", key, item.Summary, fragment)
			}
			delete(want, key)
		}
	}
	for k := range want {
		t.Errorf("missing row %s", k)
	}
}

func TestPartialReadsAndChangedMappings(t *testing.T) {
	ctx := context.Background()
	st := testkit.NewStore(t)
	p := pdfake.New(t, "pd-key")
	j := jsmfake.New(t, jsmfake.Account{CloudID: "cloud-1", Email: "admin@example.org", Token: "token"})
	s := &Step{pd: p.Client(), ops: ops.New(j.Client(), "cloud-1"), cipher: st.Cipher(), tier: "standard",
		users: []identity{{"P0", "unreadable"}, {"P1", "ready"}, {"P2", ""}, {"P3", "duplicate-rules"}}}
	// P0 is denied and P1 can still be reviewed in the same plan.
	p.Fail("/users/P0/contact_methods", pdfake.Fault{Status: 403})
	for _, resource := range []string{"contact_methods", "notification_rules", "oncall_handoff_notification_rules", "status_update_notification_rules"} {
		for _, id := range []string{"P1", "P2", "P3"} {
			p.Answer("/users/"+id+"/"+resource, map[string]any{resource: []any{}})
		}
	}
	p.Answer("/users/P3/status_update_notification_rules", map[string]any{"status_update_notification_rules": []any{
		map[string]string{"id": "R1"}, map[string]string{"id": "R1"},
	}})
	p.List("/services", "services", []any{})
	for _, path := range []string{"/v1/users/contacts", "/v1/notification-rules"} {
		j.Answer("GET", j.OpsPath(path), 200, map[string]any{"values": []any{}})
	}
	readers := []discover.Reader{s}
	src, err := discover.Read(ctx, st, review.PagerDuty, review.MigrationAccount{ID: "example.pagerduty.com"}, readers, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := discover.Read(ctx, st, review.JSM, review.MigrationAccount{ID: "cloud-1", OrgID: "org"}, readers, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if src.Complete() || dst.Complete() {
		t.Fatal("partial read was not reported")
	}
	in := run.PlanInput{PagerDuty: src, JSM: dst}
	plan, err := s.Plan(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	checkRows(t, plan.Items, map[string]string{"contacts/P0": "HTTP 403", "rules": "No existing JSM rules",
		"contacts/P2": "no target account ID", "contacts/P3": "duplicate PagerDuty notification rule"})
	report := review.Plan{Version: 1, Items: plan.Items, Reads: []review.Read{src.Read(), dst.Read()}, Messages: append(src.Problems(), dst.Problems()...)}
	if err := report.Check(); err != nil {
		t.Fatal(err)
	}

	s.users[1].target = "changed-after-read"
	plan, err = s.Plan(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Messages) != 1 || plan.Messages[0].Code != "refresh_contacts" || plan.Messages[0].Item != "contacts/P1" {
		t.Fatal("stale mapping was not blocked")
	}
	for _, mode := range []struct {
		rules, activate bool
		flag            string
	}{
		{false, false, "--contacts"}, {true, false, "--notification-rules"}, {false, true, "--activate-notification-rules"},
	} {
		s.rulesOnly, s.activate = mode.rules, mode.activate
		current, err := s.Plan(ctx, in)
		if err != nil || len(current.Messages) != 1 || !strings.Contains(current.Messages[0].Text, "plan "+mode.flag+" again") {
			t.Fatalf("refresh %s: %v %v", mode.flag, current.Messages, err)
		}
	}
	for _, item := range plan.Items {
		if strings.HasPrefix(item.Key, "contacts/P1/") {
			t.Fatal("planned from a different account's cached data")
		}
	}
}

func TestContactEligibilityAndPlanLimits(t *testing.T) {
	s := Step{cipher: testkit.NewStore(t).Cipher()}
	for _, raw := range []pdContact{
		{Type: "phone_contact_method", CountryCode: 1, Address: "***-last"},
		{Type: "sms_contact_method", CountryCode: 1, Address: "123,4"},
		{Type: "email_contact_method", Address: "pager@eu.opsgenie.net"},
		{Type: "email_contact_method", Address: "user@example.org", Blacklisted: true},
		{Type: "whatsapp_contact_method"}, {Type: "other"},
	} {
		c, _ := s.decodeContact("P1", raw)
		if c.Skip == "" || c.Match != "" {
			t.Errorf("unexpected proposal for %s", raw.Type)
		}
	}
	raw := pdContact{Type: "email_contact_method", Address: "user@example.org"}
	c1, _ := s.decodeContact("P1", raw)
	c2, _ := s.decodeContact("P2", raw)
	if c1.Match == c2.Match {
		t.Fatal("destination fingerprint was shared between users")
	}
	src := sourceInventory{Contacts: []contact{{ID: "A", Method: "email", Match: "new"}, {ID: "B", Method: "email", Match: "extra"}, {ID: "C", Method: "voice", Match: "voice"}, {ID: "D", Method: "email", Match: "new"}}, Rules: []rule{{"R1", "A", "high", 0}, {"H1", "A", "offcall", 60}}}
	dst := targetInventory{RuleState: "empty", HasPrimaryEmail: true, Existing: map[string][]existingContact{"email": {{Match: "primary"}}}}
	checkRows(t, plannedItems(t, src, dst, "free"), map[string]string{"contact/A": "Create this", "contact/B": "two contact slots", "contact/C": "require a paid", "contact/D": "already proposed", "rule/high/R1": "Report only", "rule/offcall/H1": "Merge into the default"})
	dst.RuleState = "custom"
	checkRows(t, plannedItems(t, src, dst, "free"), map[string]string{"rules": "immediate step", "contact/A": "Create this", "rule/high/R1": "Preserve", "rule/offcall/H1": "Preserve"})
}

func TestLimitedSlotsGoToMigratableRules(t *testing.T) {
	src := sourceInventory{
		Contacts: []contact{{ID: "A", Method: "sms", Match: "a"}, {ID: "B", Method: "sms", Match: "b"}, {ID: "C", Method: "sms", Match: "c"}},
		Rules:    []rule{{"R0", "A", "unsupported-alert", 0}, {"R1", "B", "high", 0}, {"R2", "C", "both", 0}},
	}
	dst := targetInventory{RuleState: "defaults", NewAlertID: "rule-create-alert"}
	checkRows(t, plannedItems(t, src, dst, "standard"), map[string]string{"contact/A": "slots", "rule/high/R1": "High urgency", "rule/both/R2": "Propose schedule"})
	checkRows(t, plannedItems(t, src, dst, "free"), map[string]string{"contact/A": "Create this", "contact/B": "slots", "rule/both/R2": "Merge into the default"})
	dst.RuleState = "custom"
	checkRows(t, plannedItems(t, src, dst, "standard"), map[string]string{"contact/A": "Create this", "contact/C": "slots", "rule/high/R1": "Preserve"})
}

func TestCappedServiceUrgencyIsAdvisory(t *testing.T) {
	ctx := t.Context()
	st := testkit.NewStore(t)
	p := pdfake.New(t, "pd-key")
	services := make([]any, pd.Window+1)
	for i := range services {
		services[i] = map[string]any{"id": fmt.Sprintf("S%d", i), "incident_urgency_rule": serviceUrgency{Type: "constant", Urgency: "high"}}
	}
	services[0] = map[string]any{"id": "S0", "incident_urgency_rule": serviceUrgency{Type: "constant", Urgency: "low"}}
	p.List("/services", "services", services)
	s := &Step{pd: p.Client()}
	src, err := discover.Read(ctx, st, review.PagerDuty, review.MigrationAccount{ID: "example.pagerduty.com"}, []discover.Reader{s}, time.Now)
	if err != nil || !src.Complete() {
		t.Fatalf("capped service read: %v, %v", src, err)
	}
	plan, err := s.Plan(ctx, run.PlanInput{PagerDuty: src})
	if err != nil || len(plan.Messages) != 1 || plan.Messages[0].Class != messages.Information || plan.Messages[0].Code != "service_urgency_coverage" {
		t.Fatalf("service coverage notice: %+v, %v", plan.Messages, err)
	}
	checkRows(t, plan.Items, map[string]string{"contacts/services/S0": "low-urgency incidents"})
}

func untouchedRules(t *testing.T) []opsRule {
	t.Helper()
	data, err := os.ReadFile("testdata/default-notification-rules.json")
	if err != nil {
		t.Fatal(err)
	}
	var rules []opsRule
	if err := json.Unmarshal(data, &rules); err != nil {
		t.Fatal(err)
	}
	for i := range rules {
		rules[i].ID = "rule-" + rules[i].ActionType
	}
	return rules
}

func TestOnlyUntouchedRulesCountAsDefaults(t *testing.T) {
	rules := untouchedRules(t)
	primary := "primary@example.org"
	if got := classifyRules(rules, primary); got != "defaults" {
		t.Fatalf("untouched defaults classified as %s", got)
	}
	if classifyRules(rules[1:], primary) != "custom" {
		t.Fatal("partial defaults could be overwritten")
	}
	for _, r := range rules {
		step := &r.Steps[0]
		original := step.SendAfter
		if r.ActionType == "create-alert" || r.ActionType == "assigned-alert" {
			step.SendAfter = nil
			if classifyRules(rules, primary) != "custom" {
				t.Errorf("%s without a delay classified as a default", r.ActionType)
			}
		}
		delayed := 5
		step.SendAfter = &delayed
		if classifyRules(rules, primary) != "custom" {
			t.Errorf("%s with a nonzero delay classified as a default", r.ActionType)
		}
		step.SendAfter = original
	}
	if classifyRules(nil, "") != "empty" {
		t.Fatal("new user misclassified")
	}
}
