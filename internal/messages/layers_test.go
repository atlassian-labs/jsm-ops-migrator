package messages_test

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
)

// Every layer of an error becomes a line, without the colons and semicolons
// that joined them, and nothing a layer said is lost.
func TestLayers(t *testing.T) {
	applied := errors.New("the plan version was already applied")
	notFound := errors.New("workspace not found")
	for _, c := range []struct {
		name string
		err  error
		want []string
	}{
		{"a detail after the error it is about",
			fmt.Errorf("%w: plan v1 was applied in an earlier run; run plan to plan what changed since", applied),
			[]string{"the plan version was already applied", "plan v1 was applied in an earlier run", "run plan to plan what changed since"}},
		{"what was being done before the error",
			fmt.Errorf("reading the acceptance file: %w", &fs.PathError{Op: "open", Path: "/w/accept.yaml", Err: fs.ErrNotExist}),
			[]string{"reading the acceptance file", "open /w/accept.yaml", "file does not exist"}},
		{"what to do next, on a layer of its own",
			fmt.Errorf("%w; run 'jsm-ops-migrator login' first", fmt.Errorf("%w: /w holds no workspace", notFound)),
			[]string{"workspace not found", "/w holds no workspace", "run 'jsm-ops-migrator login' first"}},
		{"an exit code adds no line",
			messages.ValidationFailed(fmt.Errorf("%w: it is for plan v9, not v1; its plan_hash is not the hash of plan.json", applied)),
			[]string{"the plan version was already applied", "it is for plan v9, not v1", "its plan_hash is not the hash of plan.json"}},
		{"a colon that is the layer's own stays",
			messages.AwaitingInput(errors.New("1 check failed: Site; missing: Org API key")),
			[]string{"1 check failed: Site", "missing: Org API key"}},
		{"a single word labels the line after it",
			fmt.Errorf("--stdin: %w", errors.New("line 2: want NAME=value")),
			[]string{"--stdin: line 2: want NAME=value"}},
		{"an error in the middle of a sentence is not cut out of it",
			fmt.Errorf("plan is %w, so nothing was read", fmt.Errorf("not %w", errors.New("implemented yet"))),
			[]string{"plan is not implemented yet, so nothing was read"}},
		{"two errors in one layer",
			fmt.Errorf("%w: %w", notFound, errors.New("the folder is empty")),
			[]string{"workspace not found", "the folder is empty"}},
		{"errors joined",
			errors.Join(notFound, fmt.Errorf("writing the report: %w", errors.New("the disk is full"))),
			[]string{"workspace not found", "writing the report", "the disk is full"}},
		{"an API call, with its request ID on the line of the reason",
			fmt.Errorf("reading PagerDuty: %w", &httperr.Error{Family: "pagerduty", Method: "GET", Path: "/users", Status: 403,
				RequestID: "abc", Kind: httperr.ErrForbidden}),
			[]string{"reading PagerDuty", "GET pagerduty /users: 403", "the credential is not allowed to make this call (request abc)"}},
		{"words of the error that also come before it",
			fmt.Errorf("not found is what the API said: %w", errors.New("not found")),
			[]string{"not found is what the API said", "not found"}},
		{"an error without layers", errors.New("the passphrases did not match"), []string{"the passphrases did not match"}},
	} {
		got := messages.Layers(c.err)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got  %q\n want %q", c.name, got, c.want)
		}
		// Only joints go: the words are all there, in their order.
		rest := c.err.Error()
		for _, line := range got {
			for _, word := range strings.Fields(line) {
				i := strings.Index(rest, strings.Trim(word, ":"))
				if i < 0 {
					t.Errorf("%s: %q is not in %q, or not in this order", c.name, word, c.err)
					break
				}
				rest = rest[i:]
			}
		}
	}
	if got := messages.Layers(nil); got != nil {
		t.Errorf("no error: got %q", got)
	}
}

// Taking an error apart leaves it as it was.
func TestLayersLeavesTheErrorAlone(t *testing.T) {
	a, b := errors.New("first"), errors.New("second")
	joined := errors.Join(a, nil, b)
	messages.Layers(joined)
	if !errors.Is(joined, a) || !errors.Is(joined, b) || joined.Error() != "first\nsecond" {
		t.Errorf("the joined error changed: %q", joined)
	}
}
