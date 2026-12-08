package main

import (
	"encoding/json"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

// migratedService is a PagerDuty service the services step lists.
type migratedService map[string]any

// serviceARI is the ID the fake site gives a service of this name, so the
// site of a later command can list what an earlier apply created.
func serviceARI(name string) string {
	return "ari:cloud:graph::service/cloud-1/" + strings.ToLower(strings.ReplaceAll(name, " ", "-"))
}

// opsTeamARI is the ID the fake site gives the Opsgenie team of a JSM team,
// and opsTeamLink the link it lists the team with, which is where the
// services step finds the JSM team's ID.
func opsTeamARI(jsmTeam string) string  { return "ari:cloud:opsgenie:cloud-1:team/ops-" + jsmTeam }
func opsTeamLink(jsmTeam string) string { return "jira/ops/teams/" + jsmTeam }

// The settings of the fake for services. Each CLI invocation starts a new
// process, so the environment says what this one finds.
const (
	// servicesEnv turns the PagerDuty fixtures on when it is not empty.
	servicesEnv = "TEST_SERVICES"
	// servicesExtraEnv adds fixtures to the five every script gets, by
	// name, separated by commas: "owned" is a service of the team the
	// teams fixtures migrate, and "phone" two services whose texts hold a
	// phone number in national format.
	servicesExtraEnv = "TEST_SERVICES_EXTRA"
	// servicesSiteEnv names a file that keeps the site's services between
	// two processes, so a plan finds what an apply before it created,
	// gave an owner or deleted.
	servicesSiteEnv = "TEST_SERVICES_SITE"
	// servicesFaultEnv makes the site fail one kind of call: "lose-create"
	// makes the service and loses the answer, "refuse-owner" refuses the
	// owner, and "not-in-plan" answers every read that the site's plan
	// does not include it.
	servicesFaultEnv = "TEST_SERVICES_FAULT"
)

// siteService is one service of the fake site. Owner is the ARI of the
// Opsgenie team that owns it, or empty.
type siteService struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Owner string `json:"owner,omitempty"`
}

// siteServices are the fake site's services, kept in a file when the
// script names one.
type siteServices struct {
	path     string
	Services []siteService `json:"services"`
}

func loadSiteServices(seed []siteService) *siteServices {
	s := &siteServices{path: os.Getenv(servicesSiteEnv), Services: seed}
	if s.path == "" {
		return s
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		// The first process of a script: the file starts as the seed.
		s.save()
		return s
	}
	s.Services = nil
	if err := json.Unmarshal(data, s); err != nil {
		panic(err)
	}
	return s
}

func (s *siteServices) save() {
	if s.path == "" {
		return
	}
	data, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(s.path, data, 0600); err != nil {
		panic(err)
	}
}

func (s *siteServices) find(id any) int {
	return slices.IndexFunc(s.Services, func(e siteService) bool { return e.ID == id })
}

// listed is a service as the API gives it, with its owner's link.
func listed(e siteService, teams map[string]string) map[string]any {
	out := map[string]any{"id": e.ID, "name": e.Name, "opsgenieTeamRelationship": nil}
	if e.Owner != "" {
		out["opsgenieTeamRelationship"] = map[string]any{"opsgenieTeam": map[string]any{"id": e.Owner, "url": teams[e.Owner]}}
	}
	return out
}

func refusedMutation(reason string) jsmfake.GraphQLAnswer {
	return jsmfake.GraphQLAnswer{Data: map[string]any{"success": false, "errors": []any{
		map[string]any{"message": reason, "extensions": map[string]any{"statusCode": 400}}}}}
}

// configureServicesFake serves the services of both sides: PagerDuty's
// fixtures when servicesEnv is set, and a site that takes the step's six
// operations and keeps what they change.
//
// The contact preview lists PagerDuty's services too, for their urgency
// rules. Its fixtures are no services to migrate, and only the services step
// asks for each service's teams, which tells the two requests apart.
func configureServicesFake(account *pdfake.Fake, site *jsmfake.Fake, forPreview []any) {
	var seed []siteService
	fixtures := forPreview
	extra := strings.Split(os.Getenv(servicesExtraEnv), ",")
	if os.Getenv(servicesEnv) != "" {
		// The account defines one custom field, which one service has a
		// value for.
		account.Answer("/services/custom_fields", map[string]any{"fields": []any{map[string]string{"id": "PF1", "name": "environment"}}})
		for _, id := range []string{"PSVC1", "PSVC2", "PSVC3", "PSVC4", "PSVC5", "PSVC6", "PSVC7", "PSVC8"} {
			var values []any
			if id == "PSVC1" {
				values = []any{map[string]any{"id": "PF1", "name": "environment", "display_name": "Runtime Environment", "value": "production"}}
			}
			account.Answer("/services/"+id+"/custom_fields/values", map[string]any{"custom_fields": values})
		}
		high := map[string]string{"type": "constant", "urgency": "high"}
		payments, platform := map[string]string{"id": "PT1", "summary": "Payments"}, map[string]string{"id": "PT2", "summary": "Platform"}
		fixtures = append(fixtures,
			migratedService{"id": "PSVC1", "name": "Checkout API", "description": "Takes the payments.", "status": "active",
				"incident_urgency_rule": high, "integrations": []any{map[string]string{"id": "PI1"}}},
			migratedService{"id": "PSVC2", "name": "Search", "status": "disabled", "incident_urgency_rule": high},
			migratedService{"id": "PSVC3", "name": "Billing", "status": "active", "incident_urgency_rule": high, "teams": []any{payments}},
			migratedService{"id": "PSVC4", "name": "Reports", "status": "active", "incident_urgency_rule": high},
			migratedService{"id": "PSVC5", "name": "Mail", "status": "active", "incident_urgency_rule": high, "teams": []any{payments, platform}},
		)
		if slices.Contains(extra, "owned") {
			// T1 is the team the teams fixtures create and turn Operations
			// on for (teams_test.go).
			fixtures = append(fixtures, migratedService{"id": "PSVC6", "name": "Gateway", "status": "active", "incident_urgency_rule": high,
				"teams": []any{map[string]string{"id": "T1", "summary": "Platform"}}})
		}
		if slices.Contains(extra, "phone") {
			// A number of the range North America keeps for fiction, in
			// national format: with no country code before it.
			number := "(415) 555-0142"
			fixtures = append(fixtures,
				migratedService{"id": "PSVC7", "name": "Pager", "description": "Call " + number + " when it is down.", "status": "active", "incident_urgency_rule": high},
				migratedService{"id": "PSVC8", "name": "Hotline " + number, "status": "active", "incident_urgency_rule": high},
			)
		}
		seed = []siteService{{ID: serviceARI("reports"), Name: "reports"}}
	}
	account.List("/services", "services", fixtures, pdfake.Filter(func(q url.Values, item any) bool {
		_, migrated := item.(migratedService)
		return migrated == q.Has("include[]")
	}))

	state := loadSiteServices(seed)
	fault := os.Getenv(servicesFaultEnv)
	// The Opsgenie teams are the teams Operations is on for, as the fake of
	// JSM Operations lists them (teams_test.go): two APIs of one site must
	// not disagree about that.
	var opsTeams []any
	links := map[string]string{}
	if os.Getenv("TEST_TEAMS") == "created" {
		opsTeams = []any{map[string]any{"id": opsTeamARI("uuid-platform"), "url": opsTeamLink("uuid-platform")}}
		links[opsTeamARI("uuid-platform")] = opsTeamLink("uuid-platform")
	}
	notInPlan := jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("The site's plan does not include this product.", 402, "PaymentRequired")}}
	otherSite := jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("The cloudId is not this site's.", 404, "NotFound")}}
	input := func(r jsmfake.GraphQLRequest) map[string]any {
		in, _ := r.Variables["input"].(map[string]any)
		return in
	}

	site.GraphQL("devOpsServices", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		switch {
		case r.Variables["cloudId"] != "cloud-1":
			return otherSite
		case fault == "not-in-plan":
			return notInPlan
		}
		var found []any
		filter, _ := r.Variables["filter"].(map[string]any)
		for _, svc := range state.Services {
			if filter == nil || strings.Contains(strings.ToLower(svc.Name), strings.ToLower(filter["nameContains"].(string))) {
				found = append(found, listed(svc, links))
			}
		}
		return jsmfake.GraphQLAnswer{Data: site.Connection(r, found)}
	})
	site.GraphQL("opsgenie", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		switch {
		case r.Variables["cloudId"] != "cloud-1":
			return otherSite
		case fault == "not-in-plan":
			return notInPlan
		}
		return jsmfake.GraphQLAnswer{Data: map[string]any{"allOpsgenieTeams": site.Connection(r, opsTeams)}}
	})
	site.GraphQL("devOpsService", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		if i := state.find(r.Variables["id"]); i >= 0 {
			return jsmfake.GraphQLAnswer{Data: listed(state.Services[i], links)}
		}
		return jsmfake.GraphQLAnswer{}
	})
	site.GraphQL("createDevOpsService", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		in := input(r)
		name, _ := in["name"].(string)
		tier, _ := in["serviceTier"].(map[string]any)
		kind, _ := in["serviceType"].(map[string]any)
		switch {
		case in["cloudId"] != "cloud-1":
			return refusedMutation("The cloudId is not this site's.")
		case name == "" || tier["level"] != float64(3) || kind["key"] != "SOFTWARE_SERVICES":
			return refusedMutation("The service needs a name, a tier and a type.")
		}
		// A second service of one name gets an ID of its own.
		id := serviceARI(name)
		for n := 2; state.find(id) >= 0; n++ {
			id = serviceARI(name) + "-" + string(rune('0'+n))
		}
		state.Services = append(state.Services, siteService{ID: id, Name: name})
		state.save()
		if fault == "lose-create" {
			return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("The service behind the gateway did not answer in time.", 504, "UpstreamTimeout")}}
		}
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "errors": nil, "service": map[string]string{"id": id}}}
	})
	site.GraphQL("createDevOpsServiceAndOpsgenieTeamRelationship", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		in := input(r)
		i := state.find(in["serviceId"])
		team, _ := in["opsgenieTeamId"].(string)
		switch {
		case in["cloudId"] != "cloud-1":
			return refusedMutation("The cloudId is not this site's.")
		case fault == "refuse-owner":
			return refusedMutation("The team cannot own a service.")
		case i < 0:
			return refusedMutation("The service does not exist.")
		case links[team] == "":
			return refusedMutation("The Opsgenie team does not exist.")
		case state.Services[i].Owner != "":
			return refusedMutation("A service can be related to no more than one Opsgenie team.")
		}
		state.Services[i].Owner = team
		state.save()
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "errors": nil}}
	})
	site.GraphQL("deleteDevOpsService", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		i := state.find(input(r)["id"])
		if i < 0 {
			return refusedMutation("The service does not exist.")
		}
		state.Services = slices.Delete(state.Services, i, i+1)
		state.save()
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "errors": nil}}
	})
}
