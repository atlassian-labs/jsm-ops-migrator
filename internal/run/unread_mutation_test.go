package run_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

const createThing = `mutation Create($name: String!) { createThing(name: $name) { success errors { message } thing { id } } }`

// graphStep is a step whose create is a GraphQL mutation, sent by the real
// client. Like a real step, it takes the answer's status for the receipt of
// the create only once the payload says that the create was made. With
// eager it hands on the status the client gave it whatever the error, as
// the step of a REST API can.
type graphStep struct {
	*fakeStep
	graph *graphql.Client
	eager bool
}

func (s *graphStep) Apply(ctx context.Context, it review.Item, _ run.Results) (run.Outcome, error) {
	s.applied = append(s.applied, it.Key)
	var data struct {
		Create struct {
			graphql.Payload
			Thing *struct {
				ID string `json:"id"`
			} `json:"thing"`
		} `json:"createThing"`
	}
	res, err := s.graph.Mutate(ctx, createThing, map[string]any{"name": it.Key}, &data)
	out := run.Outcome{RequestID: res.RequestID}
	if s.eager {
		out.Status = res.Status
	}
	if err == nil {
		err = data.Create.Err()
	}
	if err != nil {
		return out, err
	}
	out.Status = res.Status
	if data.Create.Thing != nil {
		out.JSM = &review.Ref{Type: "team", ID: data.Create.Thing.ID}
	}
	return out, nil
}

// breaksOff hands on the site's answer with a body that fails after its
// first bytes, as the body of an answer does when the connection breaks
// while it is read.
type breaksOff struct{ site http.RoundTripper }

func (b breaksOff) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := b.site.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 20))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head), iotest.ErrReader(io.ErrUnexpectedEOF)))
	return resp, nil
}

// The API answers 200 to a mutation it refused too, so a 200 that cannot be
// read does not say that the create was made. Taken for a receipt, as the
// unreadable 2xx of a REST call is, it leaves a create that made nothing
// with no way to end: its object is never found, and the skip is refused
// for an acknowledged create. So the run records an unknown outcome without
// a receipt, which the operator can skip once a lookup finds nothing. The
// request ID is recorded all the same: it is what the entry tells the
// operator to check JSM with.
func TestAMutationAnswerThatCannotBeReadLeavesTheCreateSkippable(t *testing.T) {
	ctx := context.Background()
	const site, key = "acme.atlassian.net", "teams/T1"
	f := jsmfake.New(t, jsmfake.Account{Site: site, CloudID: "cloud-1", OrgID: "org-1", Email: "operator@example.com", Token: "atl-token-value-1234"})
	made := 0
	f.GraphQL("createThing", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		made++
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "thing": map[string]string{"id": "thing-1"}}}
	})
	// The answer to the create breaks off before it says whether the create
	// was made or refused.
	f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusOK, Header: http.Header{"X-Request-Id": {"req-1"}},
		Raw: []byte(`{"data":{"createThing":{"success":false,"errors":[{"message":"the name is taken"}]}}}`)})
	cfg := f.Config()
	cfg.Transport = breaksOff{cfg.Transport}
	broken, err := httpx.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	w := newWorkspace(t)
	teams := &graphStep{fakeStep: newStep("teams", &remote{objects: map[string]int{}}), graph: graphql.New(broken, site)}
	teams.plan = teamsPlan("T1")
	teams.found[key] = run.Lookup{Outcome: run.LookupNotFound}
	e := w.engine(teams)
	res := w.apply(e, w.plan(e).Version)
	en, codes, _ := entryOf(t, res.Record, key)
	if res.Info.State != review.Interrupted || en.State != review.Unknown || en.Status != 0 || en.RequestID != "req-1" ||
		codes != "manual_task outcome_unknown; information create_without_receipt; " {
		t.Fatalf("apply: run %s, entry %+v", res.Info.State, en)
	}

	w.reopen()
	w.wait(run.ResendAfter)
	e = w.engine(teams)
	res = w.resume(e)
	en, codes, text := entryOf(t, res.Record, key)
	if res.Info.State != review.Interrupted || en.State != review.Unknown || en.Status != 0 || en.RequestID != "req-1" ||
		codes != "manual_task create_unresolved; information create_without_receipt; " || !strings.Contains(text, "--skip-create") {
		t.Fatalf("resume: run %s, entry %+v", res.Info.State, en)
	}
	res, err = e.Resume(ctx, key)
	if err != nil {
		t.Fatalf("the skip of a create without a receipt: %v", err)
	}
	if en, codes, _ := entryOf(t, res.Record, key); res.Info.State != review.Completed || en.State != review.Failed ||
		codes != "manual_task create_skipped; " {
		t.Fatalf("the skip: run %s, entry %+v", res.Info.State, en)
	}
	if n := len(f.Requests()); n != 1 || made != 0 || len(teams.applied) != 1 {
		t.Errorf("the site got %d requests and made %d things in %d calls of the step, want the one create that was cut", n, made, len(teams.applied))
	}

	// What a readable answer does is unchanged: the payload's success is the
	// receipt, and such a create is never skipped.
	w = newWorkspace(t)
	teams.graph = graphql.New(f.Client(), site)
	teams.fakeStep = newStep("teams", &remote{objects: map[string]int{}})
	teams.plan = teamsPlan("T1")
	f.GraphQL("createThing", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "thing": nil}}
	})
	e = w.engine(teams)
	res = w.apply(e, w.plan(e).Version)
	if en, codes, _ := entryOf(t, res.Record, key); res.Info.State != review.Interrupted || en.State != review.Unknown ||
		en.Status != http.StatusOK || codes != "manual_task object_unidentified; " {
		t.Fatalf("a create that answered without its object: run %s, entry %+v", res.Info.State, en)
	}
	w.wait(run.ResendAfter)
	if _, err := e.Resume(ctx, key); messagesExit(err) != messages.ExitValidationFailed || !strings.Contains(err.Error(), "JSM acknowledged create") {
		t.Fatalf("skipping a create whose payload said it was made: %v", err)
	}
}

// An answer that decodes and holds no payload says as little as one that
// broke off, and the client hands on no status with it either. So a step
// can pass on what the client gave it as it is: the create has no receipt,
// and the operator can skip it.
func TestAMutationAnswerWithoutAPayloadIsNoReceiptWhateverTheStepHandsOn(t *testing.T) {
	ctx := context.Background()
	const site, key = "acme.atlassian.net", "teams/T1"
	for name, answer := range map[string]string{
		"no data":                   `{"data":null}`,
		"a null payload":            `{"data":{"createThing":null}}`,
		"a payload of another type": `{"data":{"createThing":"made"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := jsmfake.New(t, jsmfake.Account{Site: site, CloudID: "cloud-1", OrgID: "org-1", Email: "operator@example.com", Token: "atl-token-value-1234"})
			f.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusOK, Header: http.Header{"X-Request-Id": {"req-1"}}, Raw: []byte(answer)})
			w := newWorkspace(t)
			teams := &graphStep{fakeStep: newStep("teams", &remote{objects: map[string]int{}}), graph: graphql.New(f.Client(), site), eager: true}
			teams.plan = teamsPlan("T1")
			teams.found[key] = run.Lookup{Outcome: run.LookupNotFound}
			e := w.engine(teams)
			res := w.apply(e, w.plan(e).Version)
			en, codes, _ := entryOf(t, res.Record, key)
			if res.Info.State != review.Interrupted || en.State != review.Unknown || en.Status != 0 || en.RequestID != "req-1" ||
				codes != "manual_task outcome_unknown; information create_without_receipt; " {
				t.Fatalf("apply: run %s, entry %+v", res.Info.State, en)
			}
			w.wait(run.ResendAfter)
			res, err := e.Resume(ctx, key)
			if err != nil {
				t.Fatalf("the skip of a create without a receipt: %v", err)
			}
			if _, codes, _ := entryOf(t, res.Record, key); res.Info.State != review.Completed || codes != "manual_task create_skipped; " {
				t.Fatalf("the skip: run %s, %s", res.Info.State, codes)
			}
		})
	}
}
