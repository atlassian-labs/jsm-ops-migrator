package jsm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

const site = "acme.atlassian.net"

var clock = time.Date(2026, 11, 11, 9, 30, 0, 0, time.UTC)

func fake(t *testing.T, opts ...jsmfake.Option) (*jsmfake.Fake, *jsm.Client) {
	t.Helper()
	f := jsmfake.New(t, jsmfake.Account{
		Site: site, CloudID: "cloud-1", OrgID: "org-1",
		Email: "operator@example.com", Token: "atl-token-value-1234", OrgKey: "org-key-value-1234",
		Now: func() time.Time { return clock },
	}, opts...)
	return f, jsm.New(f.Client())
}

func TestTenantInfoReadsTheCloudIDAndTheClock(t *testing.T) {
	f, c := fake(t)
	got, err := c.TenantInfo(context.Background(), site)
	if err != nil {
		t.Fatal(err)
	}
	if got != (preflight.Tenant{CloudID: "cloud-1", ServerTime: clock}) {
		t.Fatalf("got %+v", got)
	}
	r := f.Requests()[0]
	if r.Host != site || r.Path != "/_edge/tenant_info" {
		t.Fatalf("request %+v", r)
	}
}

func TestTenantInfoWithoutADateHasNoServerTime(t *testing.T) {
	f, c := fake(t)
	f.Answer(http.MethodGet, "/_edge/tenant_info", http.StatusOK, map[string]any{"cloudId": "cloud-1"})
	got, err := c.TenantInfo(context.Background(), site)
	if err != nil || got.CloudID != "cloud-1" || !got.ServerTime.IsZero() {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestTenantInfoErrors(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		answer any
		status int
		want   error
	}{
		"no cloudId":            {map[string]any{"hostname": site}, http.StatusOK, httperr.ErrBadResponse},
		"cloudId not a segment": {map[string]any{"cloudId": "a/b"}, http.StatusOK, httperr.ErrBadResponse},
		"unknown site":          {map[string]any{"message": "no"}, http.StatusNotFound, httperr.ErrNotFound},
	} {
		f, c := fake(t)
		f.Answer(http.MethodGet, "/_edge/tenant_info", tc.status, tc.answer)
		if _, err := c.TenantInfo(ctx, site); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
	_, c := fake(t)
	if _, err := c.TenantInfo(ctx, "acme.example.com"); !errors.Is(err, httperr.ErrRefused) {
		t.Errorf("a host that is not an Atlassian site: %v", err)
	}
}

func TestCheckAccessTakesEitherTeamsShape(t *testing.T) {
	for name, answer := range map[string]any{
		"bare array": []any{map[string]any{"teamId": "t1", "teamName": "Ops"}},
		"documented": map[string]any{"platformTeams": []any{}},
	} {
		f, c := fake(t)
		f.Answer(http.MethodGet, f.OpsPath("/v1/teams"), http.StatusOK, answer)
		if err := c.CheckAccess(context.Background(), "cloud-1"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckAccessReportsARejectedToken(t *testing.T) {
	f, c := fake(t)
	f.Answer(http.MethodGet, f.OpsPath("/v1/teams"), http.StatusUnauthorized, map[string]any{"code": 401, "message": "Unauthorized"})
	if err := c.CheckAccess(context.Background(), "cloud-1"); !errors.Is(err, httperr.ErrUnauthorized) {
		t.Fatalf("got %v", err)
	}
}

func TestHasAPIReportsAnUnbuiltAPIAsMissingWithoutACall(t *testing.T) {
	f, c := fake(t)
	for _, api := range []preflight.API{preflight.UserNotificationsAPI} {
		ok, err := c.HasAPI(context.Background(), "cloud-1", site, api)
		if ok || err != nil {
			t.Errorf("%s: got %v, %v", api, ok, err)
		}
	}
	if _, err := c.HasAPI(context.Background(), "cloud-1", site, "teleport"); !errors.Is(err, httperr.ErrRefused) {
		t.Errorf("unknown API: %v", err)
	}
	if n := len(f.Requests()); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
}

// The services check makes the two reads the services step cannot plan
// without, so a credential the API closes them to shows before the plan.
func TestHasAPIForServicesMakesTheReadsTheStepNeeds(t *testing.T) {
	f, c := fake(t)
	// The fake answers a document by its root field alone, so the test
	// keeps which reads were asked for, and for which site.
	var asked []string
	empty := func(r jsmfake.GraphQLRequest) any {
		asked = append(asked, fmt.Sprintf("%s for %v", r.Field, r.Variables["cloudId"]))
		return f.Connection(r, nil)
	}
	f.GraphQL("devOpsServices", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: empty(r)}
	})
	f.GraphQL("opsgenie", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"allOpsgenieTeams": empty(r)}}
	})
	ok, err := c.HasAPI(context.Background(), "cloud-1", site, preflight.ServicesAPI)
	if !ok || err != nil {
		t.Fatalf("got %v, %v", ok, err)
	}
	if got, want := strings.Join(asked, ", "), "devOpsServices for cloud-1, opsgenie for cloud-1"; got != want {
		t.Fatalf("the check asked for %s, want %s", got, want)
	}
	reqs := f.Requests()
	if len(reqs) != 2 || reqs[0].Host != site || reqs[0].Path != jsmfake.GraphQLPath || reqs[1].Path != jsmfake.GraphQLPath {
		t.Fatalf("requests %+v", reqs)
	}

	f.GraphQL("opsgenie", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("This field is not available for this credential.", 403, "Forbidden")}}
	})
	ok, err = c.HasAPI(context.Background(), "cloud-1", site, preflight.ServicesAPI)
	if ok || !errors.Is(err, httperr.ErrForbidden) || !strings.Contains(err.Error(), "OpsgenieTeamsProbe") {
		t.Fatalf("a read the API refuses: %v, %v", ok, err)
	}

	// The API closes fields to a credential, so each probe asks for the
	// fields the step's own read asks for.
	for i, fields := range [][]string{
		{"devOpsServices", "edges { node { id name opsgenieTeamRelationship { opsgenieTeam { id url } } } }", "pageInfo { hasNextPage endCursor }"},
		{"allOpsgenieTeams", "edges { node { id url } }", "pageInfo { hasNextPage endCursor }"},
	} {
		var sent struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(reqs[i].Body, &sent); err != nil {
			t.Fatal(err)
		}
		document := strings.Join(strings.Fields(sent.Query), " ")
		for _, field := range fields {
			if !strings.Contains(document, field) {
				t.Errorf("probe %d does not select %q: %s", i+1, field, document)
			}
		}
	}

	// A list the site answers null for is no list the step can read.
	f.GraphQL("opsgenie", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"allOpsgenieTeams": empty(r)}}
	})
	f.GraphQL("devOpsServices", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer { return jsmfake.GraphQLAnswer{} })
	ok, err = c.HasAPI(context.Background(), "cloud-1", site, preflight.ServicesAPI)
	if ok || !errors.Is(err, httperr.ErrBadResponse) || !strings.Contains(err.Error(), "ServicesProbe") {
		t.Fatalf("a list answered null: %v, %v", ok, err)
	}
	// The same goes for the second list, and for the object that holds it.
	f.GraphQL("devOpsServices", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: empty(r)}
	})
	for _, answer := range []any{nil, map[string]any{"allOpsgenieTeams": nil}} {
		f.GraphQL("opsgenie", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer { return jsmfake.GraphQLAnswer{Data: answer} })
		ok, err = c.HasAPI(context.Background(), "cloud-1", site, preflight.ServicesAPI)
		if ok || !errors.Is(err, httperr.ErrBadResponse) || !strings.Contains(err.Error(), "OpsgenieTeamsProbe") {
			t.Fatalf("the teams answered %v: %v, %v", answer, ok, err)
		}
	}
}

// A site has global escalations when it lists them. One that does not have
// the API answers 404 and one whose plan does not include them answers 402,
// which are answers, and any other failure leaves the question open.
func TestHasAPIFindsGlobalEscalationsByListingOne(t *testing.T) {
	ctx := context.Background()
	f, c := fake(t)
	path := f.OpsPath("/v1/escalations")

	if ok, err := c.HasAPI(ctx, "cloud-1", site, preflight.GlobalEscalationsAPI); ok || err != nil {
		t.Errorf("a site without the list: got %v, %v", ok, err)
	}

	f.List(http.MethodGet, path, "values", []any{map[string]string{"id": "e1"}, map[string]string{"id": "e2"}})
	if ok, err := c.HasAPI(ctx, "cloud-1", site, preflight.GlobalEscalationsAPI); !ok || err != nil {
		t.Errorf("a site with the list: got %v, %v", ok, err)
	}

	f.Answer(http.MethodGet, path, http.StatusPaymentRequired, nil)
	if ok, err := c.HasAPI(ctx, "cloud-1", site, preflight.GlobalEscalationsAPI); ok || err != nil {
		t.Errorf("a site whose plan does not include the list: got %v, %v", ok, err)
	}

	f.Answer(http.MethodGet, path, http.StatusForbidden, nil)
	if ok, err := c.HasAPI(ctx, "cloud-1", site, preflight.GlobalEscalationsAPI); ok || !errors.Is(err, httperr.ErrForbidden) {
		t.Errorf("a caller that may not list: got %v, %v", ok, err)
	}

	sent := f.Requests()
	if len(sent) != 4 {
		t.Fatalf("%d requests sent, want one per check", len(sent))
	}
	for _, r := range sent {
		if r.Method != http.MethodGet || r.Path != path || r.Query.Get("offset") != "0" || r.Query.Get("size") != "1" {
			t.Errorf("request %s %s?%s", r.Method, r.Path, r.Query.Encode())
		}
	}
}

func TestOrgsReadsEveryPage(t *testing.T) {
	f, c := fake(t, jsmfake.PageSize(1))
	f.List(http.MethodGet, f.AdminPath("/v1/orgs"), "data", []any{
		map[string]any{"id": "org-1", "type": "orgs", "attributes": map[string]any{"name": "Acme"}},
		map[string]any{"id": "org-2", "type": "orgs", "attributes": map[string]any{"name": "Acme Labs"}},
	})
	got, err := c.Orgs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != (preflight.Org{ID: "org-2", Name: "Acme Labs"}) {
		t.Fatalf("got %+v", got)
	}
}

// A key created with scopes: the Admin API answers its list of organizations
// with none, and reads the key's own organization by ID.
func scopedKey(t *testing.T) (*jsmfake.Fake, *jsm.Client) {
	t.Helper()
	f, c := fake(t)
	f.List(http.MethodGet, f.AdminPath("/v1/orgs"), "data", []any{})
	f.Answer(http.MethodGet, f.AdminPath("/v1/orgs/org-1"), http.StatusOK, map[string]any{
		"data": map[string]any{"id": "org-1", "type": "orgs", "attributes": map[string]any{"name": "Acme"}},
	})
	return f, c
}

// orgKeyCheck runs the org API key check alone, with c making its calls.
func orgKeyCheck(t *testing.T, c *jsm.Client, orgID string) (preflight.Check, preflight.Report) {
	t.Helper()
	clients := preflight.Placeholders()
	clients.Admin = c
	r, err := preflight.Run(context.Background(), clients, preflight.Input{
		Credentials: credentials.Set{}.With(credentials.OrgAPIKey, "org-key-value-1234"),
		OrgID:       orgID,
		Checks:      []preflight.ID{preflight.OrgKey},
	})
	if err != nil {
		t.Fatal(err)
	}
	check, ok := r.Find(preflight.OrgKey)
	if !ok {
		t.Fatalf("no org key check in %+v", r.Checks)
	}
	return check, r
}

func TestOrgReadsOneOrganizationByID(t *testing.T) {
	f, c := scopedKey(t)
	got, err := c.Org(context.Background(), "org-1")
	if err != nil {
		t.Fatal(err)
	}
	if got != (preflight.Org{ID: "org-1", Name: "Acme"}) {
		t.Fatalf("got %+v", got)
	}
	if r := f.Requests()[0]; r.Method != http.MethodGet || r.Host != jsmfake.APIHost || r.Path != "/admin/v1/orgs/org-1" {
		t.Fatalf("request %+v", r)
	}
}

func TestOrgErrors(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		status int
		want   error
	}{
		"rejected":  {http.StatusUnauthorized, httperr.ErrUnauthorized},
		"forbidden": {http.StatusForbidden, httperr.ErrForbidden},
		"not found": {http.StatusNotFound, httperr.ErrNotFound},
	} {
		f, c := scopedKey(t)
		f.Fail(http.MethodGet, f.AdminPath("/v1/orgs/org-1"), jsmfake.Fault{Status: tc.status})
		if _, err := c.Org(ctx, "org-1"); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}

	// An answer for another organization proves nothing about the one set.
	f, c := scopedKey(t)
	f.Answer(http.MethodGet, f.AdminPath("/v1/orgs/org-1"), http.StatusOK, map[string]any{"data": map[string]any{"id": "org-2"}})
	if _, err := c.Org(ctx, "org-1"); !errors.Is(err, httperr.ErrBadResponse) {
		t.Errorf("another organization's answer: %v", err)
	}

	// An ID that is not one path segment would read some other path.
	f, c = scopedKey(t)
	for _, id := range []string{"", "..", "org-1/users"} {
		if _, err := c.Org(ctx, id); !errors.Is(err, httperr.ErrRefused) {
			t.Errorf("ID %q: %v", id, err)
		}
	}
	if n := len(f.Requests()); n != 0 {
		t.Errorf("%d requests sent for IDs that are not one path segment", n)
	}
}

// The org API key check, with the real client: the list a key with scopes
// gets is empty, and the organization that was set is read by its ID.
func TestTheOrgKeyCheckAcceptsAKeyWithScopes(t *testing.T) {
	f, c := scopedKey(t)
	check, report := orgKeyCheck(t, c, "org-1")
	if check.Status != preflight.OK || !strings.Contains(check.Detail, "works for organization org-1") {
		t.Errorf("check %s %q", check.Status, check.Detail)
	}
	if len(report.Orgs) != 1 || report.Orgs[0] != (preflight.Org{ID: "org-1", Name: "Acme"}) {
		t.Errorf("orgs %+v", report.Orgs)
	}
	var paths []string
	for _, r := range f.Requests() {
		paths = append(paths, r.Method+" "+r.Path)
	}
	if want := []string{"GET /admin/v1/orgs", "GET /admin/v1/orgs/org-1"}; !slices.Equal(paths, want) {
		t.Errorf("requests %v, want %v", paths, want)
	}
}

func TestTheOrgKeyCheckFailsForAnOrganizationAKeyWithScopesCannotRead(t *testing.T) {
	for name, status := range map[string]int{"forbidden": http.StatusForbidden, "not found": http.StatusNotFound} {
		f, c := scopedKey(t)
		f.Fail(http.MethodGet, f.AdminPath("/v1/orgs/org-1"), jsmfake.Fault{Status: status})
		check, report := orgKeyCheck(t, c, "org-1")
		if check.Status != preflight.Failed || check.Detail != "the key cannot manage organization org-1" {
			t.Errorf("%s: check %s %q", name, check.Status, check.Detail)
		}
		if len(report.Orgs) != 0 {
			t.Errorf("%s: orgs %+v", name, report.Orgs)
		}
	}

	// The fake has no organization org-2, so its path answers 404.
	_, c := scopedKey(t)
	if check, _ := orgKeyCheck(t, c, "org-2"); check.Status != preflight.Failed || check.Detail != "the key cannot manage organization org-2" {
		t.Errorf("another organization: check %s %q", check.Status, check.Detail)
	}
}

// A key the Admin API refuses the list may still read the organization that
// was set, so a refused list does not end the check.
func TestTheOrgKeyCheckReadsTheOrganizationWhenTheListIsForbidden(t *testing.T) {
	f, c := scopedKey(t)
	f.Answer(http.MethodGet, f.AdminPath("/v1/orgs"), http.StatusForbidden, map[string]any{"code": 403, "message": "Forbidden"})
	check, report := orgKeyCheck(t, c, "org-1")
	if check.Status != preflight.OK || !strings.Contains(check.Detail, "works for organization org-1") {
		t.Errorf("check %s %q", check.Status, check.Detail)
	}
	if len(report.Orgs) != 1 || report.Orgs[0] != (preflight.Org{ID: "org-1", Name: "Acme"}) {
		t.Errorf("orgs %+v", report.Orgs)
	}

	// Refused both, the key fails for that organization.
	f.Answer(http.MethodGet, f.AdminPath("/v1/orgs/org-1"), http.StatusForbidden, map[string]any{"code": 403, "message": "Forbidden"})
	if check, _ := orgKeyCheck(t, c, "org-1"); check.Status != preflight.Failed || check.Detail != "the key cannot manage organization org-1" {
		t.Errorf("list and organization forbidden: check %s %q", check.Status, check.Detail)
	}

	// With no organization set there is nothing to read.
	before := len(f.Requests())
	check, _ = orgKeyCheck(t, c, "")
	if check.Status != preflight.Failed || !strings.Contains(check.Detail, "pass --org-id") {
		t.Errorf("no organization: check %s %q", check.Status, check.Detail)
	}
	if n := len(f.Requests()) - before; n != 1 {
		t.Errorf("no organization: %d requests, want only the list", n)
	}
}

// An ID that is not one path segment is never sent, and the check says the
// ID is wrong instead of that it could not run.
func TestTheOrgKeyCheckFailsForAnIDThatCannotBeOne(t *testing.T) {
	f, c := scopedKey(t)
	check, _ := orgKeyCheck(t, c, "org-1/users")
	if check.Status != preflight.Failed || !strings.Contains(check.Detail, "org-1/users cannot be an organization ID") {
		t.Errorf("check %s %q", check.Status, check.Detail)
	}
	if n := len(f.Requests()); n != 1 {
		t.Errorf("%d requests, want only the list", n)
	}
}

// Nothing names the organization of a key with scopes but the operator.
func TestTheOrgKeyCheckAsksForTheOrganizationOfAKeyWithScopes(t *testing.T) {
	f, c := scopedKey(t)
	check, _ := orgKeyCheck(t, c, "")
	if check.Status != preflight.Missing || !strings.Contains(check.Detail, "pass --org-id") || !strings.Contains(check.Detail, "key with scopes") {
		t.Errorf("check %s %q", check.Status, check.Detail)
	}
	if n := len(f.Requests()); n != 1 {
		t.Errorf("%d requests, want only the list", n)
	}
}

// A key without scopes lists its organization, and the check asks no more.
func TestTheOrgKeyCheckDoesNotReadAListedOrganizationAgain(t *testing.T) {
	f, c := fake(t)
	f.List(http.MethodGet, f.AdminPath("/v1/orgs"), "data", []any{
		map[string]any{"id": "org-1", "type": "orgs", "attributes": map[string]any{"name": "Acme"}},
	})
	check, _ := orgKeyCheck(t, c, "org-1")
	if check.Status != preflight.OK {
		t.Errorf("check %s %q", check.Status, check.Detail)
	}
	if n := len(f.Requests()); n != 1 {
		t.Errorf("%d requests, want only the list", n)
	}
}

func TestFindUserMatchesTheEmail(t *testing.T) {
	f, c := fake(t)
	path := f.AdminPath("/v2/orgs/org-1/directories/-/users/search")
	f.Answer(http.MethodPost, path, http.StatusOK, map[string]any{"data": []any{
		map[string]any{"accountId": "acc-1", "email": "Operator@Example.com", "accountStatus": "active", "membershipStatus": "active", "platformRoles": []string{"atlassian/org-admin"}},
	}, "links": map[string]any{"next": nil}})

	got, err := c.FindUser(context.Background(), "org-1", credentials.NewSensitive("operator@example.com"))
	if err != nil || got.AccountID != "acc-1" || !got.ActiveOrgAdmin {
		t.Fatalf("got %+v, %v", got, err)
	}
	r := f.Requests()[0]
	if r.Method != http.MethodPost || string(r.Body) != `{"emails":["operator@example.com"],"limit":100,"expand":["platformRoles"]}` {
		t.Fatalf("request %s %s", r.Method, r.Body)
	}
}

func TestFindUserWithoutAMatchIsNotFound(t *testing.T) {
	for name, data := range map[string][]any{
		"empty":         {},
		"another email": {map[string]any{"accountId": "acc-1", "email": "someone@example.com"}},
	} {
		f, c := fake(t)
		f.Answer(http.MethodPost, f.AdminPath("/v2/orgs/org-1/directories/-/users/search"), http.StatusOK, map[string]any{"data": data})
		_, err := c.FindUser(context.Background(), "org-1", credentials.NewSensitive("operator@example.com"))
		if !errors.Is(err, httperr.ErrNotFound) {
			t.Errorf("%s: got %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "operator@") {
			t.Errorf("%s: the error quotes the email: %v", name, err)
		}
	}
}

func TestFindUserRefusesAnOrgIDThatIsNotASegment(t *testing.T) {
	f, c := fake(t)
	if _, err := c.FindUser(context.Background(), "org-1/../x", credentials.NewSensitive("operator@example.com")); !errors.Is(err, httperr.ErrRefused) {
		t.Fatalf("got %v", err)
	}
	if n := len(f.Requests()); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
}

func TestPollIsTheHTTPLayersPoll(t *testing.T) {
	err := jsm.Poll(context.Background(), time.Millisecond, 20*time.Millisecond, func(context.Context) (bool, error) { return false, nil })
	if !errors.Is(err, httperr.ErrUnknownOutcome) {
		t.Fatalf("got %v", err)
	}
	n := 0
	err = jsm.Poll(context.Background(), time.Millisecond, time.Second, func(context.Context) (bool, error) { n++; return n == 3, nil })
	if err != nil || n != 3 {
		t.Fatalf("got %v after %d checks", err, n)
	}
}

func TestFindUserRejectsUnverifiableOperator(t *testing.T) {
	for name, records := range map[string][]map[string]string{
		"missing ID":      {{"email": "operator@example.com"}},
		"conflicting IDs": {{"email": "operator@example.com", "accountId": "a"}, {"email": "operator@example.com", "accountId": "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := fake(t)
			f.Answer(http.MethodPost, f.AdminPath("/v2/orgs/org-1/directories/-/users/search"), 200, map[string]any{"data": records})
			got, err := c.FindUser(context.Background(), "org-1", credentials.NewSensitive("operator@example.com"))
			if got.AccountID != "" || !errors.Is(err, httperr.ErrBadResponse) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}
