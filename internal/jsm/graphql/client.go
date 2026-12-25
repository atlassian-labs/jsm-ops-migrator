package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/internal/rest"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
)

// Result is how a mutation that was answered was answered.
type Result = rest.Result

// CreateKind is the kind of resource a mutation creates.
type CreateKind = rest.CreateKind

// CreateService is the kind of the mutation that creates a service.
const CreateService = rest.CreateService

// Client calls the GraphQL API of one site. It is safe for concurrent use.
type Client struct{ c rest.Client }

// New returns a Client that calls the GraphQL API on site, such as
// acme.atlassian.net, through h.
func New(h *httpx.Client, site string) *Client {
	return &Client{c: rest.Client{H: h, Family: httpx.Site, Site: site, Prefix: "/gateway/api", Creates: []CreateKind{CreateService}}}
}

// head is how a document must start: the kind of its operation and the
// operation's name. The API answers an operation without a name with a
// warning among the errors, and says it will refuse them.
var head = regexp.MustCompile(`^\s*(query|mutation)\s+([_A-Za-z][_0-9A-Za-z]*)`)

// Query sends a query and decodes the answer's data into data, which may be
// nil. The document must start with "query" and the operation's name. A
// query only reads, so it is sent again like any read. An answer that
// reports an error is an error, even when it holds data too: data with a
// part missing must never pass for all of it.
func (c *Client) Query(ctx context.Context, document string, variables map[string]any, data any) error {
	_, err := c.do(ctx, "query", "", document, variables, data)
	return err
}

// Mutate sends a mutation and decodes the answer's data into data, which may
// be nil. The document must start with "mutation" and the operation's name,
// so a change can never be sent as a read, which would be sent again. A
// mutation that may have reached the API without an answer that says what it
// did is httperr.ErrUnknownOutcome; it is never sent again here. So is one
// whose answer reports an error and still shows that the mutation ran. An
// answer only says that the API took the operation: the mutation's payload
// says whether it took effect (Payload). So an answer that cannot be read
// is an unknown outcome without its 2xx status: with no payload to read,
// the status is no receipt of the mutation. The request ID stays.
func (c *Client) Mutate(ctx context.Context, document string, variables map[string]any, data any) (Result, error) {
	return c.do(ctx, "mutation", "", document, variables, data)
}

// Create is Mutate for the mutation that creates one resource of kind. The
// request says which kind it creates, so the API can count what the CLI
// created. Every operation is a POST to one path, so nothing but the caller
// can tell a create from a mutation that links, updates or deletes: those
// go through Mutate. The request carries the kind whatever the answer
// says, and only a payload that names what was made confirms a create.
func (c *Client) Create(ctx context.Context, kind CreateKind, document string, variables map[string]any, data any) (Result, error) {
	if kind == "" {
		return Result{}, fmt.Errorf("graphql: %w: a create names the kind of resource it creates", httperr.ErrRefused)
	}
	return c.do(ctx, "mutation", kind, document, variables, data)
}

// answer is the envelope of every answer.
type answer struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
		// Path leads to the field that was being resolved when the error came
		// up. An error from before the operation ran has none.
		Path       []json.RawMessage `json:"path"`
		Extensions struct {
			StatusCode int `json:"statusCode"`
		} `json:"extensions"`
	} `json:"errors"`
}

var null = []byte("null")

// ran reports whether an answer that reports errors shows that the operation
// ran all the same: an error has a path, which only an error from resolving a
// field has, or the data holds what a root field answered. A status that says
// "refused" then does not say that nothing was done: the root field of a
// mutation makes the change, and can fail after it did.
func (a answer) ran() bool {
	for _, e := range a.Errors {
		if len(e.Path) > 0 {
			return true
		}
	}
	data := bytes.TrimSpace(a.Data)
	if len(data) == 0 || bytes.Equal(data, null) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return true
	}
	for _, field := range fields {
		if !bytes.Equal(bytes.TrimSpace(field), null) {
			return true
		}
	}
	return false
}

func (c *Client) do(ctx context.Context, kind string, create CreateKind, document string, variables map[string]any, data any) (Result, error) {
	m := head.FindStringSubmatch(document)
	if m == nil || m[1] != kind {
		return Result{}, fmt.Errorf("graphql: %w: the document must start with %q and the operation's name", httperr.ErrRefused, kind)
	}
	name, write := m[2], kind == "mutation"
	body := map[string]any{"operationName": name, "query": document}
	if len(variables) > 0 {
		body["variables"] = variables
	}
	var ans answer
	res, err := c.c.Do(ctx, rest.Write{Method: rest.MethodPost, Path: "/graphql", Body: body, Idempotent: !write, Create: create}, &ans)
	if err != nil {
		// For a REST write, a 2xx answer that cannot be read still says
		// that the write was made, and a caller that keeps a journal takes
		// the status for a receipt. The API answers 200 to a mutation it
		// refused too, so here the status says nothing, and it is handed on
		// neither with the result nor with the error.
		var answered *httperr.Error
		if write && errors.As(err, &answered) && answered.Status >= 200 && answered.Status < 300 {
			noStatus := *answered
			noStatus.Status = 0
			// An answer that broke off while it was read comes without a
			// result, so the ID that finds the call in the API's logs is
			// taken from the error.
			res, err = Result{RequestID: answered.RequestID}, &noStatus
		}
		return res, fmt.Errorf("graphql: %s: %w", name, err)
	}
	if len(ans.Errors) > 0 {
		texts, statuses := make([]string, len(ans.Errors)), make([]int, len(ans.Errors))
		for i, e := range ans.Errors {
			// The HTTP layer redacts an error answer. This one came in a 200,
			// which it passes on as it is.
			texts[i], statuses[i] = c.c.H.Redact(e.Message), e.Extensions.StatusCode
		}
		cause := errorKind(statuses, write)
		if write && ans.ran() {
			// A create can take effect before its own field, or a field of
			// what it created, fails. Reported as refused, it would be sent
			// again.
			cause = httperr.ErrUnknownOutcome
		}
		return res, fmt.Errorf("graphql: %s: %w: %s", name, cause, reasons(texts))
	}
	if write {
		// A mutation whose payload is null said nothing about what it did.
		var fields map[string]json.RawMessage
		if json.Unmarshal(ans.Data, &fields) != nil || len(fields) == 0 {
			return unread(res, write), fmt.Errorf("graphql: %s: %w: the answer holds no data", name, httperr.ErrUnknownOutcome)
		}
		for field, payload := range fields {
			if bytes.Equal(bytes.TrimSpace(payload), null) {
				return unread(res, write), fmt.Errorf("graphql: %s: %w: %s answered no payload", name, httperr.ErrUnknownOutcome, field)
			}
		}
		ans.Data = c.redactPayloads(ans.Data)
	}
	if data == nil {
		return res, nil
	}
	if len(ans.Data) == 0 || bytes.Equal(bytes.TrimSpace(ans.Data), null) {
		return unread(res, write), fmt.Errorf("graphql: %s: %w: the answer holds no data", name, unreadable(write))
	}
	if err := json.Unmarshal(ans.Data, data); err != nil {
		// The cause is left out: it can quote the answer.
		return unread(res, write), fmt.Errorf("graphql: %s: %w: the answer's data is not what the operation asks for", name, unreadable(write))
	}
	return res, nil
}

// unread is the result that goes with an answer whose data cannot be used.
// A mutation's is without the status, as after an answer that did not
// decode at all: the data is what says whether the mutation took effect, so
// the 200 around it is no receipt.
func unread(res Result, write bool) Result {
	if write {
		res.Status = 0
	}
	return res
}

// redactPayloads is a mutation's data with the reasons its payloads give
// redacted as the HTTP layer redacts an error answer. The reasons come in a
// 200, which that layer passes on as it is, and Payload.Err, which reports
// them, has no client to ask. Each root field is read on its own, so one that
// is no payload, such as __typename, stays as it is and does not keep the
// payload beside it from being redacted. Data that cannot be put together
// again is null: nothing that was not redacted is handed on, and without data
// the mutation is an unknown outcome.
func (c *Client) redactPayloads(data json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return data
	}
	redacted := false
	for name, field := range fields {
		var payload map[string]json.RawMessage
		if json.Unmarshal(field, &payload) != nil {
			continue
		}
		var errs []map[string]json.RawMessage
		if json.Unmarshal(payload["errors"], &errs) != nil {
			continue
		}
		changed := false
		for _, e := range errs {
			var message string
			if json.Unmarshal(e["message"], &message) != nil {
				continue
			}
			if clean := c.c.H.Redact(message); clean != message {
				e["message"], _ = json.Marshal(clean)
				changed = true
			}
		}
		if !changed {
			continue
		}
		payload["errors"], _ = json.Marshal(errs)
		out, err := json.Marshal(payload)
		if err != nil {
			return null
		}
		fields[name], redacted = out, true
	}
	if !redacted {
		return data
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return null
	}
	return out
}

// errorKind is the sentinel for an answer that reports errors with these
// statuses: the first error's. For a mutation, one error whose status does
// not say that the API refused the operation leaves the outcome unknown,
// whatever the others say.
func errorKind(statuses []int, write bool) error {
	first := refusal(statuses[0])
	if first == nil {
		return unanswered(statuses[0], write)
	}
	if write {
		for _, s := range statuses[1:] {
			if refusal(s) == nil {
				return httperr.ErrUnknownOutcome
			}
		}
	}
	return first
}

// unreadable is the sentinel for an answer that cannot be used: a read learns
// nothing from it, and a mutation that was answered may have taken effect.
func unreadable(write bool) error {
	if write {
		return httperr.ErrUnknownOutcome
	}
	return httperr.ErrBadResponse
}

// unanswered is the sentinel for an error whose status does not say that the
// API refused the operation: a failure behind the API, or no status at all.
func unanswered(status int, write bool) error {
	switch {
	case write:
		return httperr.ErrUnknownOutcome
	case status >= 500:
		return httperr.ErrUnavailable
	}
	return httperr.ErrBadResponse
}

// refusal is the sentinel for a status that says the API refused the
// operation without acting on it, as the HTTP layer maps the status of a
// REST call, or nil for a status that does not say so.
func refusal(status int) error {
	switch {
	case status == 401:
		return httperr.ErrUnauthorized
	case status == 402:
		return httperr.ErrNotInPlan
	case status == 403:
		return httperr.ErrForbidden
	case status == 404, status == 410:
		return httperr.ErrNotFound
	case status == 409:
		return httperr.ErrConflict
	case status == 429:
		return httperr.ErrUnavailable
	case status >= 400 && status < 500:
		return httperr.ErrInvalid
	}
	return nil
}

// maxReason keeps one reason of the API readable in a report.
const maxReason = 300

// reasons joins what the API gave as reasons, as a report can show them: on
// one line each, redacted and cut short.
func reasons(texts []string) string {
	var out []string
	for _, t := range texts {
		t = messages.Clean(t)
		if r := []rune(t); len(r) > maxReason {
			t = string(r[:maxReason]) + "…"
		}
		if t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return "the API gave no reason"
	}
	return strings.Join(out, "; ")
}

// Payload is how every mutation's payload starts: whether the mutation took
// effect and, when it did not, why. Embed it in the type a mutation's
// payload is decoded into.
type Payload struct {
	// Success is nil when the payload does not say: the document did not
	// ask for it, or the API answered null.
	Success *bool           `json:"success"`
	Errors  []MutationError `json:"errors"`
}

// MutationError is one reason a mutation gave for not taking effect.
type MutationError struct {
	Message    string `json:"message"`
	Extensions struct {
		StatusCode int `json:"statusCode"`
		// ErrorType is the API's own name for the error, such as
		// OPSGENIE_TEAM_ID_INVALID. Not every error has one.
		ErrorType string `json:"errorType"`
	} `json:"extensions"`
}

// Err is nil for a mutation that took effect. For one that did not, it wraps
// the sentinel of the first reason's status, or httperr.ErrInvalid when no
// reason has a status: the API said that it did not make the change. A reason
// with a 5xx status is a failure behind the API, which may have come after
// the change, so it is httperr.ErrUnknownOutcome. So is a payload that does
// not say whether the mutation took effect: read as a refusal, a change that
// was made would be sent again.
func (p Payload) Err() error {
	if p.Success == nil {
		return fmt.Errorf("graphql: %w: the payload does not say whether the mutation took effect", httperr.ErrUnknownOutcome)
	}
	if *p.Success {
		return nil
	}
	var kind error
	texts := make([]string, len(p.Errors))
	for i, e := range p.Errors {
		texts[i] = e.Message
		if e.Extensions.ErrorType != "" {
			texts[i] = strings.TrimSpace(e.Message + " (" + e.Extensions.ErrorType + ")")
		}
		if e.Extensions.StatusCode >= 500 {
			kind = httperr.ErrUnknownOutcome
		} else if k := refusal(e.Extensions.StatusCode); k != nil && kind == nil {
			kind = k
		}
	}
	if kind == nil {
		kind = httperr.ErrInvalid
	}
	return fmt.Errorf("graphql: %w: %s", kind, reasons(texts))
}

// Connection is one page of a list, as the API's connections give it.
type Connection[T any] struct {
	Edges []struct {
		Node *T `json:"node"`
	} `json:"edges"`
	PageInfo struct {
		// HasNextPage is nil when the page does not say: the document did
		// not ask for it, or the API answered null.
		HasNextPage *bool   `json:"hasNextPage"`
		EndCursor   *string `json:"endCursor"`
	} `json:"pageInfo"`
}

// List reads every page of a connection and returns its nodes. document is a
// query that takes the cursor as $after and selects the connection's edges
// with their node, and its pageInfo with hasNextPage and endCursor; page
// picks the connection out of the answer's data. The API cuts a page to a
// size of its own, whatever the query asks for, and says nothing about it, so
// only a hasNextPage that says false ends the list: a page that does not say
// is a failure, and so is a cursor the list gave before. A failure is
// returned with the nodes read before it, so a partial read is never taken
// for a short list.
func List[D, T any](ctx context.Context, c *Client, document string, variables map[string]any, page func(*D) *Connection[T]) ([]T, error) {
	if _, ok := variables["after"]; ok {
		return nil, fmt.Errorf("graphql: %w: List sets the after variable itself", httperr.ErrRefused)
	}
	vars := maps.Clone(variables)
	if vars == nil {
		vars = map[string]any{}
	}
	var (
		items []T
		after *string
		// followed are the cursors read from, so a list that comes back to
		// one of them ends instead of being read forever.
		followed = map[string]bool{}
	)
	for {
		vars["after"] = after
		var data D
		if err := c.Query(ctx, document, vars, &data); err != nil {
			return items, err
		}
		conn := page(&data)
		if conn == nil {
			return items, fmt.Errorf("graphql: %w: the answer holds no list", httperr.ErrBadResponse)
		}
		for _, e := range conn.Edges {
			if e.Node == nil {
				return items, fmt.Errorf("graphql: %w: the list holds an item without its object", httperr.ErrBadResponse)
			}
			items = append(items, *e.Node)
		}
		more := conn.PageInfo.HasNextPage
		if more == nil {
			// Taken for false, a page of a longer list would pass for all of it.
			return items, fmt.Errorf("graphql: %w: the list does not say whether it goes on", httperr.ErrBadResponse)
		}
		if !*more {
			return items, nil
		}
		next := conn.PageInfo.EndCursor
		if len(conn.Edges) == 0 || next == nil || *next == "" {
			return items, fmt.Errorf("graphql: %w: the list says it goes on, but gives no way to its next page", httperr.ErrBadResponse)
		}
		if followed[*next] {
			return items, fmt.Errorf("graphql: %w: the list goes on from a page that was read already", httperr.ErrBadResponse)
		}
		followed[*next] = true
		after = next
	}
}
