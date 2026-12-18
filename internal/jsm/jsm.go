// Package jsm makes the Atlassian calls the CLI itself needs: the site's
// tenant_info, and the pre-flight checks' calls to JSM Operations and the
// Admin API. Client implements preflight.Atlassian and preflight.Admin. The
// clients for every other call are its subpackages: ops (JSM Operations),
// teams (the Teams REST API), admin (the Admin API), jira (the Jira REST API)
// and graphql (the GraphQL API), through which the migration's steps call the
// paths they define and send the documents they write.
package jsm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/admin"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/internal/rest"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/jira"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
)

// httpDate is the format of the Date header. The HTTP package's parser cannot
// be used here, because only the HTTP layer imports the network stack.
const httpDate = "Mon, 02 Jan 2006 15:04:05 GMT"

// Client makes the pre-flight calls to the site, JSM Operations and the
// Admin API. It is safe for concurrent use.
type Client struct{ h *httpx.Client }

// New returns a Client that sends its calls through h, which holds the
// credentials.
func New(h *httpx.Client) *Client { return &Client{h: h} }

var (
	_ preflight.Atlassian = (*Client)(nil)
	_ preflight.Admin     = (*Client)(nil)
)

// TenantInfo looks the site's cloudId up with GET https://<site>/_edge/tenant_info,
// which needs no credential, and reads the site's clock from the answer's
// Date header. A Date header that is missing or unreadable leaves
// Tenant.ServerTime zero, which the clock check reports as not checked.
func (c *Client) TenantInfo(ctx context.Context, site string) (preflight.Tenant, error) {
	var answer struct {
		CloudID string `json:"cloudId"`
	}
	resp, err := c.h.DoJSON(ctx, httpx.Request{Family: httpx.SiteAnonymous, Site: site, Path: "/_edge/tenant_info"}, &answer)
	if err != nil {
		return preflight.Tenant{}, err
	}
	if rest.CheckSegment("cloudId", answer.CloudID) != nil {
		return preflight.Tenant{}, fmt.Errorf("jsm: tenant_info: %w: the answer gave no cloudId that can be used", httperr.ErrBadResponse)
	}
	t := preflight.Tenant{CloudID: answer.CloudID}
	if d, err := time.Parse(httpDate, resp.Header("Date")); err == nil {
		t.ServerTime = d
	}
	return t, nil
}

// CheckAccess reads the site's JSM Operations teams (GET /v1/teams), the
// cheapest call that proves the Atlassian email and API token work there.
// The answer's shape is not read: the API answers a bare array where its
// documentation gives an object, and only the status matters here.
func (c *Client) CheckAccess(ctx context.Context, cloudID string) error {
	var teams json.RawMessage
	return ops.New(c.h, cloudID).Get(ctx, "/v1/teams", nil, &teams)
}

// CurrentAccountID reads the owner of the personal API token.
func (c *Client) CurrentAccountID(ctx context.Context, cloudID, site string) (string, error) {
	return jira.CurrentAccountID(ctx, c.h, cloudID, site)
}

// The reads the services step makes through the site's GraphQL API, cut to
// one item each: enough to learn whether the credential may make them. The
// API closes some of its fields to some kinds of credential, so each probe
// selects every field the step's own document selects (servicesQuery and
// opsTeamsQuery in internal/services): a probe that asked for less would
// pass where the step's read is refused.
const (
	servicesProbe = `query ServicesProbe($cloudId: String!) {
	devOpsServices(cloudId: $cloudId, first: 1) {
		edges { node { id name opsgenieTeamRelationship { opsgenieTeam { id url } } } }
		pageInfo { hasNextPage endCursor }
	}
}`
	opsTeamsProbe = `query OpsgenieTeamsProbe($cloudId: ID!) {
	opsgenie {
		allOpsgenieTeams(cloudId: $cloudId, first: 1) {
			edges { node { id url } }
			pageInfo { hasNextPage endCursor }
		}
	}
}`
)

// probed is what the two probes answer: the lists the step reads. A list
// the site answers null for is no list the step can read.
type probed struct {
	Services *json.RawMessage `json:"devOpsServices"`
	Opsgenie *struct {
		Teams *json.RawMessage `json:"allOpsgenieTeams"`
	} `json:"opsgenie"`
}

// HasAPI reports whether the site has one of the public APIs the steps need.
// For services it makes the two reads above on site, and an error says which
// one the API refused. Global escalations are checked by listing one (GET
// /v1/escalations): a site without the API answers 404, and a 402 is read
// the same way. A JSM Free site can answer the list and refuse only the
// create, so preflight asks the stated plan first. The user notifications
// API is still being built and is not public yet, so HasAPI makes no call
// for it and reports it as missing; when it ships, its check goes here.
func (c *Client) HasAPI(ctx context.Context, cloudID, site string, api preflight.API) (bool, error) {
	switch api {
	case preflight.ServicesAPI:
		g := graphql.New(c.h, site)
		for _, probe := range []struct {
			name, document string
			listed         func(probed) bool
		}{
			{"ServicesProbe", servicesProbe, func(d probed) bool { return d.Services != nil }},
			{"OpsgenieTeamsProbe", opsTeamsProbe, func(d probed) bool { return d.Opsgenie != nil && d.Opsgenie.Teams != nil }},
		} {
			var data probed
			if err := g.Query(ctx, probe.document, map[string]any{"cloudId": cloudID}, &data); err != nil {
				return false, err
			}
			if !probe.listed(data) {
				return false, fmt.Errorf("graphql: %s: %w: the answer holds no list", probe.name, httperr.ErrBadResponse)
			}
		}
		return true, nil
	case preflight.UserNotificationsAPI:
		return false, nil
	case preflight.GlobalEscalationsAPI:
		// Only the status matters, so the smallest page is asked for and
		// its shape is not read.
		var page json.RawMessage
		err := ops.New(c.h, cloudID).Get(ctx, "/v1/escalations", url.Values{"offset": {"0"}, "size": {"1"}}, &page)
		if errors.Is(err, httperr.ErrNotFound) || errors.Is(err, httperr.ErrNotInPlan) {
			return false, nil
		}
		return err == nil, err
	}
	return false, fmt.Errorf("jsm: %w: unknown API %q", httperr.ErrRefused, api)
}

// Orgs lists the organizations the org API key can manage (GET
// /admin/v1/orgs). The list is empty for a key created with scopes.
func (c *Client) Orgs(ctx context.Context) ([]preflight.Org, error) {
	type org struct {
		ID         string `json:"id"`
		Attributes struct {
			Name string `json:"name"`
		} `json:"attributes"`
	}
	items, err := admin.List[org](ctx, admin.New(c.h), admin.ListRequest{Path: "/v1/orgs", Key: "data"})
	if err != nil {
		return nil, err
	}
	out := make([]preflight.Org, len(items))
	for i, o := range items {
		out[i] = preflight.Org{ID: o.ID, Name: o.Attributes.Name}
	}
	return out, nil
}

// Org reads one organization by its ID (GET /admin/v1/orgs/<orgId>). A key
// created with scopes can read its organization this way, although Orgs
// lists nothing for it. An answer that names another organization is not
// taken as this one.
func (c *Client) Org(ctx context.Context, orgID string) (preflight.Org, error) {
	path, err := rest.Segment("/v1/orgs", "organization ID", orgID)
	if err != nil {
		return preflight.Org{}, err
	}
	var answer struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := admin.New(c.h).Get(ctx, path, nil, &answer); err != nil {
		return preflight.Org{}, err
	}
	if answer.Data.ID != orgID {
		return preflight.Org{}, fmt.Errorf("jsm: organization: %w: the answer is not for the organization asked for", httperr.ErrBadResponse)
	}
	return preflight.Org{ID: answer.Data.ID, Name: answer.Data.Attributes.Name}, nil
}

// FindUser looks up the account with email in the organization's directories
// with the Admin API's exact-email search. It returns an error wrapping
// httperr.ErrNotFound when the organization has no such account. Neither the
// error nor the request's log line holds the email.
func (c *Client) FindUser(ctx context.Context, orgID string, email credentials.Sensitive) (preflight.Account, error) {
	matches, err := admin.New(c.h).FindUsers(ctx, orgID, []credentials.Sensitive{email})
	if err != nil {
		return preflight.Account{}, err
	}
	match := matches[0]
	if match.Incomplete {
		return preflight.Account{}, fmt.Errorf("jsm: user search: %w: incomplete directory record for the operator", httperr.ErrBadResponse)
	}
	if match.Ambiguous {
		return preflight.Account{}, fmt.Errorf("jsm: user search: %w: conflicting directory records for the operator", httperr.ErrBadResponse)
	}
	if match.AccountID == "" {
		return preflight.Account{}, fmt.Errorf("jsm: user search: %w: the organization has no account with that email", httperr.ErrNotFound)
	}
	return preflight.Account{AccountID: match.AccountID, ActiveOrgAdmin: match.Active() && match.OrgAdmin}, nil
}

// Poll calls check every interval until it reports done or fails, for the
// asynchronous calls such as alert creation. When timeout passes first, the
// error wraps httperr.ErrUnknownOutcome, because the operation was accepted
// but whether it finished is not known. check gets a context that ends at the
// timeout. The steps that poll cannot import the HTTP layer, so it is
// offered here.
func Poll(ctx context.Context, interval, timeout time.Duration, check func(context.Context) (done bool, err error)) error {
	return httpx.Poll(ctx, interval, timeout, check)
}
