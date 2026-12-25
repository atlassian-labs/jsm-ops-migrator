package graphql_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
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

// cutOff answers every request with a 200 whose body ends in an error after
// its first bytes, as the body of an answer does when the connection breaks.
type cutOff struct{}

func (cutOff) RoundTrip(r *http.Request) (*http.Response, error) {
	body := io.MultiReader(strings.NewReader(`{"data":{"createThing":{"succ`), iotest.ErrReader(io.ErrUnexpectedEOF))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Request-Id": {"req-1"}}, Body: io.NopCloser(body), Request: r}, nil
}

// The API answers 200 to a mutation it refused too. A caller that journals
// its calls takes a 2xx status handed on with an unknown outcome for the
// receipt of a write that was made, as it is for a REST call, and then never
// lets the operator leave the call to a new plan. So a mutation's answer that
// cannot be read carries no status, in the error or in the result. It keeps
// the request ID, which is what finds the call in the API's logs.
func TestAMutationAnswerThatCannotBeReadIsNoReceipt(t *testing.T) {
	ctx := context.Background()
	raw := func(body string) func(*jsmfake.Fake) *graphql.Client {
		return func(f *jsmfake.Fake) *graphql.Client {
			f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusOK, Header: http.Header{"X-Request-Id": {"req-1"}}, Raw: []byte(body)})
			return graphql.New(f.Client(), site)
		}
	}
	for _, tc := range []struct {
		name   string
		client func(*jsmfake.Fake) *graphql.Client
		// decoded says that the body was JSON of the answer's shape, so the
		// error is the client's own and not one of the call.
		decoded bool
	}{
		// The body breaks off before the HTTP layer has an answer to hand
		// on, so the request ID reaches the result only through the error.
		{"cut off while it is read", func(f *jsmfake.Fake) *graphql.Client {
			cfg := f.Config()
			cfg.Transport = cutOff{}
			h, err := httpx.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			return graphql.New(h, site)
		}, false},
		{"ends before its end", raw(`{"data":{"createThing":{"success":true,"thing":{"id":"thi`), false},
		{"not JSON", raw("<html>Bad gateway</html>"), false},
		{"another shape", raw(`{"data":{"createThing":{"success":true}},"errors":"none"}`), false},
		// JSON that decodes and still holds no payload to read.
		{"null", raw(`null`), true},
		{"an empty object", raw(`{}`), true},
		{"no data", raw(`{"data":null}`), true},
		{"data without a field", raw(`{"data":{}}`), true},
		{"data that is no object", raw(`{"data":[1,2]}`), true},
		{"a null payload", raw(`{"data":{"createThing":null}}`), true},
		{"a payload of another type", raw(`{"data":{"createThing":"made"}}`), true},
	} {
		f, _ := fake(t)
		res, err := tc.client(f).Mutate(ctx, createMutation, nil, new(created))
		if !errors.Is(err, httperr.ErrUnknownOutcome) {
			t.Errorf("%s: got %v, want an unknown outcome", tc.name, err)
			continue
		}
		if res.Status != 0 || res.RequestID != "req-1" {
			t.Errorf("%s: the result is %+v, want request req-1 without a status", tc.name, res)
		}
		var answered *httperr.Error
		if ofCall := errors.As(err, &answered); ofCall == tc.decoded {
			t.Errorf("%s: got %v, an error of the call: %t, want %t", tc.name, err, ofCall, !tc.decoded)
			continue
		}
		if tc.decoded {
			continue
		}
		if answered.Status != 0 || strings.Contains(err.Error(), ": 200:") {
			t.Errorf("%s: the status was handed on: %d in the error, %v", tc.name, answered.Status, err)
		}
		if answered.RequestID != "req-1" || answered.Path != jsmfake.GraphQLPath {
			t.Errorf("%s: the error names request %q of %q", tc.name, answered.RequestID, answered.Path)
		}
	}

	// Only a 2xx status can pass for a receipt, so only that one is left
	// out: what the API answered a mutation it failed stays in the error.
	f, c := fake(t)
	f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusInternalServerError})
	_, err := c.Mutate(ctx, createMutation, nil, new(created))
	var answered *httperr.Error
	if !errors.Is(err, httperr.ErrUnknownOutcome) || !errors.As(err, &answered) || answered.Status != http.StatusInternalServerError {
		t.Errorf("a mutation answered 500: %v", err)
	}

	// A query made nothing, so its answer is a read that failed, as before.
	f, c = fake(t)
	f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusOK, Raw: []byte("<html>Bad gateway</html>")})
	err = c.Query(ctx, tiersQuery, map[string]any{"cloudId": "cloud-1"}, new(tiers))
	if !errors.Is(err, httperr.ErrBadResponse) || !errors.As(err, &answered) || answered.Status != http.StatusOK {
		t.Errorf("a query whose answer cannot be read: %v", err)
	}
}

func TestAMutationThatRanIsNeverReportedAsRefused(t *testing.T) {
	forbidden := func(path ...any) map[string]any {
		e := jsmfake.GraphQLError("the thing may not be read", 403, "Forbidden")
		if path != nil {
			e["path"] = path
		}
		return e
	}
	made := map[string]any{"success": true, "thing": nil}
	cases := []struct {
		name   string
		answer jsmfake.GraphQLAnswer
	}{
		// A create takes effect before the fields of what it created are read.
		{"a payload, and an error about one of its fields", jsmfake.GraphQLAnswer{Data: made, Errors: []any{forbidden("createThing", "thing")}}},
		{"a payload, and an error without a path", jsmfake.GraphQLAnswer{Data: made, Errors: []any{forbidden()}}},
		// A field that may not be null takes its payload with it.
		{"no data, and an error from below the mutation", jsmfake.GraphQLAnswer{Errors: []any{forbidden("createThing", "thing", "id")}}},
		// The mutation's own field makes the change, and can fail after it.
		{"no data, and an error about the mutation", jsmfake.GraphQLAnswer{Errors: []any{forbidden("createThing")}}},
		{"a null payload, and an error about the mutation", jsmfake.GraphQLAnswer{Data: json.RawMessage("null"), Errors: []any{forbidden("createThing")}}},
	}
	for _, tc := range cases {
		f, c := fake(t)
		f.GraphQL("createThing", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer { return tc.answer })
		_, err := c.Mutate(context.Background(), createMutation, nil, new(created))
		if !errors.Is(err, httperr.ErrUnknownOutcome) || errors.Is(err, httperr.ErrForbidden) {
			t.Errorf("%s: got %v, want an unknown outcome", tc.name, err)
		}
		if !strings.Contains(err.Error(), "the thing may not be read") {
			t.Errorf("%s: %v does not give the API's reason", tc.name, err)
		}
	}
}

func TestAMutationRefusedBeforeItRanIsARefusal(t *testing.T) {
	// An error without a path came up before any field was resolved, as one
	// about a document the API does not take: no data, and nothing done.
	f, c := fake(t)
	f.GraphQL("createThing", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("the thing may not be made", 403, "Forbidden")}}
	})
	_, err := c.Mutate(context.Background(), createMutation, nil, new(created))
	if !errors.Is(err, httperr.ErrForbidden) || errors.Is(err, httperr.ErrUnknownOutcome) {
		t.Fatalf("got %v, want a refusal", err)
	}
	if !strings.Contains(err.Error(), "the thing may not be made") {
		t.Errorf("%v does not give the API's reason", err)
	}
}

func TestWhatTheAPISaysIsRedactedAsAnErrorAnswerIs(t *testing.T) {
	// The fake's own token, bare: no pattern finds it, only the client that
	// sends it knows it.
	const said = "user someone@example.com may not do this with atl-token-value-1234"
	f, c := fake(t)
	f.GraphQL("devOpsServiceTiers", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError(said, 403, "Forbidden")}}
	})
	f.GraphQL("createThing", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": false, "thing": map[string]string{"id": "thing-1"},
			"errors": []any{map[string]any{"message": said, "extensions": map[string]any{"statusCode": 403, "errorType": "NOT_ALLOWED"}}}}}
	})
	var got created
	if _, err := c.Mutate(context.Background(), createMutation, nil, &got); err != nil {
		t.Fatal(err)
	}
	if got.Create.Thing.ID != "thing-1" || len(got.Create.Errors) != 1 || got.Create.Errors[0].Extensions.ErrorType != "NOT_ALLOWED" {
		t.Errorf("the rest of the payload changed: %+v", got)
	}
	for name, err := range map[string]error{
		"an error of the answer":  c.Query(context.Background(), tiersQuery, map[string]any{"cloudId": "cloud-1"}, nil),
		"a reason of the payload": got.Create.Err(),
	} {
		text := fmt.Sprint(err)
		if !errors.Is(err, httperr.ErrForbidden) || !strings.Contains(text, "may not do this with") ||
			strings.Contains(text, "someone@example.com") || strings.Contains(text, "atl-token-value-1234") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if m := got.Create.Errors[0].Message; strings.Contains(m, "@") || strings.Contains(m, "atl-token") {
		t.Errorf("the payload still holds %q", m)
	}
}

func TestAFieldThatIsNoPayloadDoesNotKeepAPayloadFromBeingRedacted(t *testing.T) {
	const said = "user someone@example.com may not do this with atl-token-value-1234"
	const document = `mutation Create($input: CreateInput!) { __typename createThing(input: $input) { success errors { message extensions { statusCode errorType } } } }`
	f, c := fake(t)
	// The fake answers one root field, so this answer is given whole.
	f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusOK, Body: map[string]any{"data": map[string]any{
		"__typename": "Mutation",
		"createThing": map[string]any{"success": false,
			"errors": []any{map[string]any{"message": said, "extensions": map[string]any{"statusCode": 403}}}},
	}}})
	var got struct {
		Typename string          `json:"__typename"`
		Create   graphql.Payload `json:"createThing"`
	}
	if _, err := c.Mutate(context.Background(), document, nil, &got); err != nil {
		t.Fatal(err)
	}
	if got.Typename != "Mutation" {
		t.Errorf("the field beside the payload changed: %q", got.Typename)
	}
	err := got.Create.Err()
	text := fmt.Sprint(err)
	if !errors.Is(err, httperr.ErrForbidden) || !strings.Contains(text, "may not do this with") ||
		strings.Contains(text, "someone@example.com") || strings.Contains(text, "atl-token-value-1234") {
		t.Errorf("the payload's reason: %v", err)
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

	// A payload that does not say whether the mutation took effect is no
	// refusal, whatever else it holds: the change may have been made.
	for name, raw := range map[string]string{
		"a payload without success":       `{"thing": {"id": "thing-1"}}`,
		"a payload whose success is null": `{"success": null, "errors": [{"message": "no", "extensions": {"statusCode": 403}}]}`,
	} {
		var p graphql.Payload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		if err := p.Err(); !errors.Is(err, httperr.ErrUnknownOutcome) || errors.Is(err, httperr.ErrForbidden) {
			t.Errorf("%s: got %v, want an unknown outcome", name, err)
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
	// hasNext is a bool, or nil for a page that answers null.
	page := func(items []any, hasNext, cursor any) map[string]any {
		edges := make([]any, len(items))
		for i, item := range items {
			edges[i] = map[string]any{"node": item}
		}
		return map[string]any{"allOpsgenieTeams": map[string]any{"edges": edges, "pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": cursor}}}
	}
	unsaid := map[string]any{"allOpsgenieTeams": map[string]any{"edges": []any{map[string]any{"node": team{ID: "team-000"}}}}}
	cases := []struct {
		name     string
		pages    []any
		read     int
		requests int
	}{
		{"a list that goes on from where the page started", []any{page(teamsOf(2), true, "c2"), page(teamsOf(2), true, "c2")}, 4, 2},
		{"a list that comes back to a page it gave before", []any{page(teamsOf(2), true, "c2"), page(teamsOf(2), true, "c4"), page(teamsOf(2), true, "c2")}, 6, 3},
		{"a list that goes on without a cursor", []any{page(teamsOf(2), true, nil)}, 2, 1},
		{"an empty page that says the list goes on", []any{page(nil, true, "c0")}, 0, 1},
		{"a page that does not say whether the list goes on", []any{unsaid}, 1, 1},
		{"a page that answers null for it", []any{page(teamsOf(2), nil, "c2")}, 2, 1},
		{"an item without its object", []any{page([]any{team{ID: "team-000"}, nil}, false, nil)}, 1, 1},
		{"no list at all", []any{map[string]any{"allOpsgenieTeams": nil}}, 0, 1},
	}
	for _, tc := range cases {
		f, c := fake(t)
		n := 0
		f.GraphQL("opsgenie", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
			n++
			return jsmfake.GraphQLAnswer{Data: tc.pages[min(n, len(tc.pages))-1]}
		})
		got, err := listTeams(c, 2)
		if !errors.Is(err, httperr.ErrBadResponse) || len(got) != tc.read || n != tc.requests {
			t.Errorf("%s: read %d teams in %d requests with %v, want %d in %d and a bad response", tc.name, len(got), n, err, tc.read, tc.requests)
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

// serviceMutation is the one mutation the API counts as a create.
const serviceMutation = `mutation CreateService($input: CreateDevOpsServiceInput!) {
	createDevOpsService(input: $input) { success errors { message extensions { statusCode errorType } } service { id } }
}`

type createdService struct {
	Create struct {
		graphql.Payload
		Service *struct {
			ID string `json:"id"`
		} `json:"service"`
	} `json:"createDevOpsService"`
}

// TestOnlyACreateNamesItsKind: every operation is a POST to one path, so
// the request is all that tells a create from the rest. The fake fails the
// test for a create without its kind and for a kind on anything else.
func TestOnlyACreateNamesItsKind(t *testing.T) {
	f, c := fake(t)
	ctx := context.Background()
	f.GraphQL("devOpsServiceTiers", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: []any{}}
	})
	made := func(what string) func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
			return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, what: map[string]string{"id": what + "-1"}}}
		}
	}
	f.GraphQL("createThing", made("thing"))
	f.GraphQL("createDevOpsService", made("service"))

	if err := c.Query(ctx, tiersQuery, map[string]any{"cloudId": "cloud-1"}, new(tiers)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Mutate(ctx, createMutation, nil, new(created)); err != nil {
		t.Fatal(err)
	}
	var got createdService
	res, err := c.Create(ctx, graphql.CreateService, serviceMutation, nil, &got)
	if err != nil || got.Create.Err() != nil || got.Create.Service == nil || got.Create.Service.ID != "service-1" || res.Status != http.StatusOK {
		t.Fatalf("the create: %+v, %+v, %v", got, res, err)
	}
	var named []string
	for _, r := range graphQLRequests(f) {
		named = append(named, r.Create)
	}
	if fmt.Sprint(named) != "[  service]" {
		t.Errorf("the query, the mutation and the create named %q, want only the create to name service", named)
	}
}

// TestACreateTheAPIDidNotMakeStillNamedItsKind: the kind is on the request
// before the API has said anything, and the API answers 200 to a create it
// refused. So the 200 around a marked request is no create: only a payload
// that says so is, and the caller is told that this one was not made.
func TestACreateTheAPIDidNotMakeStillNamedItsKind(t *testing.T) {
	ctx := context.Background()

	// Refused in the payload.
	f, c := fake(t)
	f.GraphQL("createDevOpsService", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": false, "service": nil,
			"errors": []any{map[string]any{"message": "The name is taken.", "extensions": map[string]any{"statusCode": 409}}}}}
	})
	var got createdService
	res, err := c.Create(ctx, graphql.CreateService, serviceMutation, nil, &got)
	if err != nil || res.Status != http.StatusOK {
		t.Fatalf("an answered create: %+v, %v", res, err)
	}
	if err := got.Create.Err(); !errors.Is(err, httperr.ErrConflict) || got.Create.Service != nil {
		t.Errorf("the payload of a refused create: %+v, %v", got, err)
	}
	if rs := graphQLRequests(f); len(rs) != 1 || rs[0].Create != "service" {
		t.Errorf("the refused create: %+v", rs)
	}

	// Refused among the answer's errors, before the mutation ran.
	f, c = fake(t)
	f.GraphQL("createDevOpsService", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("not allowed", http.StatusForbidden, "Forbidden")}}
	})
	if _, err := c.Create(ctx, graphql.CreateService, serviceMutation, nil, new(createdService)); !errors.Is(err, httperr.ErrForbidden) {
		t.Errorf("a create refused among the errors: %v", err)
	}
	if rs := graphQLRequests(f); len(rs) != 1 || rs[0].Create != "service" {
		t.Errorf("the create refused among the errors: %+v", rs)
	}

	// Rate limited, then made: both attempts name the kind, one is made.
	f, c = fake(t)
	creates := 0
	f.GraphQL("createDevOpsService", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		creates++
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "service": map[string]string{"id": "service-1"}}}
	})
	f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"0"}}})
	if _, err := c.Create(ctx, graphql.CreateService, serviceMutation, nil, new(createdService)); err != nil {
		t.Fatalf("a create after a 429: %v", err)
	}
	if rs := graphQLRequests(f); len(rs) != 2 || rs[0].Create != "service" || rs[1].Create != "service" || creates != 1 {
		t.Errorf("after the 429 there are %d creates from %+v, want 1 from two requests that name service", creates, rs)
	}
}

// TestACreateThatIsNotOneIsNeverSent: Create is for the mutation that
// creates a service, and names no kind of another API.
func TestACreateThatIsNotOneIsNeverSent(t *testing.T) {
	f, c := fake(t)
	ctx := context.Background()
	cases := []struct {
		name     string
		kind     graphql.CreateKind
		document string
	}{
		{"no kind", "", serviceMutation},
		{"a kind of another API on the same site", "team", serviceMutation},
		{"a kind of JSM Operations", "schedule", serviceMutation},
		{"a kind nobody knows", "anything", serviceMutation},
		{"a query", graphql.CreateService, tiersQuery},
	}
	for _, tc := range cases {
		if _, err := c.Create(ctx, tc.kind, tc.document, nil, nil); !errors.Is(err, httperr.ErrRefused) {
			t.Errorf("%s: got %v, want ErrRefused", tc.name, err)
		}
	}
	if n := len(f.Requests()); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
}
