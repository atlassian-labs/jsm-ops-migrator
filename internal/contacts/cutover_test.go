package contacts

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

func TestReviewedHandoffAndCutover(t *testing.T) {
	for _, tier := range []string{"free", "standard"} {
		t.Run(tier, func(t *testing.T) {
			f, src, _, contactMapping := stagedRuleFixture(t)
			f.s.tier = tier
			src.Rules = append(src.Rules, rule{"H2", "C1", "oncall", 1440})
			rules := untouchedRules(t)
			oldGuard := "rule-create-alert"
			receipts := map[review.Ref]review.Ref{}
			mapped := func(pd review.Ref, kind string) (review.Ref, bool) {
				if kind == "contact" {
					return contactMapping(pd, kind)
				}
				r, ok := receipts[pd]
				return r, ok && r.Type == kind
			}
			path := f.j.OpsPath("/v1/notification-rules")
			syncRules := func() { f.j.Answer("GET", path, 200, map[string]any{"values": rules}) }
			plan := func() []review.Item {
				syncRules()
				d, err := f.s.readTarget(t.Context(), f.u)
				if err != nil {
					t.Fatal(err)
				}
				if tier != "free" {
					d.recognizeGuard(oldGuard)
				}
				rows, err := f.s.planRules(f.u, src, *d, mapped)
				if err != nil {
					t.Fatal(err)
				}
				if err := (review.Plan{Version: 1, Items: rows}).Check(); err != nil {
					t.Fatal(err)
				}
				return rows
			}
			if tier != "free" {
				for i, r := range rules {
					if r.ID == oldGuard {
						off := false
						rules[i].Enabled = &off
					}
				}
			}
			execute := func(rows []review.Item) int {
				n := 0
				deps := run.Results{}
				for _, it := range rows {
					if !it.Action.Calls() {
						continue
					}
					var op ruleWrite
					if err := json.Unmarshal(it.Payload, &op); err != nil {
						t.Fatal(err)
					}
					id := op.Target
					method := "PATCH"
					url := path + "/" + id
					if it.Action == review.Create {
						id = "staged-" + op.Event + "-" + op.Steps[0].SourceRule
						method = "POST"
						url = path
					}
					f.j.Answer(method, url, 200, map[string]string{"id": id})
					out, err := f.s.Apply(t.Context(), it, deps)
					if err != nil || out.JSM == nil || out.JSM.ID != id {
						t.Fatalf("%s: %+v %v", it.Key, out, err)
					}
					writes := f.writes(t)
					body := writes[len(writes)-1].Body
					index := slices.IndexFunc(rules, func(r opsRule) bool { return r.ID == id })
					if index < 0 {
						rules = append(rules, opsRule{ID: id})
						index = len(rules) - 1
					}
					if err := json.Unmarshal(body, &rules[index]); err != nil {
						t.Fatal(err)
					}
					if s := rules[index]; op.Change == "stage-handoff" && (len(s.Steps) != 1 || *s.Enabled || slices.Contains(s.NotificationTime, "just-before")) {
						t.Fatalf("default settings leaked into Free merge: %+v", s)
					}
					if op.Change == "activate" {
						var sent map[string]any
						if err := json.Unmarshal(body, &sent); err != nil {
							t.Fatal(err)
						}
						if len(sent) != 3 || sent["enabled"] != true {
							t.Fatalf("activation replaced user settings: %s", body)
						}
					}
					syncRules()
					got, err := f.s.Lookup(t.Context(), it, deps, nil)
					want := run.LookupFound
					if op.Change == "fallback" {
						want = run.LookupNotFound
					}
					if err != nil || got.Outcome != want {
						t.Fatalf("reconcile %s: %+v %v", it.Key, got, err)
					}
					deps[it.Key] = run.Result{State: review.Done, JSM: out.JSM}
					receipts[*it.PagerDuty] = *out.JSM
					n++
				}
				return n
			}
			staged := plan()
			if tier == "free" {
				for _, it := range staged {
					if it.Action == review.Create {
						t.Fatal("Free plan included POST")
					}
				}
			}
			n := execute(staged)
			if tier == "free" && n != 2 || tier == "standard" && n != 5 {
				t.Fatalf("stage %d", n)
			}
			for _, it := range plan() {
				if it.Action.Calls() {
					t.Fatal("repeat stage wrote", it.Key)
				}
			}
			f.s.activate = true
			if tier == "standard" {
				// Operators may narrow priority criteria on the staged High rule. Activation must preserve it.
				for i, r := range rules {
					if r.Name == "High urgency" {
						rules[i].Criteria.Type = "advanced-query"
						rules[i].Criteria.Query = "priority:P1"
					}
				}
			}
			cutover := plan()
			// A destination can be disabled or disappear between plan and apply.
			f.target(map[string]any{"id": "other", "method": "email", "to": "primary@example.org"})
			for _, it := range cutover {
				if it.Action.Calls() {
					before := len(f.writes(t))
					if _, err := f.s.Apply(t.Context(), it, nil); err == nil || len(f.writes(t)) != before {
						t.Fatal("activation accepted an ambiguous contact")
					}
					break
				}
			}
			f.target()
			n = execute(cutover)
			if tier == "free" && n != 2 || tier == "standard" && n != 8 {
				t.Fatalf("cutover %d", n)
			}
			for _, it := range plan() {
				if it.Action.Calls() {
					t.Fatal("repeat cutover wrote", it.Key)
				}
			}
			for _, r := range rules {
				if tier == "standard" && r.ID == oldGuard && (!*r.Enabled || r.Order == nil || *r.Order != 2) {
					t.Fatal("missing fallback")
				}
				if tier == "free" && r.ActionType == "schedule-start" && (!*r.Enabled || !slices.Equal(r.NotificationTime, []string{"1-day-ago", "15-minutes-ago"})) {
					t.Fatal("Free start reminders", r)
				}
			}
		})
	}
}

func TestCutoverPhoneReadiness(t *testing.T) {
	r := untouchedRules(t)[0]
	r.Steps[0].Contact.Method = "sms"
	r.Steps[0].Contact.To = "fixture"
	c := opsContact{ID: "contact", Method: "sms", To: "fixture"}
	if summarizeRule(r, "", []opsContact{c}).Ready {
		t.Fatal("phone with unknown status is ready")
	}
	for _, enabled := range []bool{false, true} {
		c.Status.Enabled = &enabled
		if summarizeRule(r, "", []opsContact{c}).Ready != enabled {
			t.Fatal("phone enabled status ignored")
		}
	}
}
