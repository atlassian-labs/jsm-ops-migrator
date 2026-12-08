package tui

import (
	"strings"
	"testing"
)

// A review of something other than users says so everywhere the screen
// names what is reviewed, and a review that names nothing is one of users.
func TestAReviewOfTeamsSpeaksOfTeams(t *testing.T) {
	teams := Review{
		Title: "Choose Atlassian teams",
		Words: ReviewWords{
			Noun: "team", Label: "PagerDuty team", Target: "team",
			Question: "Which Atlassian team takes this team's place?",
			Nothing:  "There is no Atlassian team to choose for this team.",
		},
		Users: []ReviewUser{
			{Email: "Platform", Source: "PagerDuty team T1, 3 members", Proposed: "create", Acceptable: true, AccountID: "create"},
			{
				Email: "Database", Source: "PagerDuty team T2, 1 member", Proposed: "manual", NeedsReview: true,
				Candidates: []ReviewCandidate{
					{ID: "uuid-db", Account: "Database", Facts: "same name"},
					{ID: "uuid-old", Account: "Old", Problem: "An earlier run linked it."},
				},
			},
			{Email: "Linked", Proposed: "map", Acceptable: true, AccountID: "uuid-l", Account: "Linked team"},
		},
	}
	m := sized(teams, 100, 30)
	list := reviewScreen(m)
	for _, want := range []string{
		"3 teams: 2 accept, 1 defer, 0 skip", "Showing all teams, 1 need review", "  PagerDuty team  Proposed", "Proposed: create\n",
		"↑/↓ team • ←/→ decision",
	} {
		if !strings.Contains(list, want) {
			t.Errorf("the list lacks %q:\n%s", want, list)
		}
	}
	if strings.Contains(list, "user") || strings.Contains(list, "email") || strings.Contains(list, "JSM access") {
		t.Errorf("the list of teams speaks of users:\n%s", list)
	}
	if nothing, _ := reviewing(t, m, "⏎"); nothing.notice != "There is no Atlassian team to choose for this team." {
		t.Errorf("enter on a team without candidates: %q", nothing.notice)
	}
	choosing, _ := reviewing(t, m, "↓⏎")
	if got := reviewScreen(choosing); choosing.mode != candidatesMode || !strings.Contains(got, "Which Atlassian team takes this team's place?") {
		t.Errorf("the candidates:\n%s", got)
	}
	if refused, _ := reviewing(t, choosing, "↓⏎"); refused.notice != "This team cannot be chosen." {
		t.Errorf("a team that cannot be chosen: %q", refused.notice)
	}
	linked, _ := reviewing(t, m, "↓↓")
	if got := reviewScreen(linked); !strings.Contains(got, "Proposed: map, team Linked team\n") {
		t.Errorf("the linked team:\n%s", got)
	}
	if only, _ := reviewing(t, m, "f"); !strings.Contains(reviewScreen(only), "Showing only the teams that need review") {
		t.Errorf("the filter:\n%s", reviewScreen(only))
	}

	users := sized(sevenUsers(), 100, 30)
	for _, want := range []string{"7 users", "Login email", "↑/↓ user • ←/→ decision"} {
		if !strings.Contains(reviewScreen(users), want) {
			t.Errorf("the list of users lacks %q:\n%s", want, reviewScreen(users))
		}
	}
}
