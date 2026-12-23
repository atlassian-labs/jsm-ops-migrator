package escalations

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

func TestVerifiedSchedulePolicy(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(
		policyOf("P1", "Mixed", 0, rule(10, schedule("S"), user("U1"), schedule("S")), rule(5, schedule("S"))),
		policyOf("P2", "Incomplete", 0, rule(5, schedule("S"), schedule("Unverified"))),
	)
	const key = "schedules/S/verify-active"
	target := review.Ref{Type: "staged_schedule", ID: "J1"}
	check := review.Item{Key: key, Action: review.Verify, JSM: &target, DependsOn: []string{"schedules/S"},
		PagerDuty: &review.Ref{Type: "schedule_timeline", ID: "S/verify-active"},
		Payload:   json.RawMessage(`{"Active":true,"Model":"v2","Name":"On call","Source":"S","Zone":"Etc/UTC","Window":{"Start":"2027-01-01T00:00:00Z","End":"2028-01-01T00:00:00Z"},"Timeline":{"Version":4,"Rotations":{"R":{}},"Until":"2028-01-01T00:00:00Z"}}`)}
	pd, jsm := w.read()
	input := run.PlanInput{PagerDuty: pd, JSM: jsm, Earlier: map[string]review.Item{key: check}}
	planned, err := w.step.Plan(t.Context(), input)
	if err != nil || len(planned.Items) != 2 || planned.Items[1].Action != review.Manual || len(planned.Items[1].DependsOn) != 0 {
		t.Fatalf("missing schedule must keep the entire policy manual: %v %+v", err, planned)
	}
	it := planned.Items[0]
	if it.Action != review.Create || !slices.Equal(it.DependsOn, []string{key, "users/U1"}) {
		t.Fatalf("missing verified schedule dependency: %+v", it)
	}
	if !strings.Contains(strings.Join(it.Details, " "), "before removing") {
		t.Fatalf("missing rollback order: %v", it.Details)
	}
	t.Run("unexpected schedule in payload", func(t *testing.T) {
		bad := it
		p, err := payloadOf(it)
		if err != nil {
			t.Fatal(err)
		}
		p.Schedules["other"] = p.Schedules["S"]
		bad.Payload, err = json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := payloadOf(bad); err == nil {
			t.Fatal("accepted a schedule outside the reviewed rules")
		}
	})
	t.Run("activation alone cannot authorize a policy", func(t *testing.T) {
		activation := check
		activation.Action = review.Update
		input.Earlier[key] = activation
		defer func() { input.Earlier[key] = check }()
		p, err := w.step.Plan(t.Context(), input)
		if err != nil || len(p.Items) != 2 || p.Items[0].Action != review.Manual || len(p.Items[0].DependsOn) != 0 {
			t.Fatalf("scheduled an escalation before activation: %v %+v", err, p)
		}
	})
	path := w.site.OpsPath("/v1/schedules/J1")
	body := map[string]any{"id": "J1", "name": "On call", "enabled": true, "timezone": "Etc/UTC", "description": "Staged by jsm-ops-migrator from PagerDuty schedule S"}
	w.site.Answer("GET", path, 200, body)
	w.site.Answer("POST", w.escalationsPath(""), 201, map[string]any{"id": "EP1"})
	deps := w.accounts()
	deps[key] = run.Result{State: review.Done, JSM: &target}
	before := len(w.site.Requests())
	out, err := w.step.Apply(t.Context(), it, deps)
	sent := w.site.Requests()[before:]
	if err != nil || out.Declined || len(sent) != 2 || sent[0].Method != "GET" || sent[0].Path != path || sent[1].Method != "POST" {
		t.Fatalf("mixed policy: %v %+v %v", err, out, sent)
	}
	var got createRequest
	if err := json.Unmarshal(sent[1].Body, &got); err != nil || len(got.Rules) != 3 || got.Rules[0].Recipient != (recipient{"user", "account-U1"}) ||
		got.Rules[1].Recipient != (recipient{"schedule", "J1"}) || got.Rules[2].Recipient != got.Rules[1].Recipient ||
		got.Rules[1].NotifyType != "default" || got.Rules[1].Delay != 0 || got.Rules[2].Delay != 10 {
		t.Fatalf("rules: %+v, %v", got, err)
	}
	w.escalations("", map[string]any{"id": "EP1", "name": "Mixed", "enabled": true, "rules": got.Rules})
	found, err := w.step.Lookup(t.Context(), it, deps, jsm)
	if err != nil || found.Outcome != run.LookupFound || found.JSM.ID != "EP1" {
		t.Fatalf("lookup: %+v %v", found, err)
	}
	got.Rules[1].Recipient.Type = "user"
	w.escalations("", map[string]any{"id": "EP1", "name": "Mixed", "enabled": true, "rules": got.Rules})
	if found, err := w.step.Lookup(t.Context(), it, deps, jsm); err != nil || found.Outcome == run.LookupFound {
		t.Fatalf("adopted a user with the schedule ID: %+v %v", found, err)
	}
	for _, fault := range []string{"declined", "wrong ID", "no receipt", "disabled", "foreign", "owner", "denied", "missing user"} {
		t.Run(fault, func(t *testing.T) {
			deps := w.accounts()
			deps[key] = run.Result{State: review.Done, JSM: &target}
			w.site.Answer("GET", path, 200, body)
			switch fault {
			case "declined":
				deps[key] = run.Result{State: review.Declined}
			case "wrong ID":
				deps[key] = run.Result{State: review.Done, JSM: &review.Ref{Type: "staged_schedule", ID: "other"}}
			case "no receipt":
				delete(deps, key)
			case "missing user":
				delete(deps, "users/U1")
			case "disabled", "foreign", "owner":
				changed := map[string]any{}
				for k, v := range body {
					changed[k] = v
				}
				switch fault {
				case "disabled":
					changed["enabled"] = false
				case "owner":
					changed["teamId"] = "JT"
				default:
					changed["description"] = "someone else"
				}
				w.site.Answer("GET", path, 200, changed)
			case "denied":
				w.site.Answer("GET", path, 403, map[string]string{"message": "denied"})
			}
			before := len(w.site.Requests())
			out, err := w.step.Apply(t.Context(), it, deps)
			if err != nil || !out.Declined {
				t.Fatalf("expected refusal, got %+v %v", out, err)
			}
			if fault == "denied" && (len(out.Messages) == 0 || !strings.Contains(out.Messages[0].Text, "could not be read")) {
				t.Fatalf("read failure reported as a mismatch: %v", out.Messages)
			}
			for _, r := range w.site.Requests()[before:] {
				if r.Method != "GET" {
					t.Fatalf("partial escalation: %+v", r)
				}
			}
		})
	}
}
