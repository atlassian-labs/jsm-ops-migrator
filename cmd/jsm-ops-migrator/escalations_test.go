package main

import (
	"net/http"
	"os"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

// configureEscalationsFake gives the fakes their escalation policies and
// escalations. Without TEST_ESCALATIONS PagerDuty has no policy and no
// service, and the site lists no global escalation. With it, PagerDuty has
// Platform on-call, which the site can hold as it is, and one policy for
// each part it cannot: a schedule target, a rule reached after more than a
// day, and a team no run migrated. The site has one team with Operations.
// The value "created" is the site after a run created Platform on-call,
// with a policy added in PagerDuty since.
func configureEscalationsFake(account *pdfake.Fake, site *jsmfake.Fake) {
	phase := os.Getenv("TEST_ESCALATIONS")
	responder := map[string]string{"id": "P2", "type": "user_reference"}
	rule := func(delay int, target any) any {
		return map[string]any{"escalation_delay_in_minutes": delay, "targets": []any{target}}
	}
	var policies, services, global []any
	if phase != "" {
		policies = []any{
			map[string]any{"id": "EP1", "name": "Platform on-call", "description": "Pages the platform responder",
				"num_loops": 2, "escalation_rules": []any{rule(5, responder), rule(10, responder)}},
			map[string]any{"id": "EP2", "name": "Database on-call", "num_loops": 0,
				"escalation_rules": []any{rule(30, map[string]string{"id": "SCHED1", "type": "schedule_reference"})}},
			map[string]any{"id": "EP3", "name": "Weekly review", "num_loops": 0,
				"escalation_rules": []any{rule(1441, responder), rule(30, responder)}},
			map[string]any{"id": "EP4", "name": "Payments on-call", "num_loops": 0,
				"teams":            []any{map[string]string{"id": "T1", "type": "team_reference"}},
				"escalation_rules": []any{rule(15, responder)}},
		}
		services = []any{map[string]any{"id": "S1", "acknowledgement_timeout": 1800,
			"escalation_policy": map[string]string{"id": "EP1", "type": "escalation_policy_reference"}}}

		site.Answer(http.MethodGet, site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]string{"teamId": "team-ops", "teamName": "Operations"}})
		site.List(http.MethodGet, site.OpsPath("/v1/teams/team-ops/escalations"), "values",
			[]any{map[string]string{"id": "esc-ops", "name": "Operations escalation"}})
		site.Answer(http.MethodPost, site.OpsPath("/v1/escalations"), http.StatusCreated, map[string]string{"id": "esc-1"})
	}
	if phase == "created" {
		policies = append(policies, map[string]any{"id": "EP5", "name": "Storage on-call", "num_loops": 0,
			"escalation_rules": []any{rule(20, responder)}})
		global = []any{map[string]string{"id": "esc-1", "name": "Platform on-call"}}
	}
	account.List("/escalation_policies", "escalation_policies", policies)
	account.List("/services", "services", services)
	site.List(http.MethodGet, site.OpsPath("/v1/escalations"), "values", global)
}
