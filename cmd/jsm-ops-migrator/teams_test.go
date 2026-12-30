package main

import (
	"net/http"
	"net/url"
	"os"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

// configureTeamsFake gives the fakes their teams. Without TEST_TEAMS neither
// side has any. With it, PagerDuty has Platform, which no Atlassian team is
// named after, and Database, whose name an Atlassian team already has. The
// value "created" is the site after a run created Platform and turned
// Operations on for it.
func configureTeamsFake(account *pdfake.Fake, site *jsmfake.Fake) {
	phase := os.Getenv("TEST_TEAMS")
	var source, existing, enabled []any
	if phase != "" {
		member := func(user, role string) any {
			return map[string]any{"user": map[string]string{"id": user, "type": "user_reference"}, "role": role}
		}
		source = []any{
			map[string]any{"id": "T1", "name": "Platform", "description": "Keeps the platform up", "default_role": "none"},
			map[string]any{"id": "T2", "name": "Database", "default_role": "manager"},
		}
		account.List("/teams/T1/members", "members", []any{member("P1", "responder"), member("P2", "manager")})
		account.List("/teams/T2/members", "members", []any{member("P2", "responder")})
		existing = []any{map[string]any{"teamId": "uuid-database", "displayName": "Database", "state": "ACTIVE", "teamType": "OPEN"}}
	}
	if phase == "created" {
		existing = append(existing, map[string]any{"teamId": "uuid-platform", "displayName": "Platform", "state": "ACTIVE", "teamType": "MEMBER_INVITE"})
		enabled = []any{map[string]string{"teamId": "uuid-platform", "teamName": "Platform"}}
	}
	account.List("/teams", "teams", source)
	site.List(http.MethodGet, site.TeamsPath("/teams"), "entities", existing)
	if enabled == nil {
		enabled = []any{}
	}
	site.Answer(http.MethodGet, site.OpsPath("/v1/teams"), http.StatusOK, enabled)

	site.Answer(http.MethodPost, site.TeamsPath("/teams"), http.StatusCreated, map[string]string{"teamId": "uuid-platform"})
	for _, team := range []string{"uuid-platform", "uuid-database"} {
		site.Answer(http.MethodGet, site.TeamsPath("/teams/"+team), http.StatusOK,
			map[string]any{"teamId": team, "userPermissions": map[string]bool{"ADD_MEMBERS": true}})
		path := site.TeamsPath("/teams/" + team + "/members")
		operator := map[string]string{"accountId": "account-of-org-1"}
		invitee := map[string]string{"accountId": "invited-user"}
		members := []any{operator}
		if team == "uuid-platform" && phase == "created" {
			members = append(members, invitee)
		}
		site.List(http.MethodPost, path, "results", members)
		site.AnswerWith(http.MethodPost, path+"/add", func(url.Values) (int, any) {
			// The first read after a successful add can still show only the operator.
			site.Fail(http.MethodPost, path, jsmfake.Fault{Status: http.StatusOK, Body: map[string]any{
				"results": members, "pageInfo": map[string]bool{"hasNextPage": false},
			}})
			site.List(http.MethodPost, path, "results", []any{operator, invitee})
			return http.StatusOK, map[string]any{"members": []any{invitee}, "errors": []any{}}
		})
		site.Answer(http.MethodPost, site.OpsPath("/v1/teams/"+team+"/enable-ops"), http.StatusAccepted, map[string]string{"requestId": "req-1"})
		site.Answer(http.MethodGet, site.OpsPath("/v1/teams/"+team+"/requests/req-1"), http.StatusOK, map[string]string{"status": "successful"})
		site.List(http.MethodGet, site.OpsPath("/v1/teams/"+team+"/routing-rules"), "values", []any{})
	}
}
