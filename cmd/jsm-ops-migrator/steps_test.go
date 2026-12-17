package main

import (
	"fmt"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/teams"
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
	want := fmt.Sprintf("account_roles@0,schedules@10,services@0,teams@0,users@%d", users.Step{}.ReadVersion())
	if got := engine.ReadFormats(built); opts.StepFormats != got || got != want {
		t.Errorf("the menu is told %q, the steps read as %q, want %q", opts.StepFormats, got, want)
	}
}

// Teams follow the users: a plan that verifies users migrates teams too,
// unless the operator holds them back, and a plan that verifies none only
// shows them. Asked for by name without users to verify, teams are still
// asked for, so the plan can say why it cannot migrate them.
func TestTeamsAreMigratedInAPlanThatVerifiesUsers(t *testing.T) {
	for _, c := range []struct {
		provisioning, setting string
		migrate, verified     bool
	}{
		{"", "", false, false},
		{"non-scim", "", true, true},
		{"scim", "", true, true},
		{"scim", "review", false, true},
		{"", "review", false, false},
		{"scim", "migrate", true, true},
		{"", "migrate", true, false},
	} {
		built, err := steps(nil, cli.Config{UserProvisioning: c.provisioning, Teams: c.setting}, false)
		if err != nil {
			t.Fatal(err)
		}
		var step *teams.Step
		for _, s := range built {
			if ts, ok := s.(teams.Step); ok {
				step = &ts
			}
		}
		if step == nil || step.Migrate != c.migrate || step.UsersVerified != c.verified {
			t.Errorf("user_provisioning %q, teams %q: %+v, want migrate %v, verified %v", c.provisioning, c.setting, step, c.migrate, c.verified)
		}
	}
}
