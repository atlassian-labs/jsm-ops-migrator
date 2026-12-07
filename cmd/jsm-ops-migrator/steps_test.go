package main

import (
	"fmt"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/users"
)

// The menu's status compares the read a plan was built from with the steps
// of this build, which it cannot build: it has no credentials. So the
// command names their formats for it, and they have to be those of the
// steps plan and apply get.
func TestTheCommandNamesTheFormatsOfItsStepsForTheMenu(t *testing.T) {
	var opts cli.Options
	wire(&opts, &commandHTTP{})
	built, err := opts.NewSteps(&cli.Env{}, credentials.Set{})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("escalations@%d,users@%d", escalations.Step{}.ReadVersion(), users.Step{}.ReadVersion())
	if got := engine.ReadFormats(built); opts.StepFormats != got || got != want {
		t.Errorf("the menu is told %q, the steps read as %q, want %q", opts.StepFormats, got, want)
	}
}

// Escalations follow the users: a target's account is one the users step
// verified, so only a plan with a provisioning policy writes escalations. The
// step comes after users, whose results it takes the accounts from, and gets
// the site's JSM plan in the form it compares it in.
func TestEscalationsAreWrittenOnlyInAPlanThatVerifiesUsers(t *testing.T) {
	for _, c := range []struct {
		provisioning string
		verified     bool
	}{
		{"", false},
		{"non-scim", true},
		{"scim", true},
	} {
		built := steps(nil, cli.Config{UserProvisioning: c.provisioning, JSMPlan: " Premium ", EscalationOwnerTeam: "team-1"})
		if len(built) != 2 {
			t.Fatalf("user_provisioning %q: %d steps, want users and escalations", c.provisioning, len(built))
		}
		if _, first := built[0].(users.Step); !first {
			t.Errorf("user_provisioning %q: the first step is %q, want users", c.provisioning, built[0].Name())
		}
		step, ok := built[1].(escalations.Step)
		if !ok || step.UsersVerified != c.verified || step.JSMPlan != "premium" || step.OwnerTeam != "team-1" {
			t.Errorf("user_provisioning %q: %+v, want verified %v, the plan premium and the owner team team-1", c.provisioning, built[1], c.verified)
		}
	}
}
