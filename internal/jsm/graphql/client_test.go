package graphql_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

const site = "acme.atlassian.net"

func fake(t *testing.T) (*jsmfake.Fake, *graphql.Client) {
	t.Helper()
	f := jsmfake.New(t, jsmfake.Account{
		Site: site, CloudID: "cloud-1", OrgID: "org-1",
		Email: "operator@example.com", Token: "atl-token-value-1234",
	})
	return f, graphql.New(f.Client(), site)
}

const (
	tiersQuery = `query Tiers($cloudId: String!) { devOpsServiceTiers(cloudId: $cloudId) { level } }`
	// create stands for any mutation: the client knows none.
	createMutation = `mutation Create($input: CreateInput!) { createThing(input: $input) { success errors { message extensions { statusCode errorType } } thing { id } } }`
)

type tiers struct {
	Tiers []struct {
		Level int `json:"level"`
	} `json:"devOpsServiceTiers"`
}

type created struct {
	Create struct {
		graphql.Payload
		Thing struct {
			ID string `json:"id"`
		} `json:"thing"`
	} `json:"createThing"`
}

func graphQLRequests(f *jsmfake.Fake) []jsmfake.Request {
	var out []jsmfake.Request
	for _, r := range f.Requests() {
		if r.Path == jsmfake.GraphQLPath {
			out = append(out, r)
		}
	}
	return out
}

func TestAQueryIsSentUnderItsNameToTheSite(t *testing.T) {
	f, c := fake(t)
	var asked jsmfake.GraphQLRequest
	f.GraphQL("devOpsServiceTiers", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		asked = r
		return jsmfake.GraphQLAnswer{Data: []any{map[string]int{"level": 1}, map[string]int{"level": 3}}}
	})

	var got tiers
	if err := c.Query(context.Background(), tiersQuery, map[string]any{"cloudId": "cloud-1"}, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tiers) != 2 || got.Tiers[1].Level != 3 {
		t.Errorf("decoded %+v", got)
	}
	if asked.Name != "Tiers" || asked.Mutation || asked.Variables["cloudId"] != "cloud-1" {
		t.Errorf("the API was asked %+v", asked)
	}
	reqs := graphQLRequests(f)
	if len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Host != site {
		t.Fatalf("requests: %+v", reqs)
	}
	var body struct {
		OperationName string `json:"operationName"`
	}
	if err := json.Unmarshal(reqs[0].Body, &body); err != nil || body.OperationName != "Tiers" {
		t.Errorf("the body names the operation %q (%v)", body.OperationName, err)
	}
}

func TestADocumentThatIsNotWhatTheCallSaysIsNeverSent(t *testing.T) {
	f, c := fake(t)
	ctx := context.Background()
	for _, doc := range []string{
		`{ devOpsServiceTiers(cloudId: "cloud-1") { level } }`,
		`query { devOpsServiceTiers(cloudId: "cloud-1") { level } }`,
		`query($cloudId: String!) { devOpsServiceTiers(cloudId: $cloudId) { level } }`,
		createMutation,
		``,
	} {
		if err := c.Query(ctx, doc, nil, nil); !errors.Is(err, httperr.ErrRefused) {
			t.Errorf("Query(%q): %v", doc, err)
		}
	}
	// A change sent as a query would be sent again after a failure.
	for _, doc := range []string{tiersQuery, `mutation { createThing { success } }`} {
		if _, err := c.Mutate(ctx, doc, nil, nil); !errors.Is(err, httperr.ErrRefused) {
			t.Errorf("Mutate(%q): %v", doc, err)
		}
	}
	if n := len(f.Requests()); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
}

func TestAnErrorInTheAnswerIsAnErrorOfItsStatusKind(t *testing.T) {
	cases := []struct {
		name     string
		statuses []int
		read     error
		write    error
	}{
		{"rejected credential", []int{401}, httperr.ErrUnauthorized, httperr.ErrUnauthorized},
		{"not allowed", []int{403}, httperr.ErrForbidden, httperr.ErrForbidden},
		{"no such object", []int{404}, httperr.ErrNotFound, httperr.ErrNotFound},
		{"invalid", []int{400}, httperr.ErrInvalid, httperr.ErrInvalid},
		{"rate limit behind the API", []int{429}, httperr.ErrUnavailable, httperr.ErrUnavailable},
		{"failure behind the API", []int{502}, httperr.ErrUnavailable, httperr.ErrUnknownOutcome},
		{"no status", []int{0}, httperr.ErrBadResponse, httperr.ErrUnknownOutcome},
		{"a refusal, then a failure behind the API", []int{400, 500}, httperr.ErrInvalid, httperr.ErrUnknownOutcome},
	}
	for _, tc := range cases {
		f, c := fake(t)
		answer := func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
			var a jsmfake.GraphQLAnswer
			for _, s := range tc.statuses {
				a.Errors = append(a.Errors, jsmfake.GraphQLError(fmt.Sprintf("the gateway says no (%d)", s), s, "SomeClassification"))
			}
			return a
		}
		f.GraphQL("devOpsServiceTiers", answer)
		f.GraphQL("createThing", answer)

		err := c.Query(context.Background(), tiersQuery, map[string]any{"cloudId": "cloud-1"}, new(tiers))
		if !errors.Is(err, tc.read) || !strings.Contains(err.Error(), "the gateway says no") || !strings.Contains(err.Error(), "Tiers") {
			t.Errorf("%s: a query got %v, want %v with the operation and the API's reason", tc.name, err, tc.read)
		}
		_, err = c.Mutate(context.Background(), createMutation, nil, new(created))
		if !errors.Is(err, tc.write) {
			t.Errorf("%s: a mutation got %v, want %v", tc.name, err, tc.write)
		}
	}
}

func TestDataBesideAnErrorIsNotTakenForTheWholeAnswer(t *testing.T) {
	f, c := fake(t)
	f.GraphQL("devOpsServiceTiers", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: []any{map[string]int{"level": 1}},
			Errors: []any{jsmfake.GraphQLError("one tier could not be read", 500, "UpstreamFailure")}}
	})
	var got tiers
	if err := c.Query(context.Background(), tiersQuery, map[string]any{"cloudId": "cloud-1"}, &got); !errors.Is(err, httperr.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
	if len(got.Tiers) != 0 {
		t.Errorf("the partial data was decoded: %+v", got)
	}
}

func TestAQueryIsSentAgainAfterAFailureAndAMutationIsNot(t *testing.T) {
	f, c := fake(t)
	ctx := context.Background()
	f.GraphQL("devOpsServiceTiers", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: []any{}}
	})
	creates := 0
	f.GraphQL("createThing", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		creates++
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "thing": map[string]string{"id": "thing-1"}}}
	})

	f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusBadGateway})
	if err := c.Query(ctx, tiersQuery, map[string]any{"cloudId": "cloud-1"}, new(tiers)); err != nil {
		t.Fatalf("a query after a 502: %v", err)
	}
	if n := len(graphQLRequests(f)); n != 2 {
		t.Fatalf("the query was sent %d times, want 2", n)
	}

	f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusBadGateway})
	if _, err := c.Mutate(ctx, createMutation, nil, new(created)); !errors.Is(err, httperr.ErrUnknownOutcome) {
		t.Fatalf("a mutation answered 502: %v", err)
	}
	if n := len(graphQLRequests(f)); n != 3 || creates != 0 {
		t.Fatalf("after the 502 there are %d requests and %d creates, want 3 and 0", n, creates)
	}

	// A 429 is the gateway refusing the whole request before it acts on it.
	f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"0"}}})
	var got created
	res, err := c.Mutate(ctx, createMutation, nil, &got)
	if err != nil || got.Create.Err() != nil || got.Create.Thing.ID != "thing-1" || res.Status != http.StatusOK {
		t.Fatalf("a mutation after a 429: %+v, %+v, %v", got, res, err)
	}
	if n := len(graphQLRequests(f)); n != 5 || creates != 1 {
		t.Fatalf("after the 429 there are %d requests and %d creates, want 5 and 1", n, creates)
	}
}

func TestAMutationWithoutAPayloadIsAnUnknownOutcome(t *testing.T) {
	f, c := fake(t)
	f.GraphQL("createThing", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer { return jsmfake.GraphQLAnswer{} })
	if _, err := c.Mutate(context.Background(), createMutation, nil, new(created)); !errors.Is(err, httperr.ErrUnknownOutcome) {
		t.Fatalf("got %v", err)
	}
	f.GraphQL("devOpsServiceTiers", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: "not a list"}
	})
	if err := c.Query(context.Background(), tiersQuery, map[string]any{"cloudId": "cloud-1"}, new(tiers)); !errors.Is(err, httperr.ErrBadResponse) {
		t.Fatalf("a query whose data has another shape: %v", err)
	}
}

func TestAPayloadSaysWhyAMutationDidNotTakeEffect(t *testing.T) {
	payload := func(success bool, errs ...map[string]any) graphql.Payload {
		raw, err := json.Marshal(map[string]any{"success": success, "errors": errs})
		if err != nil {
			t.Fatal(err)
		}
		var p graphql.Payload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	reason := func(message, errorType string, status int) map[string]any {
		ext := map[string]any{}
		if errorType != "" {
			ext["errorType"] = errorType
		}
		if status != 0 {
			ext["statusCode"] = status
		}
		return map[string]any{"message": message, "extensions": ext}
	}
	if err := payload(true, reason("ignored", "", 500)).Err(); err != nil {
		t.Errorf("a mutation that took effect: %v", err)
	}
	cases := []struct {
		name string
		p    graphql.Payload
		want error
		text string
	}{
		{"a reason without a status", payload(false, reason("A service can be related to no more than one team.", "", 0)), httperr.ErrInvalid, "no more than one team"},
		{"a reason with its type", payload(false, reason("Name is too long", "AssetsBadRequestException", 400)), httperr.ErrInvalid, "Name is too long (AssetsBadRequestException)"},
		{"not allowed", payload(false, reason("no", "", 403)), httperr.ErrForbidden, "no"},
		{"a conflict", payload(false, reason("taken", "", 409)), httperr.ErrConflict, "taken"},
		{"a failure behind the API", payload(false, reason("bad input", "", 400), reason("upstream", "", 503)), httperr.ErrUnknownOutcome, "upstream"},
		{"no reason at all", payload(false), httperr.ErrInvalid, "the API gave no reason"},
	}
	for _, tc := range cases {
		err := tc.p.Err()
		if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: got %v, want %v with %q", tc.name, err, tc.want, tc.text)
		}
	}
}

const teamsQuery = `query Teams($cloudId: ID!, $first: Int!, $after: String) {
	opsgenie { allOpsgenieTeams(cloudId: $cloudId, first: $first, after: $after) { edges { node { id } } pageInfo { hasNextPage endCursor } } }
}`

type teamsData struct {
	Opsgenie struct {
		Teams *graphql.Connection[team] `json:"allOpsgenieTeams"`
	} `json:"opsgenie"`
}

type team struct {
	ID string `json:"id"`
}

func teamsOf(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = team{ID: fmt.Sprintf("team-%03d", i)}
	}
	return out
}

func listTeams(c *graphql.Client, first int) ([]team, error) {
	return graphql.List(context.Background(), c, teamsQuery, map[string]any{"cloudId": "cloud-1", "first": first},
		func(d *teamsData) *graphql.Connection[team] { return d.Opsgenie.Teams })
}

func TestListFollowsTheCursorsWhateverSizeThePagesHave(t *testing.T) {
	f, c := fake(t)
	f.GraphQL("opsgenie", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"allOpsgenieTeams": f.Connection(r, teamsOf(250))}}
	})
	// The API cuts a page of 500 to its own size without saying so.
	got, err := listTeams(c, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 250 || got[0].ID != "team-000" || got[249].ID != "team-249" {
		t.Fatalf("read %d teams", len(got))
	}
	if n := len(graphQLRequests(f)); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
	if _, err := graphql.List(context.Background(), c, teamsQuery, map[string]any{"after": "c5"},
		func(d *teamsData) *graphql.Connection[team] { return d.Opsgenie.Teams }); !errors.Is(err, httperr.ErrRefused) {
		t.Errorf("a caller's own cursor: %v", err)
	}
}

func TestListNeverTakesAPartOfAListForAllOfIt(t *testing.T) {
	page := func(items []any, hasNext bool, cursor any) map[string]any {
		edges := make([]any, len(items))
		for i, item := range items {
			edges[i] = map[string]any{"node": item}
		}
		return map[string]any{"allOpsgenieTeams": map[string]any{"edges": edges, "pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": cursor}}}
	}
	cases := []struct {
		name  string
		pages []any
		read  int
	}{
		{"a list that goes on from where the page started", []any{page(teamsOf(2), true, "c2"), page(teamsOf(2), true, "c2")}, 4},
		{"a list that goes on without a cursor", []any{page(teamsOf(2), true, nil)}, 2},
		{"an empty page that says the list goes on", []any{page(nil, true, "c0")}, 0},
		{"an item without its object", []any{page([]any{team{ID: "team-000"}, nil}, false, nil)}, 1},
		{"no list at all", []any{map[string]any{"allOpsgenieTeams": nil}}, 0},
	}
	for _, tc := range cases {
		f, c := fake(t)
		n := 0
		f.GraphQL("opsgenie", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
			n++
			return jsmfake.GraphQLAnswer{Data: tc.pages[min(n, len(tc.pages))-1]}
		})
		got, err := listTeams(c, 2)
		if !errors.Is(err, httperr.ErrBadResponse) || len(got) != tc.read {
			t.Errorf("%s: read %d teams with %v, want %d and a bad response", tc.name, len(got), err, tc.read)
		}
	}

	// A page that fails comes back with what was read before it.
	f, c := fake(t)
	f.GraphQL("opsgenie", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		if r.Variables["after"] != nil {
			return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("not allowed", 403, "Forbidden")}}
		}
		return jsmfake.GraphQLAnswer{Data: map[string]any{"allOpsgenieTeams": f.Connection(r, teamsOf(5))}}
	})
	got, err := listTeams(c, 2)
	if !errors.Is(err, httperr.ErrForbidden) || len(got) != 2 {
		t.Errorf("a second page that fails: read %d teams with %v", len(got), err)
	}
}
