package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/services"
)

// The services step is built from the settings: the site's cloudId and
// stated plan, and each of the operator's choices from its own setting. It
// comes after the teams, whose links name a service's owner team.
func TestTheServicesStepIsBuiltFromTheSettings(t *testing.T) {
	built, err := steps(nil, cli.Config{
		CloudID: "cloud-1", JSMPlan: "free",
		ServiceOwners: "S1=T1", ExcludeServices: "S2", DeferServices: "S3", CreateServices: "S4",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var step *services.Step
	for _, s := range built {
		names = append(names, s.Name())
		if ss, ok := s.(services.Step); ok {
			step = &ss
		}
	}
	if got := strings.Join(names, ","); got != "users,account_roles,teams,schedules,escalations,services,team_defaults" {
		t.Errorf("the steps are %s", got)
	}
	want := services.Choices{
		Owners:  map[string]string{"S1": "T1"},
		Exclude: map[string]bool{"S2": true}, Defer: map[string]bool{"S3": true}, Create: map[string]bool{"S4": true},
	}
	if step == nil || step.CloudID != "cloud-1" || step.JSMPlan != "free" || !reflect.DeepEqual(step.Choices, want) {
		t.Errorf("the services step is %+v, want cloud-1, free and %+v", step, want)
	}
}

// The step compares the stated plan as it is, and not every command checks
// it first, so the step gets it in the form the check reads it in.
func TestTheServicesStepGetsTheStatedPlanInTheChecksForm(t *testing.T) {
	for stated, want := range map[string]string{" Free ": "free", "PREMIUM": "premium", "   ": "", "": ""} {
		built, err := steps(nil, cli.Config{JSMPlan: stated}, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range built {
			if ss, ok := s.(services.Step); ok && ss.JSMPlan != want {
				t.Errorf("stated as %q: the step gets %q, want %q", stated, ss.JSMPlan, want)
			}
		}
	}
}

// A choice that cannot be read builds no steps: a typing mistake must not
// pass for a decision. The command ends as it does for any setting that
// fails its check, a team decision among them, so a script tells the
// mistake from a failure by the exit code.
func TestAServiceChoiceThatCannotBeReadBuildsNoSteps(t *testing.T) {
	for _, cfg := range []cli.Config{
		{ServiceOwners: "S1"},
		{ExcludeServices: "S1", DeferServices: "S1"},
		{CreateServices: "S 1"},
		{TeamDecisions: "T2"},
	} {
		built, err := steps(nil, cfg, false)
		if code, ok := messages.ExitCodeOf(err); err == nil || built != nil || !ok || code != messages.ExitValidationFailed {
			t.Errorf("%+v: got %d steps, %v, exit code %d", cfg, len(built), err, code)
		}
	}
}
