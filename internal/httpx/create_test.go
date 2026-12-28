package httpx_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
)

// The header and its values are spelled out in these tests, and not taken
// from the package, because the APIs' logs are searched for them: changing
// either here changes what is counted there.
const createHeader = "X-JSM-Ops-Migrator-Create"

const acme = "acme.atlassian.net"

// creates are the requests that create a resource, one of each kind, as the
// API clients build them.
var creates = []struct {
	kind httpx.CreateKind
	want string
	req  httpx.Request
}{
	{httpx.CreateTeam, "team", httpx.Request{Family: httpx.Site, Site: acme, Path: "/gateway/api/public/teams/v1/org/o1/teams"}},
	{httpx.CreateSchedule, "schedule", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/schedules"}},
	{httpx.CreateScheduleRotation, "schedule_rotation", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/schedules/s1/rotations"}},
	{httpx.CreateScheduleOverride, "schedule_override", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/schedules/s1/overrides"}},
	{httpx.CreateEscalationPolicy, "escalation_policy", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/escalations"}},
	{httpx.CreateEscalationPolicy, "escalation_policy", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/teams/t1/escalations"}},
	{httpx.CreateContact, "contact", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/users/contacts"}},
	{httpx.CreateNotificationRule, "notification_rule", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/notification-rules"}},
	{httpx.CreateService, "service", httpx.Request{Family: httpx.Site, Site: acme, Path: "/gateway/api/graphql"}},
}

// kinds records what each request that reached the server carried in the
// create header: one entry per request, its values joined, empty for none.
type kinds struct {
	mu  sync.Mutex
	got []string
}

func (k *kinds) answer(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		k.mu.Lock()
		k.got = append(k.got, strings.Join(r.Header.Values(createHeader), ","))
		n := len(k.got)
		k.mu.Unlock()
		status := status
		if status == 0 {
			// A rate limit first, then the create.
			status = http.StatusCreated
			if n == 1 {
				status = http.StatusTooManyRequests
			}
		}
		w.WriteHeader(status)
		if status < 300 {
			ok(w, r)
		}
	}
}

func TestACreateNamesItsKind(t *testing.T) {
	if httpx.CreateHeader != createHeader {
		t.Fatalf("the create header is %q, want %q", httpx.CreateHeader, createHeader)
	}
	for _, c := range creates {
		var k kinds
		client, _, _ := serve(t, httpx.Config{}, k.answer(http.StatusCreated))
		req := c.req
		req.Method, req.Body, req.Create = httpx.MethodPost, map[string]string{"name": "x"}, c.kind
		if _, err := client.Do(context.Background(), req); err != nil {
			t.Errorf("%s: %v", c.want, err)
			continue
		}
		if len(k.got) != 1 || k.got[0] != c.want {
			t.Errorf("%s %s: the requests named %q, want one that names %q", c.want, req.Path, k.got, c.want)
		}
	}
}

// TestOtherRequestsNameNoCreateKind: a request that names no kind carries no
// header, whatever its method, so nothing but a create is counted as one.
func TestOtherRequestsNameNoCreateKind(t *testing.T) {
	post := httpx.MethodPost
	cases := []struct {
		name string
		req  httpx.Request
	}{
		{"a PagerDuty read", httpx.Request{Family: httpx.PagerDuty, Path: "/users"}},
		{"a JSM Operations read", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/schedules"}},
		{"a site read", httpx.Request{Family: httpx.Site, Site: acme, Path: "/rest/api/3/myself"}},
		{"tenant_info", httpx.Request{Family: httpx.SiteAnonymous, Site: acme, Path: "/_edge/tenant_info"}},
		{"an Admin read", httpx.Request{Family: httpx.Admin, Path: "/admin/v1/orgs"}},
		{"a search sent as a POST", httpx.Request{Family: httpx.Admin, Method: post, Path: "/admin/v1/orgs/o1/users/search", Idempotent: true}},
		{"a GraphQL query", httpx.Request{Family: httpx.Site, Site: acme, Method: post, Path: "/gateway/api/graphql", Idempotent: true}},
		{"a member batch", httpx.Request{Family: httpx.Site, Site: acme, Method: post, Path: "/gateway/api/public/teams/v1/org/o1/teams/t1/members/add"}},
		{"a role assignment", httpx.Request{Family: httpx.JSMOps, Method: post, Path: "/jsm/ops/api/c1/v1/roles/assign"}},
		{"an enablement", httpx.Request{Family: httpx.JSMOps, Method: post, Path: "/jsm/ops/api/c1/v1/teams/t1/enable-ops"}},
		{"an invitation", httpx.Request{Family: httpx.Admin, Method: post, Path: "/admin/v2/orgs/o1/users/invite"}},
		{"a GraphQL mutation that creates nothing", httpx.Request{Family: httpx.Site, Site: acme, Method: post, Path: "/gateway/api/graphql"}},
		{"an activation", httpx.Request{Family: httpx.JSMOps, Method: httpx.MethodPatch, Path: "/jsm/ops/api/c1/v1/schedules/s1"}},
		{"a replacement", httpx.Request{Family: httpx.JSMOps, Method: httpx.MethodPut, Path: "/jsm/ops/api/c1/v1/schedules/s1", Idempotent: true}},
		{"a delete", httpx.Request{Family: httpx.JSMOps, Method: httpx.MethodDelete, Path: "/jsm/ops/api/c1/v1/schedules/s1"}},
	}
	for _, c := range cases {
		var k kinds
		client, _, _ := serve(t, httpx.Config{}, k.answer(http.StatusOK))
		if _, err := client.Do(context.Background(), c.req); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if len(k.got) != 1 || k.got[0] != "" {
			t.Errorf("%s: the requests named %q, want one that names no kind", c.name, k.got)
		}
	}
}

// TestACreateKindThatDoesNotBelongIsNeverSent: the API counts every answered
// request that names a kind, so a kind on anything but its own create is
// refused before the request leaves.
func TestACreateKindThatDoesNotBelongIsNeverSent(t *testing.T) {
	post := httpx.MethodPost
	cases := []struct {
		name string
		req  httpx.Request
	}{
		{"a kind the CLI does not know", httpx.Request{Family: httpx.JSMOps, Method: post, Path: "/jsm/ops/api/c1/v1/schedules", Create: "invitation"}},
		{"a kind that is not one word", httpx.Request{Family: httpx.JSMOps, Method: post, Path: "/jsm/ops/api/c1/v1/schedules", Create: "schedule\r\nX-Other: 1"}},
		{"a schedule on a site", httpx.Request{Family: httpx.Site, Site: acme, Method: post, Path: "/rest/api/3/x", Create: httpx.CreateSchedule}},
		{"a service on JSM Operations", httpx.Request{Family: httpx.JSMOps, Method: post, Path: "/jsm/ops/api/c1/v1/x", Create: httpx.CreateService}},
		{"a team on the Admin API", httpx.Request{Family: httpx.Admin, Method: post, Path: "/admin/v1/orgs/o1/x", Create: httpx.CreateTeam}},
		{"a contact through the Jira gateway", httpx.Request{Family: httpx.JiraGateway, Method: post, Path: "/ex/jira/c1/rest/api/3/x", Create: httpx.CreateContact}},
		{"a kind on a PagerDuty read", httpx.Request{Family: httpx.PagerDuty, Path: "/schedules", Create: httpx.CreateSchedule}},
		{"a kind on a read", httpx.Request{Family: httpx.JSMOps, Path: "/jsm/ops/api/c1/v1/schedules", Create: httpx.CreateSchedule}},
		{"a kind on a search sent as a POST", httpx.Request{Family: httpx.JSMOps, Method: post, Path: "/jsm/ops/api/c1/v1/schedules", Idempotent: true, Create: httpx.CreateSchedule}},
		{"a kind on a GraphQL query", httpx.Request{Family: httpx.Site, Site: acme, Method: post, Path: "/gateway/api/graphql", Idempotent: true, Create: httpx.CreateService}},
		{"a kind on an update", httpx.Request{Family: httpx.JSMOps, Method: httpx.MethodPatch, Path: "/jsm/ops/api/c1/v1/notification-rules/r1", Create: httpx.CreateNotificationRule}},
		{"a kind on a replacement", httpx.Request{Family: httpx.JSMOps, Method: httpx.MethodPut, Path: "/jsm/ops/api/c1/v1/schedules/s1", Create: httpx.CreateSchedule}},
		{"a kind on a delete", httpx.Request{Family: httpx.JSMOps, Method: httpx.MethodDelete, Path: "/jsm/ops/api/c1/v1/schedules/s1", Create: httpx.CreateSchedule}},
	}
	for _, c := range cases {
		client, router, _ := serve(t, httpx.Config{}, ok)
		_, err := client.Do(context.Background(), c.req)
		if !errors.Is(err, httperr.ErrRefused) {
			t.Errorf("%s: got %v, want ErrRefused", c.name, err)
		}
		if n := len(router.Requests()); n != 0 {
			t.Errorf("%s: %d requests reached the transport", c.name, n)
		}
	}
}

// TestACreateSentAgainNamesItsKindOnEveryAttempt: a rate limit refuses a
// create without acting on it, so the create is sent again. Each attempt
// names the kind, and the API counts the one it answers with a success.
func TestACreateSentAgainNamesItsKindOnEveryAttempt(t *testing.T) {
	var k kinds
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, _, _ := serve(t, httpx.Config{Logger: logger}, k.answer(0))
	resp, err := client.Do(context.Background(), httpx.Request{
		Family: httpx.JSMOps, Method: httpx.MethodPost, Path: "/jsm/ops/api/c1/v1/schedules", Create: httpx.CreateSchedule,
	})
	if err != nil || resp.Status != http.StatusCreated {
		t.Fatalf("got %+v, %v", resp, err)
	}
	if len(k.got) != 2 || k.got[0] != "schedule" || k.got[1] != "schedule" {
		t.Errorf("the attempts named %q, want schedule on both", k.got)
	}
	// The debug line of each attempt names the kind beside the status, so an
	// operator can find the one the API counted.
	out := buf.String()
	if strings.Count(out, "create=schedule") != 2 || !strings.Contains(out, "status=429 create=schedule") || !strings.Contains(out, "status=201 create=schedule") {
		t.Errorf("the log does not name the kind on both attempts: %s", out)
	}
}

// TestACreateThatFailedIsSentOnceWithItsKind: the kind does not change how a
// create is judged. One the API rejects, and one whose outcome is unknown,
// are sent once, so the kind is never repeated for a create that was not
// made again.
func TestACreateThatFailedIsSentOnceWithItsKind(t *testing.T) {
	for status, want := range map[int]error{
		http.StatusUnprocessableEntity: httperr.ErrInvalid,
		http.StatusConflict:            httperr.ErrConflict,
		http.StatusBadGateway:          httperr.ErrUnknownOutcome,
	} {
		var k kinds
		client, _, _ := serve(t, httpx.Config{}, k.answer(status))
		_, err := client.Do(context.Background(), httpx.Request{
			Family: httpx.JSMOps, Method: httpx.MethodPost, Path: "/jsm/ops/api/c1/v1/escalations", Create: httpx.CreateEscalationPolicy,
		})
		if !errors.Is(err, want) {
			t.Errorf("answered %d: got %v, want %v", status, err, want)
		}
		if len(k.got) != 1 || k.got[0] != "escalation_policy" {
			t.Errorf("answered %d: the requests named %q, want one escalation_policy", status, k.got)
		}
	}
}
