package main

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// Each CLI invocation starts a new process. Register the invite route only
// for the apply that should send it. A repeat during resume would receive 404.
func configureAccessFake(site *jsmfake.Fake) {
	gateway := "/ex/jira/cloud-1" + site.JiraPath("")
	seats := 5
	if n, err := strconv.Atoi(os.Getenv("TEST_JSM_SEATS")); err == nil {
		seats = n
	}
	seatCapacity := map[string]any{"key": "jira-servicedesk", "remainingSeats": seats, "hasUnlimitedSeats": false}
	site.Answer(http.MethodGet, gateway+"/applicationrole/jira-servicedesk", 200, seatCapacity)
	site.Answer(http.MethodPost, site.AdminPath("/v2/orgs/org-1/workspaces"), 200, map[string]any{"data": []any{map[string]any{"id": "ari:cloud:jira-servicedesk::site/cloud-1", "attributes": map[string]string{"typeKey": "jira-servicedesk"}}}})
	site.Answer(http.MethodGet, site.OpsPath("/v1/users/contacts"), 200, map[string]any{"values": []any{}})
	site.Answer(http.MethodPost, site.OpsPath("/v1/roles/assign"), 200, map[string]string{"id": "Admin", "name": "Admin", "message": "Assigned"})
	switch os.Getenv("TEST_JSM_SEATS") {
	case "malformed-at-grant":
		site.Fail(http.MethodGet, gateway+"/applicationrole/jira-servicedesk",
			jsmfake.Fault{Status: http.StatusOK, Body: seatCapacity}, jsmfake.Fault{Status: http.StatusOK, Raw: []byte("{")})
	case "denied":
		site.Answer(http.MethodGet, gateway+"/applicationrole/jira-servicedesk", 403, nil)
	}
	switch os.Getenv("TEST_ACCESS_PHASE") {
	case "denied":
		site.Answer(http.MethodGet, site.OpsPath("/v1/users/contacts"), 403, nil)
	case "refused":
		site.Answer(http.MethodPost, site.AdminPath("/v2/orgs/org-1/users/invite"), 206, map[string]any{"data": []any{map[string]any{
			"email": "missing@example.com", "results": []any{map[string]any{"roleAssignmentResult": []any{map[string]string{"resource": "ari:cloud:jira-servicedesk::site/cloud-1", "role": "atlassian/user", "status": "ERROR", "statusReason": "ROLE_UNAVAILABLE"}}}},
		}}})
	case "invite":
		site.Answer(http.MethodPost, site.AdminPath("/v2/orgs/org-1/users/invite"), 200, map[string]any{"data": []any{map[string]any{
			"id": "invited-user", "email": "missing@example.com",
			"results": map[string]any{"roleAssignmentResult": []any{map[string]string{
				"resource": "ari:cloud:jira-servicedesk::site/cloud-1", "role": "ari:cloud:jira-servicedesk::role/product/member", "status": "INVITED",
			}}},
		}}})
	case "ready", "changed":
		site.Answer(http.MethodGet, gateway+"/user", 200, map[string]any{"accountId": "invited-user", "applicationRoles": map[string]any{"items": []any{map[string]string{"key": "jira-servicedesk"}}}})
	case "operator":
		// The operator's own account, which the directory gives JSM access already.
		site.Answer(http.MethodGet, gateway+"/user", 200, map[string]any{"accountId": "account-of-org-1", "applicationRoles": map[string]any{"items": []any{map[string]string{"key": "jira-servicedesk"}}}})
	}
}

// Request a pause while the first grant is in flight. The engine records its
// receipt and stops before the next item, just as with a separate pause command.
func pauseAfterInvite(dir string) error {
	ws, err := store.OpenWorkspace(dir, false)
	if err != nil {
		return err
	}
	active, err := engine.FindActive(ws)
	if err != nil {
		return err
	}
	if active == nil {
		return fmt.Errorf("no active run to pause after invitation")
	}
	return engine.RequestPause(ws, active.RunID, time.Now())
}
