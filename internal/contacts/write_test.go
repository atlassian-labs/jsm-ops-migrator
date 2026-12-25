package contacts

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

type contactFixture struct {
	s *Step
	u identity
	p *pdfake.Fake
	j *jsmfake.Fake
}

func newContactFixture(t *testing.T, raw ...pdContact) contactFixture {
	t.Helper()
	p := pdfake.New(t, "pd-key")
	j := jsmfake.New(t, jsmfake.Account{CloudID: "cloud", Email: "operator@example.org", Token: "token"})
	u := identity{"P1", "target:account"}
	s := &Step{pd: p.Client(), ops: ops.New(j.Client(), "cloud"), store: testkit.NewStore(t), tier: "standard", users: []identity{u}}
	f := contactFixture{s, u, p, j}
	for _, resource := range []string{"notification_rules", "oncall_handoff_notification_rules", "status_update_notification_rules"} {
		p.Answer("/users/P1/"+resource, map[string]any{resource: []any{}})
	}
	f.contacts(raw...)
	f.target()
	j.Answer("GET", j.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": []any{}})
	return f
}

func (f contactFixture) contacts(raw ...pdContact) {
	f.p.Answer("/users/P1/contact_methods", map[string]any{"contact_methods": raw})
}

func (f contactFixture) target(extra ...map[string]any) {
	all := []map[string]any{{"id": "primary", "method": "email", "to": "primary@example.org", "applyOrder": 0}}
	f.j.Answer("GET", f.j.OpsPath("/v1/users/contacts"), 200, map[string]any{"values": append(all, extra...)})
}

func (f contactFixture) plan(t *testing.T) run.Planned {
	t.Helper()
	src, err := f.s.readSource(t.Context(), f.u)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := f.s.readTarget(t.Context(), f.u)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := f.s.planUser(f.u, *src, *dst)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func itemFor(t *testing.T, plan run.Planned, suffix string, action review.Action) review.Item {
	t.Helper()
	for _, it := range plan.Items {
		if it.Key == "contacts/P1/"+suffix && it.Action == action {
			return it
		}
	}
	t.Fatalf("missing %s %s", action, suffix)
	return review.Item{}
}

func (f contactFixture) writes(t *testing.T) []jsmfake.Request {
	t.Helper()
	var requests []jsmfake.Request
	for _, r := range f.j.Requests() {
		if r.Query.Get("targetAccountId") != f.u.target {
			t.Fatal("unscoped JSM request")
		}
		if r.Method != "GET" {
			requests = append(requests, r)
		}
	}
	return requests
}

func TestCreateContactAndReuse(t *testing.T) {
	phone := strings.Repeat("0", 7)
	for _, tc := range []struct{ method, pdType, address, want string }{
		{"email", "email_contact_method", "Case@example.org", "Case@example.org"},
		{"sms", "sms_contact_method", "(" + phone + ")", "1-" + phone},
		{"voice", "phone_contact_method", "(" + phone + ")", "1-" + phone},
	} {
		t.Run(tc.method, func(t *testing.T) {
			c := pdContact{ID: "C1", Type: tc.pdType, CountryCode: 1, Address: tc.address}
			alias := c
			alias.ID = "C2"
			f := newContactFixture(t, c, alias)
			plan := f.plan(t)
			it := itemFor(t, plan, "contact/C1", review.Create)
			duplicate := itemFor(t, plan, "contact/C2", review.Verify)
			if !slices.Equal(duplicate.DependsOn, []string{it.Key}) {
				t.Fatal("duplicate lost its dependency")
			}
			path := f.j.OpsPath("/v1/users/contacts")
			f.j.Answer("POST", path, 201, map[string]any{"data": map[string]string{"id": "made"}})
			out, err := f.s.Apply(t.Context(), it, nil)
			wantRef := review.Ref{Type: "contact", ID: "made"}
			if err != nil || out.JSM == nil || *out.JSM != wantRef || out.Status != 201 {
				t.Fatalf("contact receipt: %+v, %v", out, err)
			}
			data, err := json.Marshal([]any{plan, out})
			if err != nil || strings.Contains(string(data), tc.want) || strings.Contains(string(data), tc.address) {
				t.Fatal("destination in review or receipt")
			}
			writes := f.writes(t)
			if len(writes) != 1 || writes[0].Method != "POST" || writes[0].Path != path || writes[0].Query.Has("addToDefaultRule") {
				t.Fatal("unexpected contact write")
			}
			if writes[0].Create != "contact" {
				t.Fatalf("the create named the kind %q, want contact", writes[0].Create)
			}
			var body map[string]string
			if json.Unmarshal(writes[0].Body, &body) != nil || len(body) != 2 || body["method"] != tc.method || body["to"] != tc.want {
				t.Fatal("incorrect contact payload")
			}
			found := map[string]any{"id": "made", "method": tc.method, "to": tc.want}
			f.target(found)
			deps := run.Results{it.Key: {State: review.Done, JSM: &wantRef}}
			for _, row := range []review.Item{it, duplicate} {
				got, err := f.s.Apply(t.Context(), row, deps)
				if err != nil || got.JSM == nil || *got.JSM != wantRef {
					t.Fatalf("reuse: %+v, %v", got, err)
				}
			}
			// An eventually consistent list may still lack the completed create.
			f.target()
			before := len(f.j.Requests())
			aliasOut, err := f.s.Apply(t.Context(), duplicate, deps)
			if err != nil || aliasOut.JSM == nil || *aliasOut.JSM != wantRef || len(f.j.Requests()) != before {
				t.Fatalf("alias did not use the confirmed create: %+v, %v", aliasOut, err)
			}
			alias.Address = "changed@example.org"
			f.contacts(c, alias)
			if _, err := f.s.Apply(t.Context(), duplicate, deps); !errors.Is(err, httperr.ErrInvalid) {
				t.Fatal("alias accepted a changed PagerDuty destination")
			}
			if len(f.writes(t)) != 1 {
				t.Fatal("a matching destination was posted twice")
			}
		})
	}
}

func TestContactWriteResponseIsPrivate(t *testing.T) {
	raw := pdContact{ID: "C1", Type: "email_contact_method", Address: "secondary@example.org"}
	f := newContactFixture(t, raw)
	it := itemFor(t, f.plan(t), "contact/C1", review.Create)
	path := f.j.OpsPath("/v1/users/contacts")
	f.j.Answer("POST", path, 400, map[string]string{"message": "disposable email: " + raw.Address})
	_, err := f.s.Apply(t.Context(), it, nil)
	if !errors.Is(err, httperr.ErrInvalid) || !strings.Contains(err.Error(), "disposable") || strings.Contains(err.Error(), raw.Address) {
		t.Fatal("contact rejection did not retain a safe reason")
	}
	f.j.Answer("POST", path, 201, map[string]any{"data": map[string]string{"id": "created"}, "message": raw.Address + " requires verification"})
	out, err := f.s.Apply(t.Context(), it, nil)
	if err != nil || len(out.Messages) == 0 || out.Messages[0].Code != "contact_verification_required" || strings.Contains(out.Messages[0].Text, raw.Address) {
		t.Fatal("verification status did not get a private message")
	}
}

func TestContactDriftPreventsWrite(t *testing.T) {
	raw := pdContact{ID: "C1", Type: "phone_contact_method", CountryCode: 1, Address: strings.Repeat("0", 7)}
	for _, change := range []string{"source", "blacklisted", "tier", "slots", "mapping", "ambiguous"} {
		t.Run(change, func(t *testing.T) {
			f := newContactFixture(t, raw)
			it := itemFor(t, f.plan(t), "contact/C1", review.Create)
			switch change {
			case "source", "blacklisted":
				changed := raw
				if change == "source" {
					changed.Address = strings.Repeat("1", 7)
				} else {
					changed.Blacklisted = true
				}
				f.contacts(changed)
			case "tier":
				f.s.tier = "free"
			case "mapping":
				f.s.users = []identity{{f.u.source, "other"}}
			case "slots", "ambiguous":
				a, b := "1-"+strings.Repeat("2", 7), "1-"+strings.Repeat("3", 7)
				if change == "ambiguous" {
					a, b = "1-"+raw.Address, "1-"+raw.Address
				}
				f.target(map[string]any{"id": "a", "method": "voice", "to": a}, map[string]any{"id": "b", "method": "voice", "to": b})
			}
			if _, err := f.s.Apply(t.Context(), it, nil); err == nil || len(f.writes(t)) != 0 {
				t.Fatal("changed contact was writable")
			}
		})
	}
}

func (f contactFixture) defaultRules(t *testing.T, enabled bool) {
	t.Helper()
	rules := untouchedRules(t)
	for i := range rules {
		if rules[i].ActionType == "create-alert" {
			rules[i].Enabled = &enabled
		}
	}
	f.j.Answer("GET", f.j.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": rules})
}

func TestGuardBeforeContactCreation(t *testing.T) {
	raw := pdContact{ID: "C1", Type: "email_contact_method", Address: "secondary@example.org"}
	for _, change := range []string{"unchanged", "no-source-rule", "disabled-by-user", "already-added"} {
		t.Run(change, func(t *testing.T) {
			f := newContactFixture(t, raw)
			f.defaultRules(t, true)
			f.p.Answer("/users/P1/notification_rules", map[string]any{"notification_rules": []any{map[string]any{"id": "R1", "type": "assignment_notification_rule", "urgency": "high", "start_delay_in_minutes": 0, "contact_method": map[string]string{"id": "C1"}}}})
			plan := f.plan(t)
			guard := itemFor(t, plan, "disable-new-alert", review.Update)
			create := itemFor(t, plan, "contact/C1", review.Create)
			if !slices.Equal(create.DependsOn, []string{guard.Key}) || len(plan.Messages) != 1 || plan.Messages[0].Code != "disable_new_alert" {
				t.Fatal("missing dependency or acceptance warning")
			}
			switch change {
			case "no-source-rule":
				f.p.Answer("/users/P1/notification_rules", map[string]any{"notification_rules": []any{}})
			case "disabled-by-user":
				f.defaultRules(t, false)
			case "already-added":
				f.target(map[string]any{"id": "existing", "method": "email", "to": raw.Address})
			}
			path := f.j.OpsPath("/v1/notification-rules/rule-create-alert")
			f.j.Answer("PATCH", path, 200, map[string]any{})
			ctx := t.Context()
			out, err := f.s.Apply(ctx, guard, nil)
			if change != "unchanged" {
				if err == nil {
					t.Fatal("New Alert changed after plan drift")
				}
				out, err = f.s.Apply(ctx, create, run.Results{guard.Key: {State: review.Failed}})
				if err != nil || !out.Declined || len(f.writes(t)) != 0 {
					t.Fatal("contact created after guard failed")
				}
				return
			}
			if err != nil || out.JSM == nil || *out.JSM != *guard.JSM {
				t.Fatalf("guard receipt: %+v, %v", out, err)
			}
			deps := run.Results{guard.Key: {State: review.Done, JSM: out.JSM}}
			if _, err := f.s.Apply(ctx, create, deps); err == nil {
				t.Fatal("created while New Alert was enabled")
			}
			f.defaultRules(t, false)
			lookup, err := f.s.Lookup(ctx, guard, nil, nil)
			if err != nil || lookup.Outcome != run.LookupFound {
				t.Fatalf("guard lookup: %+v, %v", lookup, err)
			}
			f.j.Answer("POST", f.j.OpsPath("/v1/users/contacts"), 201, map[string]any{"data": map[string]string{"id": "created"}})
			if _, err := f.s.Apply(ctx, create, deps); err != nil {
				t.Fatal(err)
			}
			writes := f.writes(t)
			if len(writes) != 2 || writes[0].Method != "PATCH" || writes[0].Path != path || writes[1].Method != "POST" || writes[1].Query.Get("addToDefaultRule") != "false" {
				t.Fatal("unsafe alert or contact write")
			}
			var fields map[string]any
			if err := json.Unmarshal(writes[0].Body, &fields); err != nil || len(fields) != 3 || fields["enabled"] != false || fields["name"] != "New Alert" || fields["actionType"] != "create-alert" {
				t.Fatal("unexpected rule update")
			}
		})
	}
}
