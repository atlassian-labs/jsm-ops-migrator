package cli

import (
	"testing"

	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// The form for a new plan has no field for the account roles policy, so a
// plan made from the review repeats the policy of the plan on screen, which
// a flag of that plan alone can have set. A flag of the review comes first.
func TestAPlanMadeFromTheReviewKeepsTheAccountRolesPolicy(t *testing.T) {
	s := loggedIn(t, &teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}})
	if r := s.run("--jsm-plan", "premium", "--account-roles", "assign", "plan"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	if cfg := s.config(); cfg.AccountRoles != "" {
		t.Fatalf("config.yaml took the flag of a plan: %+v", cfg)
	}

	s.terminal = true
	shown := leavingForAPlan(s, tui.PlanOptions{})
	if r := s.run("--jsm-plan", "premium", "review"); r.code != ExitOK || len(*shown) != 2 || s.env.Config.AccountRoles != "assign" {
		t.Errorf("review: exit %d, %d reviews opened, the plan ran with %q, %s", r.code, len(*shown), s.env.Config.AccountRoles, r.stderr)
	}

	shown = leavingForAPlan(s, tui.PlanOptions{})
	if r := s.run("--jsm-plan", "premium", "--account-roles", "report", "review"); r.code != ExitOK || len(*shown) != 2 || s.env.Config.AccountRoles != "report" {
		t.Errorf("review --account-roles report: exit %d, %d reviews opened, the plan ran with %q, %s", r.code, len(*shown), s.env.Config.AccountRoles, r.stderr)
	}

	if r := s.run("--account-roles", "grant", "plan"); r.code == ExitOK {
		t.Errorf("plan --account-roles grant: exit %d", r.code)
	}
}
