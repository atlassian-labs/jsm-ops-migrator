package cli

import (
	"strings"
	"testing"
)

// The stated JSM plan decides what a step plans whichever side is read
// again. So plan --only pagerduty hands the steps a stated plan in the form
// the check leaves it in, and refuses one that is no plan. One that is not
// stated stays so: the steps then go by what the JSM read says.
func TestPlanOnlyPagerDutyChecksAStatedJSMPlan(t *testing.T) {
	s, _ := planned(t)
	// What the steps are built with, not what the settings hold once the
	// command has ended.
	var got string
	s.onSteps = func() { got = s.env.Config.JSMPlan }
	r := s.run("plan", "--only", "pagerduty", "--jsm-plan", " Free ")
	if r.code != ExitOK || got != "free" || !strings.Contains(r.stdout, "free, as stated") {
		t.Errorf("a plan written with a capital: exit %d, the steps get %q\n%s", r.code, got, r.stdout+r.stderr)
	}
	got = "none built"
	r = s.run("plan", "--only", "pagerduty")
	if r.code != ExitOK || got != "" || strings.Contains(r.stdout, "JSM plan") {
		t.Errorf("no plan stated: exit %d, the steps get %q\n%s", r.code, got, r.stdout+r.stderr)
	}
	r = s.run("plan", "--only", "pagerduty", "--jsm-plan", "fre")
	if r.code != ExitError || !strings.Contains(r.stderr, "1 check failed: JSM plan") {
		t.Errorf("a value that is no plan: exit %d, %q", r.code, r.stderr)
	}
}
