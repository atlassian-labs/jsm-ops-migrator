package cli

import (
	"testing"
)

// A plan asked for from the review sends the policies without a PagerDuty
// team where the plan on screen sent them: to the owner team that plan was
// made with, also one that only a flag of it named, and not to the one
// config.yaml names by then. A flag of the review still decides.
func TestAPlanAgainKeepsTheEscalationOwnerTeam(t *testing.T) {
	withoutSettingsAround(t)
	t.Setenv(envPrefix+"_ESCALATION_OWNER_TEAM", "")
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--escalation-owner-team", "team-a"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	repeated(t, s)
	if got := s.env.Config.EscalationOwnerTeam; got != "team-a" {
		t.Fatalf("the plan asked for from the review was made with the owner team %q", got)
	}
	inConfig(t, s, func(c *Config) { c.EscalationOwnerTeam = "team-b" })
	repeated(t, s)
	if got := s.env.Config.EscalationOwnerTeam; got != "team-a" {
		t.Errorf("with another team in config.yaml by then, the plan was made with the owner team %q", got)
	}
	repeated(t, s, "--escalation-owner-team", "team-c")
	if got := s.env.Config.EscalationOwnerTeam; got != "team-c" {
		t.Errorf("with a flag of the review, the plan was made with the owner team %q", got)
	}
}
