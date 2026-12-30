package main

import (
	"encoding/json"
	"net/http"
	"os"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

// configureEscalationsFake gives the fakes their escalation policies and
// escalations. Without TEST_ESCALATIONS PagerDuty has no policy and no
// service, and the site has no global escalations: it answers 404 for them,
// so pre-flight reports that API as missing. With it, PagerDuty has
// Platform on-call, which the site can hold as it is, and one policy for
// each part it cannot: an unverified schedule, a rule reached after more than a
// day, and a team no run migrated. The site has one team with Operations.
// The value "created" is the site after a run created Platform on-call,
// with a policy added in PagerDuty since.
// With TEST_SCHEDULE_STATE=enabled PagerDuty also has a policy that pages
// the schedule PS1.
//
// It runs after configureTeamsFake, whose teams it adds to. With TEST_TEAMS
// the last policy's team is one the teams step creates, uuid-platform, and
// the site takes an escalation for it. With "created" for both, the site
// lists that team among those with Operations, with the escalation JSM made
// for it and the one the run created.
//
// It returns PagerDuty's services as the escalations step reads them, for
// configureServicesFake, which serves every list of services.
func configureEscalationsFake(account *pdfake.Fake, site *jsmfake.Fake) []any {
	phase, teams := os.Getenv("TEST_ESCALATIONS"), os.Getenv("TEST_TEAMS")
	if phase != "" && teams != "" {
		platformDefaults(site)
	}
	responder := map[string]string{"id": "P2", "type": "user_reference"}
	rule := func(delay int, target any) any {
		return map[string]any{"escalation_delay_in_minutes": delay, "targets": []any{target}}
	}
	var policies, services, global, enabled, platform []any
	if teams == "created" {
		enabled = []any{map[string]string{"teamId": "uuid-platform", "teamName": "Platform"}}
		platform = []any{map[string]any{"id": "esc-platform", "name": "Platform_escalation", "enabled": true}}
	}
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

		enabled = append(enabled, map[string]string{"teamId": "team-ops", "teamName": "Operations"})
		site.List(http.MethodGet, site.OpsPath("/v1/teams/team-ops/escalations"), "values",
			[]any{map[string]string{"id": "esc-ops", "name": "Operations escalation"}})
		site.Answer(http.MethodPost, site.OpsPath("/v1/escalations"), http.StatusCreated, map[string]string{"id": "esc-1"})
		site.Answer(http.MethodPost, site.OpsPath("/v1/teams/uuid-platform/escalations"), http.StatusCreated, map[string]string{"id": "esc-payments"})
	}
	if phase != "" && os.Getenv("TEST_SCHEDULE_STATE") == "enabled" {
		// A policy that pages the schedule an earlier run enabled.
		policies = append(policies, map[string]any{"id": "EP6", "name": "Primary on-call", "num_loops": 0,
			"escalation_rules": []any{rule(10, map[string]string{"id": "PS1", "type": "schedule_reference"})}})
	}
	if phase == "created" {
		policies = append(policies, map[string]any{"id": "EP5", "name": "Storage on-call", "num_loops": 0,
			"escalation_rules": []any{rule(20, responder)}})
		global = []any{map[string]string{"id": "esc-1", "name": "Platform on-call"}}
		if platform != nil {
			platform = append(platform, map[string]any{"id": "esc-payments", "name": "Payments on-call", "enabled": os.Getenv("TEST_DISABLE_POLICY") == ""})
		}
	}
	account.List("/escalation_policies", "escalation_policies", policies)
	// The teams fake lists the teams that have Operations. This one answers
	// in its place only where it adds a team to them.
	if phase != "" {
		site.List(http.MethodGet, site.OpsPath("/v1/escalations"), "values", global)
		site.Answer(http.MethodGet, site.OpsPath("/v1/teams"), http.StatusOK, enabled)
	}
	if platform != nil {
		site.List(http.MethodGet, site.OpsPath("/v1/teams/uuid-platform/escalations"), "values", platform)
	}
	return services
}

func platformDefaults(site *jsmfake.Fake) {
	base := site.OpsPath("/v1/teams/uuid-platform")
	site.List(http.MethodGet, base+"/routing-rules", "values", []any{json.RawMessage(
		`{"id":"rule-platform","isDefault":true,"order":0,"timezone":"UTC","criteria":{"type":"match-all"},"notify":{"type":"escalation","id":"esc-platform"}}`)})
	site.Answer(http.MethodGet, base+"/escalations/esc-platform", http.StatusOK, json.RawMessage(
		`{"id":"esc-platform","name":"Platform_escalation","enabled":true,"rules":[
			{"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"schedule","id":"sch-platform"}},
			{"condition":"if-not-acked","notifyType":"all","delay":10,"recipient":{"type":"team","id":"uuid-platform"}},
			{"condition":"if-not-acked","notifyType":"next","delay":5,"recipient":{"type":"schedule","id":"sch-platform"}}]}`))
	schedule := site.OpsPath("/v1/schedules/sch-platform")
	site.Answer(http.MethodGet, schedule, http.StatusOK, json.RawMessage(
		`{"id":"sch-platform","teamId":"uuid-platform","name":"Platform_schedule","timezone":"UTC","enabled":true}`))
	participant := "invited-user"
	if os.Getenv("TEST_EDIT_DEFAULTS") != "" {
		participant = "added-user"
	}
	site.List(http.MethodGet, schedule+"/rotations", "values", []any{map[string]any{
		"id": "rotation", "name": "Rotation1", "type": "weekly", "length": 1, "startDate": "2026-01-05T00:00:00Z",
		"participants": []any{map[string]string{"type": "user", "id": participant}},
	}})
	site.List(http.MethodGet, schedule+"/overrides", "values", []any{})
}
