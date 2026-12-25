package jsmfake_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// recorder is a T that keeps what the fake reports, so a test can check it.
type recorder struct{ errs []string }

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

func account() jsmfake.Account {
	return jsmfake.Account{Site: "acme.atlassian.net", CloudID: "cloud-1", OrgID: "org-1",
		Email: "operator@example.com", Token: "atl-token-value-1234", OrgKey: "org-key-value-1234"}
}

func TestAnAnswerCanDependOnTheQuery(t *testing.T) {
	f := jsmfake.New(t, account())
	path := "/ex/jira/cloud-1" + f.JiraPath("/user")
	f.AnswerWith(http.MethodGet, path, func(q url.Values) (int, any) {
		if q.Get("accountId") == "" {
			return http.StatusNotFound, nil
		}
		return http.StatusOK, map[string]string{"accountId": q.Get("accountId")}
	})
	h := f.Client()
	for _, id := range []string{"first", "second"} {
		var user struct{ AccountID string }
		res, err := h.Do(context.Background(), httpx.Request{Family: httpx.JiraGateway, Path: path, Query: url.Values{"accountId": {id}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(res.Body, &user); err != nil || user.AccountID != id {
			t.Fatalf("asked about %q, got %q (%v)", id, user.AccountID, err)
		}
	}
	if _, err := h.Do(context.Background(), httpx.Request{Family: httpx.JiraGateway, Path: path}); !errors.Is(err, httperr.ErrNotFound) {
		t.Fatalf("without an account: got %v", err)
	}
}

func TestTheOtherEnvironmentsHostRejectsTheAccount(t *testing.T) {
	a := account()
	a.Staging = true
	f := jsmfake.New(t, a)
	f.Answer(http.MethodGet, f.OpsPath("/v1/teams"), http.StatusOK, []any{})
	cfg := f.Config()
	cfg.Staging = false
	h, err := httpx.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Do(context.Background(), httpx.Request{Family: httpx.JSMOps, Path: f.OpsPath("/v1/teams")})
	if !errors.Is(err, httperr.ErrUnauthorized) {
		t.Fatalf("got %v", err)
	}
}

func TestTeamsRequestsWithoutTheSiteIDAreRejected(t *testing.T) {
	f := jsmfake.New(t, account())
	f.Answer(http.MethodGet, f.TeamsPath("/teams/t1"), http.StatusOK, map[string]any{})
	f.Answer(http.MethodPost, f.TeamsPath("/teams"), http.StatusCreated, map[string]any{})
	h := f.Client()
	ctx := context.Background()
	for _, req := range []httpx.Request{
		{Family: httpx.Site, Site: "acme.atlassian.net", Path: f.TeamsPath("/teams/t1")},
		{Family: httpx.Site, Site: "acme.atlassian.net", Method: httpx.MethodPost, Path: f.TeamsPath("/teams"), Body: map[string]any{"displayName": "Ops"}, Create: httpx.CreateTeam},
	} {
		_, err := h.Do(ctx, req)
		var e *httperr.Error
		if !errors.As(err, &e) || e.Status != http.StatusBadRequest || !strings.Contains(e.Body, "SITE_ID_REQUIRED_FOR_TEAM_API") {
			t.Errorf("%s %s: got %v", req.Method, req.Path, err)
		}
	}
}

func TestACredentialSentToTenantInfoFailsTheTest(t *testing.T) {
	rec := &recorder{}
	f := jsmfake.New(rec, account())
	r, err := http.NewRequest(http.MethodGet, "https://acme.atlassian.net/_edge/tenant_info", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetBasicAuth("operator@example.com", "atl-token-value-1234")
	resp, err := f.Transport().RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(rec.errs) != 1 {
		t.Fatalf("status %d, reports %q", resp.StatusCode, rec.errs)
	}
}

func TestAnotherHostFailsTheTest(t *testing.T) {
	rec := &recorder{}
	f := jsmfake.New(rec, account())
	r, err := http.NewRequest(http.MethodGet, "https://other.atlassian.net/rest/api/3/myself", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.Transport().RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest || len(rec.errs) != 1 {
		t.Fatalf("status %d, reports %q", resp.StatusCode, rec.errs)
	}
}

// graphQL sends one document to the fake's GraphQL API and returns the
// answer's data and errors.
func graphQL(t *testing.T, f *jsmfake.Fake, doc string, vars map[string]any) (data map[string]any, errs []any) {
	t.Helper()
	return graphQLAs(t, f, "", doc, vars)
}

// graphQLAs sends doc as a create of kind, or as an operation that may be
// sent again when kind is empty.
func graphQLAs(t *testing.T, f *jsmfake.Fake, kind httpx.CreateKind, doc string, vars map[string]any) (data map[string]any, errs []any) {
	t.Helper()
	var answer struct {
		Data   map[string]any `json:"data"`
		Errors []any          `json:"errors"`
	}
	_, err := f.Client().DoJSON(context.Background(), httpx.Request{
		Family: httpx.Site, Site: "acme.atlassian.net", Method: httpx.MethodPost, Path: jsmfake.GraphQLPath,
		Body: map[string]any{"query": doc, "variables": vars}, Idempotent: kind == "", Create: kind,
	}, &answer)
	if err != nil {
		t.Fatal(err)
	}
	return answer.Data, answer.Errors
}

func TestTheGraphQLAPIAnswersByRootField(t *testing.T) {
	f := jsmfake.New(t, account())
	var got []jsmfake.GraphQLRequest
	answer := func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		got = append(got, r)
		return jsmfake.GraphQLAnswer{Data: map[string]any{"id": r.Field}}
	}
	f.GraphQL("devOpsService", answer)
	f.GraphQL("createDevOpsService", answer)

	data, errs := graphQL(t, f, `query One($id: ID!, $skip: Boolean = false) @someDirective(reason: "a ) in a string") {
		renamed: devOpsService(id: $id) @include(if: true) { id properties(keys: ["a}b"]) }
	}`, map[string]any{"id": "service-1"})
	// The answer is keyed by the alias, and found by the field's own name.
	if errs != nil || fmt.Sprint(data) != "map[renamed:map[id:devOpsService]]" {
		t.Errorf("a query: %v, %v", data, errs)
	}
	data, errs = graphQLAs(t, f, httpx.CreateService, `mutation Create($input: CreateDevOpsServiceInput!) { createDevOpsService(input: $input) { success } }`, nil)
	if errs != nil || fmt.Sprint(data) != "map[createDevOpsService:map[id:createDevOpsService]]" {
		t.Errorf("a mutation: %v, %v", data, errs)
	}
	if len(got) != 2 || got[0].Name != "One" || got[0].Mutation || got[0].Variables["id"] != "service-1" ||
		got[1].Name != "Create" || !got[1].Mutation {
		t.Errorf("the answers were asked %+v", got)
	}

	// The gateway reports a field it does not have among the errors of a 200.
	data, errs = graphQL(t, f, `query Other { devOpsServices(cloudId: "cloud-1") { nodes { id } } }`, nil)
	if data != nil || len(errs) != 1 || !strings.Contains(fmt.Sprint(errs[0]), "devOpsServices") {
		t.Errorf("a field no test registered: %v, %v", data, errs)
	}
}

func TestAnOperationWithoutANameGetsTheGatewaysWarning(t *testing.T) {
	f := jsmfake.New(t, account())
	f.GraphQL("devOpsService", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"id": "service-1"}}
	})
	for _, doc := range []string{`{ devOpsService(id: "service-1") { id } }`, `query { devOpsService(id: "service-1") { id } }`} {
		data, errs := graphQL(t, f, doc, nil)
		if data == nil || len(errs) != 1 || !strings.Contains(fmt.Sprint(errs[0]), "BadOperationNameException") {
			t.Errorf("%s: %v, %v", doc, data, errs)
		}
	}
}

func TestADocumentTheGraphQLFakeCannotReadFailsTheTest(t *testing.T) {
	for _, doc := range []string{
		`query Two { devOpsService(id: "a") { id } devOpsServices(cloudId: "c") { nodes { id } } }`,
		`query Open { devOpsService(id: "a") { id }`,
		`subscription Watch { devOpsService(id: "a") { id } }`,
		`query Nothing { }`,
	} {
		rec := &recorder{}
		f := jsmfake.New(rec, account())
		f.GraphQL("devOpsService", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer { return jsmfake.GraphQLAnswer{} })
		if _, errs := graphQL(t, f, doc, nil); len(errs) != 1 || len(rec.errs) != 1 {
			t.Errorf("%s: answered %v and reported %q", doc, errs, rec.errs)
		}
	}
}

func TestAConnectionPagesByCursorAndCutsThePageToItsOwnSize(t *testing.T) {
	rec := &recorder{}
	f := jsmfake.New(rec, account())
	items := make([]any, 130)
	for i := range items {
		items[i] = map[string]any{"id": fmt.Sprintf("team-%03d", i)}
	}
	page := func(vars map[string]any) (ids []string, hasNext bool, end any, total float64) {
		raw, err := json.Marshal(f.Connection(jsmfake.GraphQLRequest{Field: "teams", Variables: vars}, items))
		if err != nil {
			t.Fatal(err)
		}
		var conn struct {
			TotalCount float64
			PageInfo   struct {
				HasNextPage bool
				EndCursor   any
			}
			Edges []struct {
				Cursor string
				Node   struct{ ID string }
			}
			Nodes []struct{ ID string }
		}
		if err := json.Unmarshal(raw, &conn); err != nil {
			t.Fatal(err)
		}
		for i, e := range conn.Edges {
			if conn.Nodes[i].ID != e.Node.ID {
				t.Errorf("node %d is %s, but its edge holds %s", i, conn.Nodes[i].ID, e.Node.ID)
			}
			ids = append(ids, e.Node.ID)
		}
		if n := len(conn.Edges); n > 0 && conn.Edges[n-1].Cursor != conn.PageInfo.EndCursor {
			t.Errorf("the last edge's cursor is %s, the end cursor %v", conn.Edges[n-1].Cursor, conn.PageInfo.EndCursor)
		}
		return ids, conn.PageInfo.HasNextPage, conn.PageInfo.EndCursor, conn.TotalCount
	}

	ids, hasNext, end, total := page(map[string]any{})
	if len(ids) != 10 || !hasNext || total != 130 {
		t.Errorf("without a size: %d items, more %v, total %v", len(ids), hasNext, total)
	}
	ids, hasNext, end, _ = page(map[string]any{"first": float64(500), "after": end})
	if len(ids) != 100 || ids[0] != "team-010" || !hasNext {
		t.Errorf("a page of 500: %d items from %s, more %v", len(ids), ids[0], hasNext)
	}
	ids, hasNext, end, _ = page(map[string]any{"first": float64(100), "after": end})
	if len(ids) != 20 || ids[19] != "team-129" || hasNext {
		t.Errorf("the last page: %d items, more %v", len(ids), hasNext)
	}
	if ids, hasNext, end, _ = page(map[string]any{"first": float64(100), "after": end}); len(ids) != 0 || hasNext || end != nil {
		t.Errorf("past the end: %d items, more %v, end cursor %v", len(ids), hasNext, end)
	}
	if len(rec.errs) != 0 {
		t.Fatalf("the fake reported %q", rec.errs)
	}
	if ids, _, _, _ = page(map[string]any{"after": "not-a-cursor"}); len(ids) != 0 || len(rec.errs) != 1 {
		t.Errorf("a cursor of another list: %d items, reported %q", len(ids), rec.errs)
	}
}

// send hands the fake one request as the HTTP layer would, with kind in the
// create header, and returns what the fake reported to the test.
func send(t *testing.T, method, host, path, kind, body string) []string {
	t.Helper()
	rec := &recorder{}
	f := jsmfake.New(rec, account())
	r, err := http.NewRequest(method, "https://"+host+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if host == jsmfake.APIHost && strings.HasPrefix(path, "/admin/") {
		r.Header.Set("Authorization", "Bearer org-key-value-1234")
	} else {
		r.SetBasicAuth("operator@example.com", "atl-token-value-1234")
	}
	if kind != "" {
		r.Header.Set("X-JSM-Ops-Migrator-Create", kind)
	}
	resp, err := f.Transport().RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := f.Requests(); len(got) != 1 || got[0].Create != kind {
		t.Fatalf("the fake recorded %+v, want one request that names %q", got, kind)
	}
	return rec.errs
}

// TestTheFakeHoldsEveryRequestToItsCreateKind: the APIs count what the CLI
// created by the kind a request names. A create that names no kind, or
// another one, would be missed or counted as something else, and a kind on
// any other request would be counted as a create that was never made. Each
// fails the test that sent it.
func TestTheFakeHoldsEveryRequestToItsCreateKind(t *testing.T) {
	const (
		api  = jsmfake.APIHost
		site = "acme.atlassian.net"
		ops  = "/jsm/ops/api/cloud-1"
		org  = "/gateway/api/public/teams/v1/org/org-1"
	)
	gql := func(doc string) string {
		b, err := json.Marshal(map[string]string{"query": doc})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	createService := gql(`mutation CreateService($input: CreateDevOpsServiceInput!) { createDevOpsService(input: $input) { success service { id } } }`)
	cases := []struct {
		name, method, host, path, body string
		// kind is what the request must name; empty for one that creates
		// nothing that is counted.
		kind string
	}{
		{"a schedule", "POST", api, ops + "/v1/schedules", `{}`, "schedule"},
		{"a rotation", "POST", api, ops + "/v1/schedules/s1/rotations", `{}`, "schedule_rotation"},
		{"an override", "POST", api, ops + "/v1/schedules/s1/overrides", `{}`, "schedule_override"},
		{"a global escalation", "POST", api, ops + "/v1/escalations", `{}`, "escalation_policy"},
		{"a team's escalation", "POST", api, ops + "/v1/teams/t1/escalations", `{}`, "escalation_policy"},
		{"a contact", "POST", api, ops + "/v1/users/contacts", `{}`, "contact"},
		{"a notification rule", "POST", api, ops + "/v1/notification-rules", `{}`, "notification_rule"},
		{"a team", "POST", site, org + "/teams", `{"siteId":"cloud-1"}`, "team"},
		{"a service", "POST", site, jsmfake.GraphQLPath, createService, "service"},

		{"a list of schedules", "GET", api, ops + "/v1/schedules", ``, ""},
		{"a list of overrides", "GET", api, ops + "/v1/schedules/s1/overrides", ``, ""},
		{"an activation", "PATCH", api, ops + "/v1/schedules/s1", `{}`, ""},
		{"a rule update", "PATCH", api, ops + "/v1/notification-rules/r1", `{}`, ""},
		{"a role assignment", "POST", api, ops + "/v1/roles/assign", `{}`, ""},
		{"an enablement", "POST", api, ops + "/v1/teams/t1/enable-ops", `{}`, ""},
		{"a member batch", "POST", site, org + "/teams/t1/members/add", `{}`, ""},
		{"a list of members", "POST", site, org + "/teams/t1/members?siteId=cloud-1", `{}`, ""},
		{"an invitation", "POST", api, "/admin/v2/orgs/org-1/users/invite", `{}`, ""},
		{"a user search", "POST", api, "/admin/v1/orgs/org-1/users/search", `{}`, ""},
		{"a query", "POST", site, jsmfake.GraphQLPath, gql(`query Services { devOpsServices(cloudId: "cloud-1") { nodes { id } } }`), ""},
		{"a query of the create's field", "POST", site, jsmfake.GraphQLPath, gql(`query Sneaky { createDevOpsService { success } }`), ""},
		{"an owner", "POST", site, jsmfake.GraphQLPath, gql(`mutation SetServiceOwner($input: In!) { createDevOpsServiceAndOpsgenieTeamRelationship(input: $input) { success } }`), ""},
		{"a delete", "POST", site, jsmfake.GraphQLPath, gql(`mutation DeleteService($input: In!) { deleteDevOpsService(input: $input) { success } }`), ""},
	}
	for _, c := range cases {
		if errs := send(t, c.method, c.host, c.path, c.kind, c.body); len(errs) != 0 {
			t.Errorf("%s named %q as it must, and the fake reported %q", c.name, c.kind, errs)
		}
		// Whatever the request must name, naming anything else is reported.
		for _, wrong := range []string{"", "schedule", "team", "service", "invitation"} {
			if wrong == c.kind {
				continue
			}
			errs := send(t, c.method, c.host, c.path, wrong, c.body)
			if len(errs) != 1 || !strings.Contains(errs[0], "create kind") {
				t.Errorf("%s named %q, want %q: the fake reported %q", c.name, wrong, c.kind, errs)
			}
		}
	}
}
