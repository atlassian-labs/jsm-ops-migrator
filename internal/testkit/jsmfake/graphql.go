package jsmfake

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// GraphQLPath is the path of the site's GraphQL API, for Fail and for the
// requests a test checks.
const GraphQLPath = "/gateway/api/graphql"

// Page sizes of a connection. The site's Opsgenie teams answer ten items to a
// request that names no size and at most a hundred to one that asks for more,
// without an error, so a client that trusts the size it asked for stops early.
const (
	defaultGraphQLFirst = 10
	maxGraphQLFirst     = 100
)

// graphQLCreates are the root fields of the mutations that create a
// resource, and the kind each one must name. Every other operation must
// name none: a mutation that sets an owner or deletes creates nothing.
var graphQLCreates = map[string]string{"createDevOpsService": "service"}

// graphQLCreate is the kind of resource the operation in body creates, or
// empty when it creates none or cannot be read.
func graphQLCreate(body []byte) string {
	var b struct {
		Query string `json:"query"`
	}
	if json.Unmarshal(body, &b) != nil {
		return ""
	}
	op, err := parseOperation(b.Query)
	if err != nil || !op.mutation {
		return ""
	}
	return graphQLCreates[op.field]
}

// GraphQLRequest is one operation the GraphQL API received.
type GraphQLRequest struct {
	// Name is the operation's name, or empty when the document gave none.
	Name string
	// Field is the operation's root field, such as devOpsServices.
	Field string
	// Mutation reports whether the operation is a mutation.
	Mutation  bool
	Variables map[string]any
}

// GraphQLAnswer is how a root field answers.
type GraphQLAnswer struct {
	// Data is the root field's value, encoded as JSON; nil answers null.
	Data any
	// Errors are the answer's errors, such as GraphQLError gives.
	Errors []any
}

// GraphQL makes the GraphQL API answer the operations whose root field is
// field, such as devOpsServices or createDevOpsService, with what answer
// returns. The root field is to this API what the path is to the others, so
// a document that asks for another field is not answered. An HTTP failure of
// the whole request, such as a 429, is registered with Fail on GraphQLPath.
func (f *Fake) GraphQL(field string, answer func(GraphQLRequest) GraphQLAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gql[field] = answer
}

// GraphQLError is one error of an answer, in the shape the gateway gives its
// own: a message, and a status and a classification among its extensions.
// A status of 0 leaves the status out.
func GraphQLError(message string, status int, classification string) map[string]any {
	ext := map[string]any{"errorSource": "GRAPHQL_GATEWAY", "classification": classification}
	if status != 0 {
		ext["statusCode"] = status
	}
	return map[string]any{"message": message, "locations": []any{}, "extensions": ext}
}

// Connection answers one page of items as a GraphQL connection: edges with
// their cursors, nodes, pageInfo and totalCount. The page is the one the
// request's first and after variables ask for, cut to the size the API
// allows. An after that is no cursor of this fake fails the test.
func (f *Fake) Connection(req GraphQLRequest, items []any) map[string]any {
	first := defaultGraphQLFirst
	if n, ok := req.Variables["first"].(float64); ok {
		first = min(int(n), maxGraphQLFirst)
	}
	after, _ := req.Variables["after"].(string)
	offset, ok := cursorOffset(after)
	if !ok || first < 1 {
		f.t.Helper()
		f.t.Errorf("jsmfake: %s asked for first %v after %q, which is no page of this list", req.Field, req.Variables["first"], after)
		offset, first = len(items), 1
	}
	page, end := window(items, offset, first)
	edges := make([]any, len(page))
	for i, item := range page {
		edges[i] = map[string]any{"cursor": cursorOf(offset + i + 1), "node": item}
	}
	var endCursor any
	if len(page) > 0 {
		endCursor = cursorOf(end)
	}
	return map[string]any{
		"totalCount": len(items),
		"pageInfo":   map[string]any{"hasNextPage": end < len(items), "endCursor": endCursor},
		"edges":      edges,
		"nodes":      page,
	}
}

// graphQL answers one request to the GraphQL API. Whatever the operation
// does, the gateway answers 200 and reports a failure among the errors.
func (f *Fake) graphQL(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed)
		return
	}
	var b struct {
		Query         string         `json:"query"`
		Variables     map[string]any `json:"variables"`
		OperationName string         `json:"operationName"`
	}
	if json.Unmarshal(body, &b) != nil || b.Query == "" {
		fail(w, http.StatusBadRequest)
		return
	}
	op, err := parseOperation(b.Query)
	if err != nil {
		f.t.Helper()
		f.t.Errorf("jsmfake: a GraphQL document this fake cannot read: %v", err)
		write(w, http.StatusOK, map[string]any{"data": nil, "errors": []any{GraphQLError(err.Error(), http.StatusBadRequest, "InvalidSyntax")}})
		return
	}
	if b.OperationName != "" && b.OperationName != op.name {
		write(w, http.StatusOK, map[string]any{"data": nil, "errors": []any{
			GraphQLError(fmt.Sprintf("Unknown operation named '%s'.", b.OperationName), http.StatusBadRequest, "ValidationError")}})
		return
	}
	f.mu.Lock()
	answer, ok := f.gql[op.field]
	f.mu.Unlock()
	if !ok {
		write(w, http.StatusOK, map[string]any{"data": nil, "errors": []any{
			GraphQLError(fmt.Sprintf("Validation error of type FieldUndefined: Field '%s' is undefined", op.field), http.StatusBadRequest, "ValidationError")}})
		return
	}
	got := answer(GraphQLRequest{Name: op.name, Field: op.field, Mutation: op.mutation, Variables: b.Variables})
	errs := got.Errors
	if op.name == "" {
		// The gateway still answers an operation without a name, with this
		// warning beside the data.
		errs = append(errs, GraphQLError("Warning : You MUST provide a query operation name.  In the future operations without names will be banned.",
			http.StatusBadRequest, "BadOperationNameException"))
	}
	out := map[string]any{"data": map[string]any{op.key: got.Data}}
	if got.Data == nil && len(got.Errors) > 0 {
		out["data"] = nil
	}
	if len(errs) > 0 {
		out["errors"] = errs
	}
	write(w, http.StatusOK, out)
}

// operation is what the fake reads of a GraphQL document: enough to hand it
// to the answer of its root field.
type operation struct {
	mutation bool
	name     string
	field    string
	// key is what the answer gives the root field under: its alias when the
	// document gives it one, or else its name.
	key string
}

// parseOperation reads a document that holds one operation with one root
// field, which is all the CLI sends. Anything else is an error, so a test
// never passes on a document the fake only half understood.
func parseOperation(doc string) (operation, error) {
	sc := scanner{s: doc}
	var op operation
	sc.space()
	if sc.peek() != '{' {
		switch sc.name() {
		case "query":
		case "mutation":
			op.mutation = true
		default:
			return op, errors.New("the document must start with query, mutation or {")
		}
		sc.space()
		op.name = sc.name()
		if !sc.group('(', ')') || !sc.directives() {
			return op, errors.New("the operation's variables or directives are not closed")
		}
	}
	if sc.peek() != '{' {
		return op, errors.New("the operation has no selection")
	}
	sc.i++
	sc.space()
	op.field = sc.name()
	op.key = op.field
	sc.space()
	if sc.peek() == ':' {
		// An alias: the field's own name follows it. The field's name finds
		// the answer, and the alias keys it.
		sc.i++
		sc.space()
		op.field = sc.name()
	}
	if op.field == "" {
		return op, errors.New("the operation selects no field")
	}
	if !sc.group('(', ')') || !sc.directives() || !sc.group('{', '}') {
		return op, errors.New("the root field's arguments or selection are not closed")
	}
	sc.space()
	if sc.peek() != '}' {
		return op, errors.New("the operation must have exactly one root field")
	}
	return op, nil
}

// scanner reads the few tokens parseOperation needs.
type scanner struct {
	s string
	i int
}

func (sc *scanner) peek() byte {
	if sc.i < len(sc.s) {
		return sc.s[sc.i]
	}
	return 0
}

// space skips what GraphQL ignores between tokens, commas included.
func (sc *scanner) space() {
	for sc.i < len(sc.s) {
		switch sc.s[sc.i] {
		case ' ', '\t', '\n', '\r', ',':
			sc.i++
		default:
			return
		}
	}
}

func (sc *scanner) name() string {
	start := sc.i
	for sc.i < len(sc.s) {
		c := sc.s[sc.i]
		if c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			break
		}
		sc.i++
	}
	return sc.s[start:sc.i]
}

// group skips the group that opens here with open, with the groups and the
// strings inside it. It reports false when the group is never closed, and
// true when no group opens here.
func (sc *scanner) group(open, closing byte) bool {
	sc.space()
	if sc.peek() != open {
		return true
	}
	depth := 0
	for ; sc.i < len(sc.s); sc.i++ {
		switch c := sc.s[sc.i]; c {
		case '"':
			for sc.i++; sc.i < len(sc.s) && sc.s[sc.i] != '"'; sc.i++ {
				if sc.s[sc.i] == '\\' {
					sc.i++
				}
			}
		case open:
			depth++
		case closing:
			if depth--; depth == 0 {
				sc.i++
				return true
			}
		}
	}
	return false
}

// directives skips the directives that follow here, such as @optIn(to: "x").
func (sc *scanner) directives() bool {
	for sc.space(); sc.peek() == '@'; sc.space() {
		sc.i++
		sc.name()
		if !sc.group('(', ')') {
			return false
		}
	}
	return true
}
