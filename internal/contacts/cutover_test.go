package contacts

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

func TestReviewedHandoffAndCutover(t *testing.T) {
	for _, tier := range []string{"free", "standard"} {
		t.Run(tier, func(t *testing.T) {
			f, src, _, contactMapping := stagedRuleFixture(t)
			f.s.tier = tier
			src.Rules = append(src.Rules, rule{"H2", "C1", "oncall", 1440})
			rules := untouchedRules(t)
			f.s.initialRules = map[identity]string{f.u: "defaults"}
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
				owned := map[string]string{}
				for pd, ref := range receipts {
					slug := strings.TrimPrefix(pd.ID, f.u.source+"/")
					if slug != "restore-new-alert" && !strings.HasPrefix(slug, "retire-") {
						owned[ref.ID] = slug
					}
				}
				rows, err := f.s.planRules(f.u, src, *d, mapped, owned)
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
					if op.Change == "retire" {
						// A just-activated replacement can still look disabled on the next list.
						lagging := slices.Clone(rules)
						for i, r := range lagging {
							if _, ok := op.ActiveRules[r.ID]; ok {
								off := false
								lagging[i].Enabled = &off
							}
						}
						f.j.Fail("GET", path, jsmfake.Fault{Status: 200, Body: map[string]any{"values": lagging}})
					}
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
					if s := rules[index]; op.Change == "free-handoff" && (len(s.Steps) != 1 || !*s.Enabled || slices.Contains(s.NotificationTime, "just-before")) {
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
					if (op.Change == "fallback" || op.Change == "restore-guard") && op.Order != nil {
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
			if tier == "free" && n != 0 || tier == "standard" && n != 5 {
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

func TestCustomizedUserIsSkippedAcrossRulePlans(t *testing.T) {
	f, src, _, mapped := stagedRuleFixture(t)
	rules := untouchedRules(t)
	for i := range rules {
		if rules[i].ActionType == "acknowledged-alert" {
			rules[i].Name = "My acknowledged alert"
		}
	}
	f.j.Answer("GET", f.j.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": rules})
	dst, err := f.s.readTarget(t.Context(), f.u)
	if err != nil {
		t.Fatal(err)
	}
	for _, tier := range []string{"free", "standard"} {
		f.s.tier = tier
		contacts, err := f.s.planUser(f.u, src, *dst)
		if err != nil {
			t.Fatal(err)
		}
		itemFor(t, contacts, "rule/high/R1", review.Skip)
		itemFor(t, contacts, "rule/both/H1", review.Skip)
		for _, activate := range []bool{false, true} {
			f.s.activate = activate
			rows, err := f.s.planRules(f.u, src, *dst, mapped, nil)
			if err != nil || len(rows) != 1 || rows[0].Action != review.Skip || !strings.Contains(rows[0].Summary, "Preserve") {
				t.Fatalf("tier %s, activation %t: %+v, %v", tier, activate, rows, err)
			}
		}
	}
	// A pending plan from before this check could contain a create for this user.
	items, err := planRuleGroups(f.u, src, *dst, "standard", mapped)
	if err != nil {
		t.Fatal(err)
	}
	old := itemFor(t, run.Planned{Items: items}, "notification-rule/high", review.Create)
	if _, err := f.s.Apply(t.Context(), old, nil); err == nil || !strings.Contains(err.Error(), "customized JSM rules") || len(f.writes(t)) != 0 {
		t.Fatalf("legacy plan: %v, writes %v", err, f.writes(t))
	}
}

func TestReminderOrderBetweenPlanAndApply(t *testing.T) {
	f, src, _, mappedContact := stagedRuleFixture(t)
	f.s.initialRules = map[identity]string{f.u: "defaults"}
	rules := untouchedRules(t)
	staged := rules[slices.IndexFunc(rules, func(r opsRule) bool { return r.ActionType == "schedule-start" })]
	staged.ID, staged.Name = "owned", "Edited reminders"
	staged.Enabled = new(bool)
	staged.NotificationTime = []string{"just-before", "1-day-ago"}
	rules = append(rules, staged)
	path := f.j.OpsPath("/v1/notification-rules")
	serve := func() { f.j.Answer("GET", path, 200, map[string]any{"values": rules}) }
	serve()
	dst, err := f.s.readTarget(t.Context(), f.u)
	if err != nil {
		t.Fatal(err)
	}
	mapped := func(pd review.Ref, kind string) (review.Ref, bool) {
		if kind == notificationRuleType && pd.ID == "P1/schedule-start-H1" {
			return review.Ref{Type: kind, ID: "owned"}, true
		}
		return mappedContact(pd, kind)
	}
	plan := func(activate bool, dst *targetInventory) run.Planned {
		t.Helper()
		f.s.activate = activate
		items, err := f.s.planRules(f.u, src, *dst, mapped, map[string]string{"owned": "schedule-start-H1"})
		if err != nil {
			t.Fatal(err)
		}
		return run.Planned{Items: items}
	}
	staging := plan(false, dst)
	create := itemFor(t, staging, "notification-rule/high", review.Create)
	restage := itemFor(t, staging, "notification-rule/schedule-start-H1", review.Update)
	restageDetails := strings.Join(restage.Details, " ")
	if !strings.Contains(restageDetails, "Current reminder times: 1-day-ago, just-before.") ||
		!strings.Contains(restageDetails, "Reminder times: 15-minutes-ago.") {
		t.Fatal(restageDetails)
	}
	activate := itemFor(t, plan(true, dst), "notification-rule/schedule-start-H1", review.Update)
	f.j.Answer("POST", path, 201, map[string]string{"id": "high"})
	f.j.Answer("PATCH", path+"/owned", 200, map[string]any{})
	legacy, err := f.s.readRuleTarget(t.Context(), f.u, false)
	if err != nil {
		t.Fatal(err)
	}
	old := itemFor(t, plan(true, legacy), "notification-rule/schedule-start-H1", review.Update)
	if strings.Contains(string(old.Payload), "sorted_reminders") {
		t.Fatal("expected a plan in the previous fingerprint format")
	}
	if _, err := f.s.Apply(t.Context(), old, nil); err != nil {
		t.Fatalf("previously reviewed reminders with their original order: %v", err)
	}
	slices.Reverse(staged.NotificationTime)
	serve()
	for _, it := range []review.Item{create, activate} {
		if _, err := f.s.Apply(t.Context(), it, nil); err != nil {
			t.Fatalf("reordered reminders blocked %s: %v", it.Key, err)
		}
	}
	staged.NotificationTime[0] = "1-hour-ago"
	serve()
	for _, it := range []review.Item{create, activate} {
		if _, err := f.s.Apply(t.Context(), it, nil); err == nil {
			t.Fatalf("changed reminders allowed %s", it.Key)
		}
	}
	if n := len(f.writes(t)); n != 3 {
		t.Fatalf("got %d writes, want 3", n)
	}
}

func TestRestageAndActivateEditedRule(t *testing.T) {
	f, src, _, contacts := stagedRuleFixture(t)
	f.s.initialRules = map[identity]string{f.u: "defaults"}
	rules := untouchedRules(t)
	old := untouchedRules(t)[0]
	old.ID, old.Name = "owned", "Operator name"
	old.Criteria.Type, old.Criteria.Query = "advanced-query", "priority:P1"
	off := false
	old.Enabled = &off
	push := old.Steps[0]
	push.Contact.Method, push.Contact.To = "push", "private-device"
	old.Steps = append(old.Steps, push)
	src.Rules = []rule{{"R1", "C1", "high", 5}}
	path := f.j.OpsPath("/v1/notification-rules")
	owned := map[string]string{"owned": "high"}
	mapped := func(pd review.Ref, kind string) (review.Ref, bool) {
		if pd.ID == "P1/high" && kind == notificationRuleType {
			return review.Ref{Type: kind, ID: "owned"}, true
		}
		return contacts(pd, kind)
	}
	plan := func(rules []opsRule) run.Planned {
		t.Helper()
		f.j.Answer("GET", path, 200, map[string]any{"values": rules})
		dst, err := f.s.readTarget(t.Context(), f.u)
		if err != nil {
			t.Fatal(err)
		}
		items, err := f.s.planRules(f.u, src, *dst, mapped, owned)
		if err != nil {
			t.Fatal(err)
		}
		return run.Planned{Items: items}
	}
	missing := itemFor(t, plan(rules), "notification-rule/high", review.Create)
	if !strings.Contains(missing.Summary, "Re-create") {
		t.Fatal(missing.Summary)
	}
	rules = append(rules, old)
	restage := itemFor(t, plan(rules), "notification-rule/high", review.Update)
	details := strings.Join(restage.Details, " ")
	for _, detail := range []string{"Current steps: email primary after 0 min", "Retimed email primary from 0 min to 5 min.", "Removed JSM push contact after 0 min.", "Proposed steps: email primary after 5 min."} {
		if !strings.Contains(details, detail) {
			t.Fatalf("restaging preview omits %q: %s", detail, details)
		}
	}
	if strings.Contains(details, push.Contact.To) || strings.Contains(details, old.Steps[0].Contact.To) || strings.Contains(details, "High urgency") {
		t.Fatal("restaging preview exposed a contact destination")
	}
	f.j.Answer("PATCH", path+"/owned", 200, map[string]any{})
	if _, err := f.s.Apply(t.Context(), restage, nil); err != nil {
		t.Fatal(err)
	}
	writes := f.writes(t)
	var patch map[string]any
	if len(writes) != 1 || json.Unmarshal(writes[0].Body, &patch) != nil || patch["name"] != old.Name || patch["enabled"] != false || patch["criteria"] != nil || patch["order"] != nil {
		t.Fatalf("restage: %v", patch)
	}
	staged := &rules[len(rules)-1]
	if err := json.Unmarshal(writes[0].Body, staged); err != nil {
		t.Fatal(err)
	}
	itemFor(t, plan(rules), "notification-rule/high", review.Skip)
	if found, err := f.s.Lookup(t.Context(), restage, nil, nil); err != nil || found.Outcome != run.LookupFound {
		t.Fatalf("restaged receipt: %+v %v", found, err)
	}

	// Operator adds their mobile contact after staging.
	f.target(map[string]any{"id": "device", "method": "push", "to": "fixture-device", "status": map[string]bool{"enabled": true}})
	extra := staged.Steps[0]
	extra.Contact.Method, extra.Contact.To = "push", "fixture-device"
	staged.Steps = append(staged.Steps, extra)
	f.s.activate = true
	activate := itemFor(t, plan(rules), "notification-rule/high", review.Update)
	if !strings.Contains(activate.Summary, "JSM push contact after 5 min") || strings.Contains(activate.Summary, "device") {
		t.Fatal(activate.Summary)
	}
	if _, err := f.s.Apply(t.Context(), activate, nil); err != nil {
		t.Fatal(err)
	}
	writes = f.writes(t)
	patch = nil
	if len(writes) != 2 || json.Unmarshal(writes[1].Body, &patch) != nil || len(patch) != 3 || patch["name"] != old.Name || patch["enabled"] != true {
		t.Fatalf("activation: %v", patch)
	}
	src.Rules = []rule{{"H1", "C1", "both", 20}}
	f.s.activate = false
	remaining := plan(rules)
	itemFor(t, remaining, "notification-rule/high", review.Manual)
	itemFor(t, remaining, "notification-rule/schedule-start-H1", review.Create)
}

func TestRestageDiffMatchesRepeatedContactsAndProtectsLegacyDeviceIDs(t *testing.T) {
	old := ruleView{AllStepsEnabled: true, Steps: []deliveryStep{
		{Target: "primary", Minutes: 2}, {Target: "primary", Minutes: 5}, {Target: "legacy-private-device", Minutes: 3},
	}}
	proposed := []ruleStep{
		{Target: "primary", Contact: "CE", Method: "email", Minutes: 5},
		{Target: "primary", Contact: "CE", Method: "email", Minutes: 9},
		{Target: "mobile", Contact: "CS", Method: "sms", Minutes: 10},
	}
	want := []string{"Retimed email primary from 2 min to 9 min.", "Added SMS mobile after 10 min.", "Removed JSM contact after 3 min."}
	if got := old.stepChanges(proposed, targetInventory{}); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestRestageReportsOrderOnlyChange(t *testing.T) {
	old := ruleView{Event: "create-alert", AllStepsEnabled: true, Steps: []deliveryStep{
		{Target: "mobile", Minutes: 5}, {Target: "primary", Minutes: 5}, {Target: "primary", Minutes: 5},
	}}
	op := ruleWrite{Event: old.Event, Steps: []ruleStep{
		{Target: "primary", Minutes: 5}, {Target: "primary", Minutes: 5}, {Target: "mobile", Minutes: 5},
	}}
	if op.matchesDelivery(old) {
		t.Fatal("restaging skipped a change in delivery order")
	}
	if got := old.stepChanges(op.Steps, targetInventory{}); !slices.Equal(got, []string{"Reorder the existing delivery steps to match the proposed sequence."}) {
		t.Fatalf("order-only changes: %v", got)
	}
	old.Steps[0], old.Steps[2] = old.Steps[2], old.Steps[0]
	if got := old.stepChanges(op.Steps, targetInventory{}); !op.matchesDelivery(old) || len(got) != 0 {
		t.Fatalf("identical sequence with repeated steps: %v", got)
	}
}

func TestFreeHandoffRecipientsInPreviewAndActivation(t *testing.T) {
	f, src, _, emailMapping := stagedRuleFixture(t)
	f.j.Answer("GET", f.j.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": untouchedRules(t)})
	dst, err := f.s.readTarget(t.Context(), f.u)
	if err != nil {
		t.Fatal(err)
	}
	f.s.tier = "free"
	f.s.initialRules = map[identity]string{f.u: "defaults"}
	on := true
	src.Contacts = append(src.Contacts, contact{ID: "CS", Method: "sms", Match: "verified-sms"})
	dst.Existing["sms"] = []existingContact{{ID: "mobile", Match: "verified-sms", Enabled: &on}}
	mapped := func(pd review.Ref, kind string) (review.Ref, bool) {
		if pd == (review.Ref{Type: "contact", ID: "CS"}) && kind == "contact" {
			return review.Ref{Type: kind, ID: "mobile"}, true
		}
		return emailMapping(pd, kind)
	}
	src.Rules = []rule{{"A", "C1", "both", 60}, {"B", "CS", "oncall", 20}, {"C", "CS", "oncall", 15}, {"D", "C1", "offcall", 0}}
	for _, activate := range []bool{false, true} {
		f.s.activate = activate
		rows, err := f.s.planRules(f.u, src, *dst, mapped, nil)
		if err != nil {
			t.Fatal(err)
		}
		action := review.Manual
		if activate {
			action = review.Update
		}
		plan := run.Planned{Items: rows}
		start := itemFor(t, plan, "notification-rule/schedule-start", action)
		end := itemFor(t, plan, "notification-rule/schedule-end", action)
		if !slices.Equal(start.Details, []string{"1 hour before shift start — email primary, SMS mobile", "15 minutes before shift start — email primary, SMS mobile"}) ||
			!slices.Equal(end.Details, []string{"1 hour before shift end — email primary", "Just before shift end — email primary"}) ||
			!strings.Contains(start.Summary, "rounded from 20 minutes to 15") {
			t.Fatalf("activate %t: start %+v, end %+v", activate, start, end)
		}
	}
}

func TestEventSpecificCutoverAndGuardRecovery(t *testing.T) {
	f, src, _, mapped := stagedRuleFixture(t)
	f.s.initialRules = map[identity]string{f.u: "defaults"}
	defaults := untouchedRules(t)
	for i, r := range defaults {
		if r.ActionType == "create-alert" {
			off := false
			defaults[i].Enabled = &off
			defaults[i].Steps = append(defaults[i].Steps, r.Steps[0])
		}
		if r.ActionType == "schedule-end" {
			defaults[i].Name = "Operator schedule end"
		}
	}
	path := f.j.OpsPath("/v1/notification-rules")
	f.j.Answer("GET", path, 200, map[string]any{"values": defaults})
	dst, err := f.s.readTarget(t.Context(), f.u)
	if err != nil {
		t.Fatal(err)
	}
	dst.recognizeGuard("rule-create-alert")
	f.s.tier = "free"
	for _, activate := range []bool{false, true} {
		f.s.activate = activate
		rows, err := f.s.planRules(f.u, src, *dst, mapped, nil)
		if err != nil {
			t.Fatal(err)
		}
		plan := run.Planned{Items: rows}
		itemFor(t, plan, "notification-rule/schedule-end", review.Manual)
		if !activate {
			itemFor(t, plan, "notification-rule/schedule-start", review.Manual)
			itemFor(t, plan, "notification-rule/check-fallback", review.Manual)
			for _, r := range rows {
				if r.Action.Calls() {
					t.Fatal("Free staging write", r.Key)
				}
			}
		} else {
			start := itemFor(t, plan, "notification-rule/schedule-start", review.Update)
			restore := itemFor(t, plan, "notification-rule/restore-new-alert", review.Update)
			if len(restore.DependsOn) != 0 {
				t.Fatal("unrelated handoff blocks restoring New Alert", restore.DependsOn)
			}
			var op ruleWrite
			if json.Unmarshal(restore.Payload, &op) != nil || op.Change != "restore-guard" || op.Order != nil {
				t.Fatalf("restore %+v", op)
			}
			var old ruleWrite
			if err := json.Unmarshal(start.Payload, &old); err != nil {
				t.Fatal(err)
			}
			old.Change = "stage-handoff"
			legacy := start
			legacy.Payload, err = json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.Apply(t.Context(), legacy, nil); err == nil || len(f.writes(t)) != 0 {
				t.Fatal("old pending plan disabled a live Free default")
			}
			for _, it := range []review.Item{start, restore} {
				f.j.Answer("PATCH", path+"/"+it.JSM.ID, 200, map[string]any{})
			}
			deps := run.Results{}
			for _, it := range rows {
				if !it.Action.Calls() {
					continue
				}
				got, err := f.s.Apply(t.Context(), it, deps)
				if err != nil || got.JSM == nil {
					t.Fatalf("apply %s: %+v %v", it.Key, got, err)
				}
				deps[it.Key] = run.Result{State: review.Done, JSM: got.JSM}
			}
			writes := f.writes(t)
			if len(writes) != 2 {
				t.Fatalf("writes %d", len(writes))
			}
			for _, w := range writes {
				var body map[string]any
				if json.Unmarshal(w.Body, &body) != nil || body["enabled"] != true || body["criteria"] != nil || body["order"] != nil {
					t.Fatalf("unexpected PATCH %s", w.Body)
				}
			}
		}
	}
}
