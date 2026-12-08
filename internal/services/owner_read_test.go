package services

import (
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// The run that links a team can turn Operations on for it, and a JSM read
// from before that run does not show them. Planned from such a read, as plan
// --only pagerduty does after the run, the service is not said to wait for
// Operations that the team may have by now: the plan asks for a new JSM read,
// and a plan from one creates the service with its owner.
func TestAJSMReadOlderThanTheOwnerTeamsLinkDoesNotSayTheTeamHasNoOperations(t *testing.T) {
	m := newMigration(t)
	ledger := map[string]any{"id": "PSVC3", "name": "Ledger", "status": "active", "incident_urgency_rule": high,
		"teams": []any{map[string]string{"id": "PT2", "summary": "Platform"}}}
	m.pagerDuty(ledger)
	// Since the run that linked the teams, the site turned Operations on for
	// the second one.
	m.site.teams = append(m.site.teams, siteTeam(2, "team-2"))

	old := m.planOnlyPagerDuty()
	if got := planned(old); !slices.Equal(got, []string{"services/PSVC3 skip"}) ||
		!slices.Equal(noted(old, "PSVC3"), []string{"manual_task owner_team_read_older_than_link"}) ||
		!strings.Contains(textIn(old, "services/PSVC3", "owner_team_read_older_than_link"), "so that JSM is read again") {
		t.Errorf("the plan from the old JSM read: %v, %v", got, noted(old, "PSVC3"))
	}
	fresh := m.plan()
	if got := planned(fresh); !slices.Equal(got, []string{"services/PSVC3 create", "services/owner/PSVC3 create"}) {
		t.Errorf("the plan from a new JSM read: %v, %v", got, noted(fresh, "PSVC3"))
	}
}

// The run that set the owner of a service an earlier run created is newer
// than the JSM read its plan was built from. A plan built from that read
// again, as plan --only pagerduty builds it after the run, still plans the
// owner call, which the run finds in place. It must not say that the service
// has no owner team now: the read cannot know.
func TestAnOwnerPlannedFromAnOlderReadSaysWhatTheReadLists(t *testing.T) {
	m := unfinished(t)
	fresh := m.plan()
	if it := itemOf(t, fresh.Plan.Items, "services/owner/PSVC1"); !strings.Contains(it.Summary, "which has no owner team now.") {
		t.Fatalf("the plan from a new read: %s", it.Summary)
	}
	if owner := entry(t, m.apply(fresh), "services/owner/PSVC1"); owner.State != review.Done || m.site.services[0].owner != opsTeamARI(1) {
		t.Fatalf("the owner: %+v; the site: %+v", owner, m.site.services)
	}
	old := m.planOnlyPagerDuty()
	it := itemOf(t, old.Plan.Items, "services/owner/PSVC1")
	if strings.Contains(it.Summary, "has no owner team now") || !strings.Contains(it.Summary, "the JSM read this plan uses lists no owner team") {
		t.Errorf("the plan from the older read says: %s", it.Summary)
	}
}

func itemOf(t *testing.T, items []review.Item, key string) review.Item {
	t.Helper()
	for _, it := range items {
		if it.Key == key {
			return it
		}
	}
	t.Fatalf("no item %s", key)
	return review.Item{}
}

// A JSM read that broke off before it listed the teams with Operations says
// nothing about a team's Operations. The plan is blocked by the read, and
// does not send the operator to turn Operations on for a team that has them.
func TestAnIncompleteJSMReadDoesNotSayTheOwnerTeamHasNoOperations(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.f.site.GraphQL("opsgenie", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("This request is not allowed.", 403, "Forbidden")}}
	})
	v := m.plan()
	it := itemOf(t, v.Plan.Items, "services/PSVC1")
	if v.Blockers != 1 || it.Action != review.Skip || len(noted(v, "PSVC1")) != 0 ||
		!strings.Contains(it.Summary, "the JSM read is incomplete, so it cannot say whether its owner team has Operations") {
		t.Errorf("the plan from the incomplete read: %d blockers, %s %s, %v", v.Blockers, it.Action, it.Summary, noted(v, "PSVC1"))
	}
}
