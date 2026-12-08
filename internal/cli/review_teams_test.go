package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// reviewedTeams is the team step with teams the operator can choose for.
type reviewedTeams struct {
	*teamStep
	subjects []review.TeamSubject
}

func (s reviewedTeams) TeamSubjects(context.Context, engine.PlanInput) ([]review.TeamSubject, error) {
	return s.subjects, nil
}

// teamSetup is a workspace with a plan for three PagerDuty teams: one whose
// name is free, one whose name an Atlassian team has, and one an earlier
// run linked. The review screen is the real one, with the operator's keys
// scripted.
type teamSetup struct {
	*loginSetup
	keys   []string
	opened []tui.Review
}

func newTeamSetup(t *testing.T) *teamSetup {
	t.Helper()
	t.Setenv("ACCESSIBLE", "")
	// The plan that follows a save is not asked which JSM plan the site has.
	t.Setenv("JSM_OPS_MIGRATOR_JSM_PLAN", "premium")
	m := &teamSetup{loginSetup: newLoginSetup(t)}
	web := review.TeamOption{ID: "uuid-web", Name: "Web", Membership: "open to join", Operations: true}
	taken := review.TeamOption{ID: "uuid-taken", Name: "Taken", Problem: "An earlier run linked it to PagerDuty team \"PT3\"."}
	m.steps = []engine.Step{reviewedTeams{
		// The plan leaves the second team out until the operator chooses.
		teamStep: &teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}, extraWarnings: []messages.Message{
			{Class: messages.Warning, Code: review.TeamUndecided, Item: "teams/PT2", Text: "The name is taken."},
		}},
		subjects: []review.TeamSubject{
			{ID: "PT1", Name: "Platform", Members: 3, Proposed: "create", Reason: "Create the Atlassian team.", Create: true, Options: []review.TeamOption{web, taken}},
			{ID: "PT2", Name: "Database", Members: 1, Proposed: "manual", Reason: "An Atlassian team is already named \"Database\".", Create: true, NameTaken: true,
				Options: []review.TeamOption{{ID: "uuid-db", Name: "Database", Membership: "invite-only", SameName: true}, web, taken}},
			{ID: "PT3", Name: "Old", Proposed: "map", Reason: "Already linked.", Linked: "uuid-taken", LinkedName: "Taken"},
		},
	}}
	m.review = func(ctx context.Context, _ io.Reader, out io.Writer, color bool, r tui.Review) ([]tui.ReviewChoice, bool, error) {
		m.opened = append(m.opened, r)
		if len(m.keys) == 0 {
			return nil, false, errors.New("unexpected review: " + r.Title)
		}
		keys := m.keys[0]
		m.keys = m.keys[1:]
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return tui.ReviewMappings(ctx, strings.NewReader(keys), out, color, r)
	}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	if r := m.run("login", "--site", "acme", "--org-id", "org-1"); r.code != ExitOK {
		t.Fatalf("login: exit %d, %s", r.code, r.stderr)
	}
	if r := m.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	m.terminal = true
	return m
}

func (m *teamSetup) reviewWith(keys string, args ...string) result {
	m.t.Helper()
	m.keys = []string{keys}
	r := m.run(append([]string{"plan", "review-teams"}, args...)...)
	if len(m.keys) != 0 {
		m.t.Fatalf("the review did not open: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	return r
}

// The screen shows every PagerDuty team with the plan's proposal, in the
// words of a team review. The operator keeps the create of the first team,
// links the second to the Atlassian team of the same name from its list,
// and defers the third, which an earlier run linked: saving writes only the
// choices that change the plan, and a deferred team that the plan would
// write anyway is left out. The command then builds the plan that follows
// the choices, and ends with the step after it: not with the team review
// again, for a team the operator has just left undecided.
func TestReviewTeamsSavesTheChoicesAsTheSetting(t *testing.T) {
	m := newTeamSetup(t)
	r := m.reviewWith(keyDown + keyEnter + keyDown + keyEnter + keyDown + keyRight + "p" + keyEnter)
	if r.code != ExitOK {
		t.Fatalf("exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	if got := m.config().TeamDecisions; got != "PT2=uuid-db,PT3=skip" {
		t.Errorf("team_decisions is %q", got)
	}
	for _, want := range []string{
		"Saved the choices for the 3 PagerDuty teams of plan v1 in ",
		"1 linked to an existing team, 0 created beside a team of the same name, 1 left out, 1 as the plan proposes.",
		"Building a plan that follows them.",
		"Read PagerDuty: complete",
		"Plan v1 is unchanged, so no new version was written.",
		"Next: run 'jsm-ops-migrator review' to accept the 2 warnings of plan v1,",
		"then run 'jsm-ops-migrator apply'",
	} {
		if !strings.Contains(strings.Join(strings.Fields(r.stdout), " "), want) {
			t.Errorf("the result lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "plan review-teams") || strings.Contains(r.stdout, "Not saved") || strings.Contains(r.stdout, "wins over") ||
		strings.Contains(r.stdout, "to build a plan that follows them") {
		t.Errorf("the result says more than it should:\n%s", r.stdout)
	}

	opened := m.opened[0]
	if opened.Title != "Choose Atlassian teams: plan v1" || opened.Words.Noun != "team" || opened.Words.Label != "PagerDuty team" ||
		!strings.Contains(opened.Saving, "team_decisions") || len(opened.Users) != 3 {
		t.Fatalf("the review opened as %+v", opened)
	}
	free, clash, linked := opened.Users[0], opened.Users[1], opened.Users[2]
	if free.Email != "Platform" || free.Source != "PagerDuty team PT1, 3 members" || !free.Acceptable || free.AccountID != review.TeamCreate ||
		free.NeedsReview || len(free.Candidates) != 2 || free.Candidates[0].Facts != "open to join; Operations already on: its setup and team admins stay as they are. ID uuid-web" ||
		free.Candidates[1].Problem == "" {
		t.Errorf("the team with a free name: %+v", free)
	}
	if clash.Acceptable || !clash.NeedsReview || len(clash.Candidates) != 4 || clash.Candidates[0].ID != review.TeamCreate ||
		clash.Candidates[1].Facts != "same name; invite-only; Operations off. ID uuid-db" {
		t.Errorf("the team with a taken name: %+v", clash)
	}
	if !linked.Acceptable || linked.AccountID != "uuid-taken" || linked.Account != "Taken" || len(linked.Candidates) != 0 {
		t.Errorf("the linked team: %+v", linked)
	}
}

// Two PagerDuty teams sent to one Atlassian team are both left undecided,
// and said to be. Leaving the review changes nothing.
func TestReviewTeamsKeepsOneAtlassianTeamForOneTeam(t *testing.T) {
	m := newTeamSetup(t)
	r := m.reviewWith(keyEnter + keyEnter + keyDown + keyEnter + keyDown + keyDown + keyEnter + "p" + keyEnter)
	if r.code != ExitOK || m.config().TeamDecisions != "" ||
		!strings.Contains(strings.Join(strings.Fields(r.stdout), " "), `Not saved: Atlassian team "uuid-web" was chosen for PagerDuty teams PT1, PT2`) {
		t.Errorf("exit %d, team_decisions %q, %s\n%s", r.code, m.config().TeamDecisions, r.stderr, r.stdout)
	}

	r = m.reviewWith(keyRight+keyRight+"qy", "--team-decisions", "PT2=create")
	if r.code != ExitOK || m.config().TeamDecisions != "" || !strings.Contains(r.stdout, "Left the review without saving") {
		t.Errorf("leaving: exit %d, team_decisions %q, %s\n%s", r.code, m.config().TeamDecisions, r.stderr, r.stdout)
	}
	// The choices the plan would be made with are what the review opens
	// on, and a flag that sets them is said to win over what is saved.
	r = m.reviewWith("p"+keyEnter, "--team-decisions", "PT2=create")
	if got := m.opened[2].Users[1].Saved; got != (tui.ReviewChoice{}) {
		// The fake step does not take the setting, so nothing is saved yet.
		t.Errorf("opened on %+v", got)
	}
	// No plan is built then: it would follow the flag, not what was saved.
	said := strings.Join(strings.Fields(r.stdout), " ")
	if r.code != ExitOK || !strings.Contains(said, "The --team-decisions flag or JSM_OPS_MIGRATOR_TEAM_DECISIONS is set and wins over the saved choices.") ||
		!strings.Contains(said, "Run 'jsm-ops-migrator plan' to build a plan that follows them.") ||
		strings.Contains(said, "Building a plan") || strings.Contains(said, "Pre-flight checks") || strings.Contains(said, "Next:") {
		t.Errorf("with the flag: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
}

// Without a terminal the same choices go through a CSV: --export writes the
// teams, --csv reads the decisions back and saves them like the screen.
func TestReviewTeamsWithoutATerminalGoesThroughACSV(t *testing.T) {
	m := newTeamSetup(t)
	m.terminal = false
	if r := m.run("plan", "review-teams"); r.code != ExitError || !strings.Contains(r.stderr, "The review needs a terminal and text output") ||
		!strings.Contains(r.stderr, "--export") || len(m.opened) != 0 {
		t.Fatalf("without a terminal: exit %d, %s", r.code, r.stderr)
	}
	file := filepath.Join(t.TempDir(), "teams.csv")
	if r := m.run("plan", "review-teams", "--export", file); r.code != ExitOK || !strings.Contains(r.stdout, "Wrote the 3 PagerDuty teams of plan v1 to ") {
		t.Fatalf("export: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
	export, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := "pd_team_id,pd_team_name,members,proposed,same_name_atlassian_teams,decision\n" +
		"PT1,Platform,3,create,,create\nPT2,Database,1,manual,uuid-db,\nPT3,Old,0,map,,uuid-taken\n"
	if string(export) != want {
		t.Fatalf("the export:\n%s", export)
	}
	if m.config().TeamDecisions != "" {
		t.Error("an export saved choices")
	}

	edited := strings.NewReplacer("uuid-db,\n", "uuid-db,create\n", ",create,,create\n", ",create,,uuid-web\n").Replace(want)
	if err := os.WriteFile(file, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	// One JSON document: the choices are saved and no plan follows.
	r := m.run("plan", "review-teams", "--csv", file, "--output", "json")
	if r.code != ExitOK || !strings.Contains(r.stdout, `"team_decisions": "PT1=uuid-web,PT2=create"`) || m.config().TeamDecisions != "PT1=uuid-web,PT2=create" ||
		strings.Contains(r.stdout, "preflight") {
		t.Errorf("import: exit %d, team_decisions %q, %s\n%s", r.code, m.config().TeamDecisions, r.stderr, r.stdout)
	}
	// As text, the import builds the plan like the screen does.
	r = m.run("plan", "review-teams", "--csv", file)
	if r.code != ExitOK || !strings.Contains(r.stdout, "Building a plan that follows them.") || !strings.Contains(r.stdout, "Plan v1 is unchanged") {
		t.Errorf("import as text: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}

	// A file that names a team that cannot be chosen saves nothing.
	if err := os.WriteFile(file, []byte(strings.Replace(want, "uuid-db,\n", "uuid-db,uuid-taken\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	r = m.run("plan", "review-teams", "--csv", file)
	if r.code != messages.ExitValidationFailed || !strings.Contains(r.stderr, `Atlassian team "uuid-taken" cannot be chosen`) || m.config().TeamDecisions != "PT1=uuid-web,PT2=create" {
		t.Errorf("a refused file: exit %d, team_decisions %q, %s", r.code, m.config().TeamDecisions, r.stderr)
	}
	for _, args := range [][]string{{"--csv", ""}, {"--export", ""}, {"--csv", file, "--export", file}} {
		if r := m.run(append([]string{"plan", "review-teams"}, args...)...); r.code == ExitOK {
			t.Errorf("%v was taken", args)
		}
	}
}

// There is nothing to choose before the first plan, or in a build whose
// steps take no choices for teams.
func TestReviewTeamsWithNothingToChoose(t *testing.T) {
	s := newLoginSetup(t)
	s.steps = []engine.Step{&teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	if r := s.run("login", "--site", "acme", "--org-id", "org-1"); r.code != ExitOK {
		t.Fatalf("login: exit %d, %s", r.code, r.stderr)
	}
	s.terminal = true
	if r := s.run("plan", "review-teams"); r.code != messages.ExitValidationFailed || !strings.Contains(r.stderr, "There is no plan to choose teams for yet") {
		t.Fatalf("before a plan: exit %d, %s", r.code, r.stderr)
	}
	s.terminal = false
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	s.terminal = true
	if r := s.run("plan", "review-teams"); r.code != ExitOK || !strings.Contains(r.stdout, "Plan v1 has no PagerDuty teams to choose for.") {
		t.Errorf("without a step that takes choices: exit %d, %s\n%s", r.code, r.stderr, r.stdout)
	}
}

// A plan that leaves a team out until the operator chooses names the team
// review as the next step, ahead of the user mappings and of apply, and
// says how to go on without the team. The menu says the same, with the
// cursor on Teams, and shows the plan the review built from the choices.
func TestAPlanWithTeamsToChoosePointsAtTheTeamReview(t *testing.T) {
	m := newTeamSetup(t)
	m.wait(time.Minute)
	r := m.run("plan", "--jsm-plan", "premium")
	said := strings.Join(strings.Fields(r.stdout), " ")
	for _, want := range []string{"Next: run", "plan review-teams", "to choose the Atlassian team for 1 PagerDuty team whose name is taken.",
		"To go on without them, run 'jsm-ops-migrator review'", "apply"} {
		if r.code != ExitOK || !strings.Contains(said, want) {
			t.Fatalf("plan: exit %d, lacks %q:\n%s", r.code, want, r.stdout)
		}
	}

	operator := &scriptedMenu{choices: []string{"teams"}}
	m.menu = operator.menu
	m.keys = []string{keyDown + keyEnter + keyDown + keyEnter + "p" + keyEnter}
	if r := m.run(); r.code != ExitOK || len(operator.shown) != 2 || len(m.keys) != 0 {
		t.Fatalf("the menu: exit %d, shown %d times, %s", r.code, len(operator.shown), r.stderr)
	}
	before, after := strings.Join(operator.shown[0], "\n"), strings.Join(operator.shown[1], "\n")
	if !strings.Contains(before, "Plan v1 leaves out 1 PagerDuty team whose name is taken until you choose an Atlassian team\n"+
		"  Choose Teams to pick one for each: saving builds the plan again\n  Or choose Review to go on without them") || operator.selected[0] != "teams" {
		t.Errorf("before the review, on %q:\n%s", operator.selected[0], before)
	}
	if !strings.Contains(after, "\n\nTeams finished\n  Plan v1 is unchanged: 2 calls;") {
		t.Errorf("after the review:\n%s", after)
	}
	if got := m.config().TeamDecisions; got != "PT2=uuid-db" {
		t.Errorf("team_decisions is %q", got)
	}
}
