package main

import (
	"fmt"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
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
	want := fmt.Sprintf("account_roles@0,escalations@%d,schedules@24,services@0,team_defaults@0,teams@0,users@%d", escalations.Step{}.ReadVersion(), users.Step{}.ReadVersion())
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
		built, err := steps(nil, cli.Config{UserProvisioning: c.provisioning, JSMPlan: " Premium ", EscalationOwnerTeam: "team-1"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, first := built[0].(users.Step); !first {
			t.Errorf("user_provisioning %q: the first step is %q, want users", c.provisioning, built[0].Name())
		}
		step, ok := escalationsOf(built)
		if !ok || step.UsersVerified != c.verified || step.JSMPlan != "premium" || step.OwnerTeam != "team-1" {
			t.Errorf("user_provisioning %q: %+v, want verified %v, the plan premium and the owner team team-1", c.provisioning, step, c.verified)
		}
	}
}

// escalationsOf finds the escalations step wherever the order of the steps
// puts it, so a step added before it does not change what these tests ask.
func escalationsOf(built []engine.Step) (escalations.Step, bool) {
	for _, s := range built {
		if step, ok := s.(escalations.Step); ok {
			return step, true
		}
	}
	return escalations.Step{}, false
}

// A policy goes to the team the plan gives its PagerDuty team, so the
// escalations step asks the teams step. In a plan that verifies users it asks
// the teams step of that plan. A plan that verifies none shows each
// escalation as a plan that verifies them would make it, so there it asks the
// teams step as it plans in such a plan: teams are migrated, unless the
// operator holds them back.
func TestEscalationsFollowTheTeamsOfAPlanThatVerifiesUsers(t *testing.T) {
	for _, c := range []struct {
		provisioning, setting string
		migrate               bool
	}{
		{"", "", true},
		{"", "migrate", true},
		{"", "review", false},
		{"scim", "", true},
		{"scim", "migrate", true},
		{"scim", "review", false},
	} {
		built, err := steps(nil, cli.Config{UserProvisioning: c.provisioning, Teams: c.setting, TeamDecisions: "T1=skip"}, false)
		if err != nil {
			t.Fatal(err)
		}
		step, _ := escalationsOf(built)
		asked, ok := step.Teams.(teams.Step)
		if !ok || !asked.UsersVerified || asked.Migrate != c.migrate || len(asked.Decisions) != 1 {
			t.Errorf("user_provisioning %q, teams %q: the escalations ask %+v, want one that verifies users, with the operator's decisions and migrate %v",
				c.provisioning, c.setting, step.Teams, c.migrate)
		}
	}
}
