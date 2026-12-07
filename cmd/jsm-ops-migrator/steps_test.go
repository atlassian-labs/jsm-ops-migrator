package main

import (
	"fmt"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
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
	want := fmt.Sprintf("account_roles@0,users@%d", users.Step{}.ReadVersion())
	if got := engine.ReadFormats(built); opts.StepFormats != got || got != want {
		t.Errorf("the menu is told %q, the steps read as %q, want %q", opts.StepFormats, got, want)
	}
}
