package teams

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// subjects reads both sides and asks the step for the teams to review.
func (w *world) subjects() ([]review.TeamSubject, error) {
	w.t.Helper()
	source, target := w.read()
	return w.step.TeamSubjects(w.t.Context(), run.PlanInput{PagerDuty: source, JSM: target})
}

// options names a subject's options as "<id>[ same][ on]: <membership>[ !<problem>]".
func options(s review.TeamSubject) string {
	var out []string
	for _, o := range s.Options {
		line := o.ID
		if o.SameName {
			line += " same"
		}
		if o.Operations {
			line += " on"
		}
		line += ": " + o.Membership
		if o.Problem != "" {
			line += " !" + o.Problem
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// The review gets every PagerDuty team with what a plan without decisions
// proposes, the operator's earlier choice beside it, and the organization's
// active teams to link instead: those with the team's name first, each with
// what the migration can add to it.
func TestTheReviewGetsEveryTeamWithItsChoices(t *testing.T) {
	w := newWorld(t)
	w.pdTeams([]map[string]any{
		{"id": "T1", "name": "New"}, {"id": "T2", "name": "platform"},
		{"id": "T3", "name": "Call +1 415 555 0100"}, {"id": "T4", "name": "Skipped"},
	}, map[string][]string{"T1": {"P1:manager", "P2"}, "T2": {"P1"}})
	w.atlassianTeams(
		map[string]any{"teamId": "u-web", "displayName": "Web", "state": "ACTIVE", "teamType": "OPEN"},
		map[string]any{"teamId": "u-plat", "displayName": "Platform ", "state": "ACTIVE", "teamType": "MEMBER_INVITE"},
		map[string]any{"teamId": "u-old", "displayName": "Platform", "state": "ARCHIVED", "teamType": "OPEN"},
		map[string]any{"teamId": "u-idp", "displayName": "Directory", "state": "ACTIVE", "teamType": "EXTERNAL"},
		map[string]any{"teamId": "u-org", "displayName": "Admins", "state": "ACTIVE", "teamType": "ORG_ADMIN_MANAGED"},
		map[string]any{"teamId": "u-shut", "displayName": "Closed", "state": "ACTIVE", "teamType": "MEMBER_INVITE"},
	)
	for id, allowed := range map[string]bool{"u-web": true, "u-plat": true, "u-old": true, "u-idp": true, "u-org": true, "u-shut": false} {
		w.site.Answer(http.MethodGet, w.site.TeamsPath("/teams/"+id), http.StatusOK,
			map[string]any{"teamId": id, "userPermissions": map[string]bool{"ADD_MEMBERS": allowed}})
	}
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK,
		map[string]any{"platformTeams": []any{map[string]string{"teamId": "u-web", "teamName": "Web"}}})
	// Who may add members is read only for a team a decision names, so it
	// is known for the team chosen before and for no other.
	w.step.Decisions = map[string]Decision{"T2": {DecisionMap, "u-shut"}, "T4": {Kind: DecisionSkip}, "T1": {Kind: DecisionCreate}}

	got, err := w.subjects()
	if err != nil || len(got) != 4 {
		t.Fatalf("subjects: %+v, %v", got, err)
	}
	others := "u-org: membership managed by organization admins: only Team Managers are added\n" +
		"u-shut: you may not add members to it: no member is added\n" +
		"u-idp: membership managed in a group or identity provider: no member is added\n"
	free := others + "u-plat: invite-only\nu-web on: open to join"
	for i, want := range []review.TeamSubject{
		{ID: "T1", Name: "New", Members: 2, Proposed: "create", Create: true, Choice: review.TeamCreate},
		{ID: "T2", Name: "platform", Members: 1, Proposed: "manual", Create: true, NameTaken: true, Choice: "u-shut"},
		{ID: "T3", Proposed: "manual"},
		{ID: "T4", Name: "Skipped", Proposed: "create", Create: true, Choice: review.TeamSkip},
	} {
		s := got[i]
		wantOptions := free
		if s.ID == "T2" {
			wantOptions = "u-plat same: invite-only\n" + others + "u-web on: open to join"
		}
		if options(s) != wantOptions {
			t.Errorf("%s can be linked to:\n%s\nwant:\n%s", s.ID, options(s), wantOptions)
		}
		if s.Reason == "" {
			t.Errorf("%s has no reason", s.ID)
		}
		s.Options, s.Reason = nil, ""
		if fmt.Sprint(s) != fmt.Sprint(want) {
			t.Errorf("subject %d: %+v, want %+v", i, s, want)
		}
	}
	if !strings.Contains(got[1].Reason, `An Atlassian team is already named "platform"`) {
		t.Errorf("the taken name's reason: %q", got[1].Reason)
	}

	// What the review saves is what the plan's setting takes.
	saved := review.FormatTeamDecisions([]review.TeamDecision{{Team: "T4", Choice: review.TeamSkip}, {Team: "T2", Choice: "u-plat"}, {Team: "T9", Choice: review.TeamCreate}})
	parsed, err := ParseDecisions(saved)
	want := map[string]Decision{"T2": {DecisionMap, "u-plat"}, "T4": {Kind: DecisionSkip}, "T9": {Kind: DecisionCreate}}
	if err != nil || fmt.Sprint(parsed) != fmt.Sprint(want) {
		t.Errorf("%q is read as %v, %v", saved, parsed, err)
	}
}

// Half the organization's teams are nothing to choose from: the team that
// matters may be among those that were not read.
func TestNoChoiceAmongTeamsThatWereNotReadInFull(t *testing.T) {
	w := newWorld(t)
	w.pdTeams([]map[string]any{{"id": "T1", "name": "New"}}, nil)
	w.site.Answer(http.MethodGet, w.site.TeamsPath("/teams"), http.StatusForbidden, map[string]string{"message": "no"})
	_, err := w.subjects()
	if code, _ := messages.ExitCodeOf(err); err == nil || code != messages.ExitValidationFailed || !strings.Contains(err.Error(), "did not read the organization's teams in full") {
		t.Errorf("got %v", err)
	}
}
