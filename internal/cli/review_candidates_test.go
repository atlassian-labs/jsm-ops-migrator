package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/users"
)

// beforeCandidates is the users step of a build from before the records of
// an ambiguous email were kept: it reads in the format before, and its plan
// says only that the email is ambiguous.
type beforeCandidates struct{ users.Step }

func (s beforeCandidates) ReadVersion() int { return s.Step.ReadVersion() - 1 }

func (s beforeCandidates) Plan(ctx context.Context, in engine.PlanInput) (engine.Planned, error) {
	p, err := s.Step.Plan(ctx, in)
	for _, it := range p.Items {
		if it.UserMapping != nil {
			it.UserMapping.Candidates = nil
		}
	}
	return p, err
}

// A review-only plan from a build that did not keep the records of an
// ambiguous email has no calls, so this build's review opens it. Such a user
// has no account to choose, and nothing in that plan will ever offer one:
// the review says that the plan did not keep the accounts, and names the
// command that plans again, with the folder --workspace gave. The user can
// still be deferred or skipped, and the other users are told what they
// were. The plan this build makes next has the candidates, and its review
// says nothing of the kind.
func TestAnAmbiguousEmailWithoutItsCandidatesIsToldToPlanAgain(t *testing.T) {
	m := newMappingSetup(t)
	step := m.steps[0].(users.Step)
	m.steps = []engine.Step{beforeCandidates{step}}
	m.plan(2)
	m.steps = []engine.Step{step}

	const conflict = "Conflicting directory records for this exact email."
	notKept := func(command string) string {
		return conflict + " This plan did not keep the accounts the email matched. Run '" + command + "' again: the new plan lists them to choose from."
	}

	// On the screen: down to the ambiguous email, Enter, which has no
	// candidates to open, then leave. What the screen is told about each
	// user is what it shows; its own tests cover what it draws.
	r := m.reviewWith(keyDown + keyDown + keyEnter + "q")
	if r.code != ExitOK || len(m.seen) != 1 || len(m.seen[0]) != 4 || !strings.Contains(r.stdout, "Left the review without saving") {
		t.Fatalf("the review of the older plan: exit %d, opened %d times, %s\n%s", r.code, len(m.seen), r.stderr, r.stdout)
	}
	us := m.seen[0]
	for _, i := range []int{2, 3} {
		u := us[i]
		if !u.NoCandidates || len(u.Candidates) != 0 || u.Acceptable || !u.NeedsReview || u.Proposed != "review_ambiguous" ||
			u.Reason != notKept("jsm-ops-migrator plan") {
			t.Errorf("user %d of the older plan: %+v", i, u)
		}
	}
	if us[0].NoCandidates || us[0].Reason != "Active exact match with JSM access on the target site." ||
		us[1].NoCandidates || strings.Contains(us[1].Reason, "did not keep") || !strings.HasPrefix(us[1].Reason, "No user in your Atlassian organization") {
		t.Errorf("the other users of the older plan: %+v\n%+v", us[0], us[1])
	}

	// With --workspace, the command to run names the folder.
	dir, err := filepath.Abs(m.dir)
	if err != nil {
		t.Fatal(err)
	}
	m.terminal, m.keys = true, []string{"q"}
	if r := m.run("plan", "review-mappings", "--workspace", m.dir); r.code != ExitOK || len(m.seen) != 2 {
		t.Fatalf("the review with --workspace: exit %d, opened %d times, %s", r.code, len(m.seen), r.stderr)
	}
	if got, want := m.seen[1][2].Reason, notKept(commandLine(dir, "plan")); got != want {
		t.Errorf("the reason with --workspace:\n got  %q\n want %q", got, want)
	}

	// Where the terminal gets lines only, the reason is read out with the
	// user, who is offered defer and skip. The three who need review are
	// each kept as they are, and the admin leaves without saving.
	m.term = "dumb"
	r = m.reviewWith("1\n\n\n\n2\n")
	for _, s := range []string{
		"User 3 of 4: ambiguous@example.com\nPagerDuty user P3, role user\nProposed: review_ambiguous\n" + notKept("jsm-ops-migrator plan") + "\n" +
			"Decision\n1. Defer: leave unresolved\n2. Skip: leave out of this plan\nEnter a number between 1 and 2 (Enter keeps 1): ",
		"User 4 of 4: unsure@example.com\nPagerDuty user P4, role user\nProposed: review_ambiguous\n" + notKept("jsm-ops-migrator plan") + "\n",
	} {
		if r.code != ExitOK || !strings.Contains(r.stdout, s) {
			t.Errorf("exit %d, the line review misses %q:\n%s", r.code, s, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "Candidate ") {
		t.Errorf("the line review names a candidate the plan does not have:\n%s", r.stdout)
	}
	m.term = ""

	// This build's plan keeps the records, so its review has them to
	// choose from and nothing to say about planning again.
	m.plan(3)
	seen := len(m.seen)
	if r := m.reviewWith(keyDown + keyDown + keyEnter + "q" + "q"); r.code != ExitOK || len(m.seen) != seen+1 {
		t.Fatalf("the review of the new plan: exit %d, %s", r.code, r.stderr)
	}
	for _, i := range []int{2, 3} {
		u := m.seen[seen][i]
		if u.NoCandidates || len(u.Candidates) != 2 || u.Reason != conflict {
			t.Errorf("user %d of the new plan: %+v", i, u)
		}
	}
}
