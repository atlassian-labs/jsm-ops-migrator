package services

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
)

// selection is what a document asks of a list: its text from the end of the
// list's arguments on, with the spaces evened out.
func selection(t *testing.T, document, list string) string {
	t.Helper()
	document = strings.Join(strings.Fields(document), " ")
	_, after, found := strings.Cut(document, list+"(")
	_, fields, closed := strings.Cut(after, ")")
	if !found || !closed {
		t.Fatalf("the document has no %s list: %s", list, document)
	}
	return fields
}

// The API closes fields to some kinds of credential. The pre-flight check
// tells such a credential before the plan only while each of its probes asks
// for every field the step's own read asks for, so the two are compared here,
// where a field added to a read shows.
func TestThePreflightProbesAskForTheFieldsTheStepReads(t *testing.T) {
	f := newFakes(t)
	f.serve(nil, nil)
	if ok, err := jsm.New(f.site.Client()).HasAPI(t.Context(), testCloud, testSite, preflight.ServicesAPI); !ok || err != nil {
		t.Fatalf("the check: %v, %v", ok, err)
	}
	reads := []struct{ list, document string }{{"devOpsServices", servicesQuery}, {"allOpsgenieTeams", opsTeamsQuery}}
	reqs := f.site.Requests()
	if len(reqs) != len(reads) {
		t.Fatalf("the check made %d requests, want %d", len(reqs), len(reads))
	}
	for i, read := range reads {
		var sent struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(reqs[i].Body, &sent); err != nil {
			t.Fatal(err)
		}
		if probe, step := selection(t, sent.Query, read.list), selection(t, read.document, read.list); probe != step {
			t.Errorf("the probe of %s selects%s, and the step's read%s", read.list, probe, step)
		}
	}
}
