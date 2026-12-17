package escalations

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// The escalation of an item is kept in the plan and read back by a later
// command, which can be a newer build, so the form it is kept in is fixed: a
// field renamed here would leave a reviewed plan without its escalation.
func TestAnItemKeepsItsEscalationInAFixedForm(t *testing.T) {
	kept := `{"name":"Primary","description":"Pages the responder","team":"team-1","team_of":"T1",` +
		`"rules":[{"delay":0,"user":"U1"},{"delay":10,"user":"U2"}],"repeat":{"count":2,"wait_interval":10},"jsm_plan":"standard"}`
	want := payload{
		Name: "Primary", Description: "Pages the responder", Team: "team-1", TeamOf: "T1",
		Rules:  []rulePayload{{Delay: 0, User: "U1"}, {Delay: 10, User: "U2"}},
		Repeat: &repeatPayload{Count: 2, WaitInterval: 10}, JSMPlan: "standard",
	}
	got, err := payloadOf(review.Item{Action: review.Create, Payload: []byte(kept)})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read as %+v, %v", got, err)
	}
	if written, err := json.Marshal(want); err != nil || string(written) != kept {
		t.Errorf("written as %s, %v", written, err)
	}

	// An item that creates nothing, or whose escalation has no name, no rule
	// or a team that is not one segment of a path, holds no escalation.
	rules := `"rules":[{"delay":0,"user":"U1"}]`
	for name, it := range map[string]review.Item{
		"not a create":                 {Action: review.Manual, Payload: []byte(kept)},
		"no payload":                   {Action: review.Create},
		"no name":                      {Action: review.Create, Payload: []byte(`{` + rules + `}`)},
		"no rule":                      {Action: review.Create, Payload: []byte(`{"name":"Primary","rules":[]}`)},
		"a team with a path":           {Action: review.Create, Payload: []byte(`{"name":"Primary","team":"a/b",` + rules + `}`)},
		"a PagerDuty team with a path": {Action: review.Create, Payload: []byte(`{"name":"Primary","team_of":"..",` + rules + `}`)},
	} {
		if _, err := payloadOf(it); !errors.Is(err, errInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
