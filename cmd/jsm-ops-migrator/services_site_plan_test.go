package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/services"
)

// The refusal of a site that answered that its plan has no services, as
// the operator reads it.
var answeredNoServices = []string{
	"Services API", "the site answered that its plan has no services, so a plan cannot place them",
	"It has calls for services, and the site answered that its plan has no services",
	"Apply it once the site has services again",
	"If the site is on JSM Free, a plan made with --jsm-plan free lists each service to create by hand",
}

// The services step is told what apply's pre-flight check learned from the
// site about its plan, which no other command hands on. That is no setting,
// so it reaches the step from the command's environment, beside the
// settings.
func TestTheServicesStepIsToldTheSitesAnswerAboutItsPlan(t *testing.T) {
	var opts cli.Options
	wire(&opts, &commandHTTP{})
	for _, answered := range []bool{false, true} {
		built, err := opts.NewSteps(&cli.Env{ServicesNotInPlan: answered}, credentials.Set{})
		if err != nil {
			t.Fatal(err)
		}
		var step *services.Step
		for _, s := range built {
			if ss, ok := s.(services.Step); ok {
				step = &ss
			}
		}
		if step == nil || step.NotInPlan != answered {
			t.Errorf("the site answered %v: the services step is %+v", answered, step)
		}
	}
}

// The site of these tests that says its plan has no services says so to
// every call for services, the writes too: a resume sends them, and a site
// that took one would show a run that no such site could have. A run reaches
// only some of the six operations there: an owner the site refuses is
// followed by a read of the service, which fails before the delete is sent.
// So each operation is asked here by itself, with what it would take from a
// site that has services.
func TestTheSiteWithoutServicesSaysSoToEveryCallForThem(t *testing.T) {
	c := newCommands(t, map[string]string{servicesEnv: "1", servicesFaultEnv: "not-in-plan"})
	cfg := healthyAPIs()
	cfg.Credentials = credentials.Set{}.
		With(credentials.AtlassianEmail, "operator@example.com").
		With(credentials.AtlassianToken, "atl-canary-0123456789")
	h, err := httpx.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	site := graphql.New(h, "acme.atlassian.net")
	// The service the site starts with, which a delete would remove.
	theirs := serviceARI("reports")
	input := func(fields map[string]any) map[string]any { return map[string]any{"input": fields} }
	for _, op := range []struct {
		document  string
		variables map[string]any
	}{
		{`query Services($cloudId: String!) { devOpsServices(cloudId: $cloudId) { edges { node { id } } } }`,
			map[string]any{"cloudId": "cloud-1"}},
		{`query OpsgenieTeams($cloudId: ID!) { opsgenie { allOpsgenieTeams(cloudId: $cloudId) { edges { node { id } } } } }`,
			map[string]any{"cloudId": "cloud-1"}},
		{`query Service($id: ID!) { devOpsService(id: $id) { id } }`,
			map[string]any{"id": theirs}},
		{`mutation CreateService($input: CreateDevOpsServiceInput!) { createDevOpsService(input: $input) { success } }`,
			input(map[string]any{
				"cloudId": "cloud-1", "name": "Ledger",
				"serviceTier": map[string]any{"level": 3}, "serviceType": map[string]any{"key": "SOFTWARE_SERVICES"},
			})},
		{`mutation SetServiceOwner($input: CreateDevOpsServiceAndOpsgenieTeamRelationshipInput!) { createDevOpsServiceAndOpsgenieTeamRelationship(input: $input) { success } }`,
			input(map[string]any{"cloudId": "cloud-1", "serviceId": theirs, "opsgenieTeamId": opsTeamARI("uuid-platform")})},
		{`mutation DeleteService($input: DeleteDevOpsServiceInput!) { deleteDevOpsService(input: $input) { success } }`,
			input(map[string]any{"id": theirs})},
	} {
		name, _, _ := strings.Cut(strings.Fields(op.document)[1], "(")
		if strings.HasPrefix(op.document, "mutation") {
			_, err = site.Mutate(context.Background(), op.document, op.variables, nil)
		} else {
			err = site.Query(context.Background(), op.document, op.variables, nil)
		}
		if !errors.Is(err, httperr.ErrNotInPlan) {
			t.Errorf("%s: the site answered %v, want that its plan has no services", name, err)
		}
	}
	// No write took effect: the site holds what it started with.
	data, err := os.ReadFile(filepath.Join(c.home, "site.json"))
	if want := `{"services":[{"id":"` + theirs + `","name":"reports"}]}`; err != nil || string(data) != want {
		t.Errorf("the site after the calls: %s, %v, want %s", data, err, want)
	}
}

// A script cannot tell one exit code from another, so this says which one
// the refusal ends with: the one of a plan that does not fit the command,
// as for a site stated as JSM Free. Nothing is written before it, and the
// same plan is applied once the site has services again.
func TestApplyEndsBeforeTheRunOnASiteThatAnsweredThatItHasNoServices(t *testing.T) {
	c := newCommands(t, map[string]string{
		"JSM_OPS_MIGRATOR_JSM_PLAN": "premium", "JSM_OPS_MIGRATOR_DEFER_SERVICES": "PSVC5", servicesEnv: "1",
	})
	c.ok("login", "--site", "acme", "--org-id", "org-1")
	c.ok("plan")
	c.approve("v1")

	t.Setenv(servicesFaultEnv, "not-in-plan")
	code, out := c.run("apply", "--version", "1")
	want(t, "apply", out, answeredNoServices...)
	if code != messages.ExitValidationFailed {
		t.Errorf("apply: exit code %d, want %d\n%s", code, messages.ExitValidationFailed, out)
	}
	if _, err := os.Stat(c.path("artifacts", "runs")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused apply left a run: %v", err)
	}
	site, err := os.ReadFile(filepath.Join(c.home, "site.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(site), "Checkout API") {
		t.Errorf("the refused apply created the service: %s", site)
	}

	t.Setenv(servicesFaultEnv, "")
	want(t, "apply once the site has services again", c.ok("apply", "--version", "1"), "of plan v1: 13 of 13 items done")
}

// A create whose answer was lost is not sent again, and it has no result
// either: the step still has to look it up. So the resume asks the step
// about it, and on a site stated as JSM Free it ends as it does for a call
// that was never sent. The site's own answer does not end it: the run goes
// on, the lookup fails on a site that has no services to list, and the
// create stays unknown. Once the site has services again, the resume looks
// the create up.
func TestAResumeWithALostServiceCreateOnASiteWithoutServices(t *testing.T) {
	c := newCommands(t, map[string]string{
		"JSM_OPS_MIGRATOR_JSM_PLAN": "premium", "JSM_OPS_MIGRATOR_DEFER_SERVICES": "PSVC5", servicesEnv: "1",
	})
	c.ok("login", "--site", "acme", "--org-id", "org-1")
	c.ok("plan")
	c.approve("v1")
	t.Setenv(servicesFaultEnv, "lose-create")
	code, out := c.run("apply", "--version", "1")
	want(t, "apply", out, "services/PSVC1/outcome_unknown")
	if code != messages.ExitPartial {
		t.Fatalf("apply: exit code %d, want %d\n%s", code, messages.ExitPartial, out)
	}

	t.Setenv(servicesFaultEnv, "")
	code, out = c.run("resume", "--jsm-plan", "free")
	want(t, "resume, stated as free", out,
		"It has calls for services, and the site's plan is stated as JSM Free now, which has no services",
		"State the plan the site has with --jsm-plan")
	if code != messages.ExitValidationFailed {
		t.Errorf("resume, stated as free: exit code %d, want %d\n%s", code, messages.ExitValidationFailed, out)
	}
	if strings.Contains(out, "Resuming run") {
		t.Errorf("resume, stated as free: the run went on:\n%s", out)
	}

	t.Setenv(servicesFaultEnv, "not-in-plan")
	code, out = c.run("resume")
	want(t, "resume on a site that answered", out,
		"Services API", "the site answered that its plan has no services, so a plan cannot place them",
		"Resuming run", "services/PSVC1/outcome_unknown", "The lookup failed")
	if code != messages.ExitPartial {
		t.Errorf("resume on a site that answered: exit code %d, want %d\n%s", code, messages.ExitPartial, out)
	}
	if strings.Contains(out, "It has calls for services") {
		t.Errorf("resume on a site that answered: the run was refused:\n%s", out)
	}

	t.Setenv(servicesFaultEnv, "")
	code, out = c.run("resume")
	want(t, "resume once the site has services again", out, "Resuming run", "services/PSVC1/outcome_unknown",
		`The site has a JSM service ("ari:cloud:graph::service/cloud-1/checkout-api") of this name`)
	if code != messages.ExitPartial {
		t.Errorf("resume once the site has services again: exit code %d, want %d\n%s", code, messages.ExitPartial, out)
	}
}
