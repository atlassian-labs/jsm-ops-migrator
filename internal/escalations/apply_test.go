package escalations

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// writes are the requests the site got since the first before of them that
// are not reads.
func (w *world) writes(before int) []jsmfake.Request {
	var out []jsmfake.Request
	for _, r := range w.site.Requests()[before:] {
		if r.Method != http.MethodGet {
			out = append(out, r)
		}
	}
	return out
}

// ownedBy makes team-1 a team with Operations that gets the policies
// PagerDuty lists no team for, on a site whose plan is JSM Free.
func (w *world) ownedBy() {
	w.step.JSMPlan, w.step.OwnerTeam = "free", "team-1"
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
	w.escalations("team-1")
}

// renamed is the item with name in the place of its escalation's name and
// team in the place of its team.
func renamed(t *testing.T, it review.Item, name, team string) review.Item {
	t.Helper()
	p, err := payloadOf(it)
	if err != nil {
		t.Fatal(err)
	}
	p.Name, p.Team = name, team
	if it.Payload, err = json.Marshal(p); err != nil {
		t.Fatal(err)
	}
	return it
}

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

// The create is one POST to the site's global escalations. Each rule names
// the account the user's own item gave, notifies it while the alert is not
// acknowledged, and waits the minutes the plan fixed.
func TestApplyCreatesAGlobalEscalation(t *testing.T) {
	w := newWorld(t)
	w.known("U1", "U2")
	w.policies(map[string]any{
		"id": "P1", "name": "Primary", "description": "Pages the platform team", "num_loops": 2,
		"escalation_rules": []any{rule(10, user("U2"), user("U1")), rule(20, user("U1"))},
	})
	it := w.plan().item("P1")
	w.site.Answer(http.MethodPost, w.escalationsPath(""), http.StatusCreated, map[string]any{"id": "E9", "name": "Primary"})

	before := len(w.site.Requests())
	out, err := w.step.Apply(t.Context(), it, w.accounts())
	if err != nil || out.Declined || out.Status != http.StatusCreated || out.JSM == nil || *out.JSM != (review.Ref{Type: "escalation", ID: "E9"}) || len(out.Messages) != 0 {
		t.Fatalf("the outcome: %+v, %v", out, err)
	}
	sent := w.site.Requests()[before:]
	if len(sent) != 1 || sent[0].Method != http.MethodPost || sent[0].Path != w.escalationsPath("") {
		t.Fatalf("the requests: %v", sent)
	}
	if sent[0].Create != "escalation_policy" {
		t.Errorf("the create of a global escalation named the kind %q, want escalation_policy", sent[0].Create)
	}
	want := `{"name":"Primary","description":"Pages the platform team","rules":[` +
		`{"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"user","id":"account-U1"}},` +
		`{"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"user","id":"account-U2"}},` +
		`{"condition":"if-not-acked","notifyType":"default","delay":10,"recipient":{"type":"user","id":"account-U1"}}],` +
		`"enabled":true,"repeat":{"waitInterval":20,"count":2,"resetRecipientStates":false,"closeAlertAfterAll":false}}`
	if got := string(bytes.TrimSpace(sent[0].Body)); got != want {
		t.Errorf("sent %s", got)
	}

	// Two PagerDuty users with one account are one recipient of a rule.
	deps := w.accounts()
	deps[userKey("U2")] = deps[userKey("U1")]
	before = len(w.site.Requests())
	if _, err := w.step.Apply(t.Context(), it, deps); err != nil {
		t.Fatal(err)
	}
	var again createRequest
	if err := json.Unmarshal(w.site.Requests()[before].Body, &again); err != nil || len(again.Rules) != 2 || again.Rules[1].Delay != 10 {
		t.Errorf("sent the rules %+v, %v", again.Rules, err)
	}
}

// An escalation that goes to a team is created under that team, and one
// that does not repeat is sent without a repeat.
func TestApplyCreatesInTheTeam(t *testing.T) {
	w := newWorld(t)
	w.ownedBy()
	w.known("U1")
	w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"))))
	it := w.plan().item("P1")
	w.site.Answer(http.MethodPost, w.escalationsPath("team-1"), http.StatusCreated, map[string]any{"id": "E9"})

	before := len(w.site.Requests())
	out, err := w.step.Apply(t.Context(), it, w.accounts())
	if err != nil || out.JSM == nil || out.JSM.ID != "E9" {
		t.Fatalf("the outcome: %+v, %v", out, err)
	}
	sent := w.site.Requests()[before:]
	if len(sent) != 1 || sent[0].Method != http.MethodPost || sent[0].Path != w.escalationsPath("team-1") {
		t.Fatalf("the requests: %v", sent)
	}
	if sent[0].Create != "escalation_policy" {
		t.Errorf("the create of a team's escalation named the kind %q, want escalation_policy", sent[0].Create)
	}
	want := `{"name":"Primary","rules":[{"condition":"if-not-acked","notifyType":"default","delay":0,"recipient":{"type":"user","id":"account-U1"}}],"enabled":true}`
	if got := string(bytes.TrimSpace(sent[0].Body)); got != want {
		t.Errorf("sent %s", got)
	}
}

// An escalation is created with every target or not at all. A user whose
// item gave no account in this run stops the create before it is sent, and
// the item says which users.
func TestApplyDeclinesWhenATargetHasNoAccount(t *testing.T) {
	w := newWorld(t)
	w.known("U1", "U2")
	w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"), user("U2")), rule(10, user("U2"))))
	it := w.plan().item("P1")
	for name, result := range map[string]*run.Result{
		"no result":                nil,
		"left out by the admin":    {State: review.Done},
		"failed":                   {State: review.Failed},
		"declined":                 {State: review.Declined},
		"another kind of object":   {State: review.Done, JSM: &review.Ref{Type: "team", ID: "team-1"}},
		"an account without an ID": {State: review.Done, JSM: &review.Ref{Type: "user"}},
	} {
		t.Run(name, func(t *testing.T) {
			deps := w.accounts()
			delete(deps, userKey("U2"))
			if result != nil {
				deps[userKey("U2")] = *result
			}
			before := len(w.site.Requests())
			out, err := w.step.Apply(t.Context(), it, deps)
			if err != nil || !out.Declined || out.JSM != nil || len(out.Messages) != 1 {
				t.Fatalf("the outcome: %+v, %v", out, err)
			}
			if m := out.Messages[0]; m.Class != "warning" || m.Code != "target_unavailable" || !strings.Contains(m.Text, `: "U2".`) {
				t.Errorf("the message: %+v", m)
			}
			if sent := w.site.Requests()[before:]; len(sent) != 0 {
				t.Errorf("the site was sent %v", sent)
			}
		})
	}
}

// A refusal the step can tell apart is reported in its own words, next to
// the error itself. What JSM answered is never repeated, and a refusal the
// step does not know gets no words of its own.
func TestApplyExplainsRefusals(t *testing.T) {
	const marker = "zzz-said-by-jsm"
	said := func(text string) map[string]any { return map[string]any{"message": text + " " + marker} }
	for _, tc := range []struct {
		name   string
		inTeam bool
		loops  int
		fault  jsmfake.Fault
		code   string
		is     error
	}{
		{"repeat not in the plan", false, 2, jsmfake.Fault{Status: http.StatusBadRequest, Body: said("Repeat is not available for the current plan")}, "repeat_refused", httperr.ErrInvalid},
		{"global escalations not in the plan", false, 0, jsmfake.Fault{Status: http.StatusPaymentRequired, Body: said("Upgrade")}, "global_refused", httperr.ErrNotInPlan},
		{"a name that is taken, as a conflict", false, 0, jsmfake.Fault{Status: http.StatusConflict, Body: said("Conflict")}, "name_taken", httperr.ErrConflict},
		{"a name that is taken, as invalid", true, 0, jsmfake.Fault{Status: http.StatusUnprocessableEntity, Body: said("An escalation with this name already exists")}, "name_taken", httperr.ErrInvalid},
		{"a name that is taken, as a staging site answered it", true, 0, jsmfake.Fault{Status: http.StatusUnprocessableEntity, Body: said("Request could not be processed because it conflicts with the current state of the entity.")}, "name_taken", httperr.ErrInvalid},
		{"a team without Operations", true, 0, jsmfake.Fault{Status: http.StatusNotFound}, "team_without_operations", httperr.ErrNotFound},
		{"a site without global escalations", false, 0, jsmfake.Fault{Status: http.StatusNotFound}, "global_unavailable", httperr.ErrNotFound},
		{"a bad request about something else", false, 2, jsmfake.Fault{Status: http.StatusBadRequest, Body: said("The delay is not valid")}, "", httperr.ErrInvalid},
		// A repeat JSM refuses for its own values is not one the plan lacks.
		{"a bad request about the repeat itself", false, 2, jsmfake.Fault{Status: http.StatusBadRequest, Body: said("The repeat wait interval is invalid")}, "", httperr.ErrInvalid},
		{"a bad request without a repeat", false, 0, jsmfake.Fault{Status: http.StatusBadRequest, Body: said("Repeat is not available for the current plan")}, "", httperr.ErrInvalid},
		{"an invalid request about something else", false, 0, jsmfake.Fault{Status: http.StatusUnprocessableEntity, Body: said("The recipient is not valid")}, "", httperr.ErrInvalid},
		{"a plan that lacks something of a team", true, 0, jsmfake.Fault{Status: http.StatusPaymentRequired}, "", httperr.ErrNotInPlan},
		{"no answer", false, 0, jsmfake.Fault{Status: http.StatusServiceUnavailable}, "", httperr.ErrUnknownOutcome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			team := ""
			if tc.inTeam {
				w.ownedBy()
				team = "team-1"
			}
			w.known("U1")
			w.policies(policyOf("P1", "Primary", tc.loops, rule(10, user("U1"))))
			it := w.plan().item("P1")
			w.site.Fail(http.MethodPost, w.escalationsPath(team), tc.fault)

			before := len(w.site.Requests())
			out, err := w.step.Apply(t.Context(), it, w.accounts())
			if !errors.Is(err, tc.is) || out.Declined || out.JSM != nil {
				t.Fatalf("the outcome: %+v, %v", out, err)
			}
			if sent := w.writes(before); len(sent) != 1 {
				t.Errorf("the create was sent %d times", len(sent))
			}
			if tc.code == "" {
				if len(out.Messages) != 0 {
					t.Errorf("the messages: %+v", out.Messages)
				}
				return
			}
			if len(out.Messages) != 1 {
				t.Fatalf("the messages: %+v", out.Messages)
			}
			if m := out.Messages[0]; m.Class != "warning" || m.Code != tc.code || strings.Contains(m.Text, marker) || !strings.Contains(m.Text, "was not created") {
				t.Errorf("the message: %+v", m)
			}
		})
	}
}

// A JSM Free site stated as a paid one lists its global escalations and
// refuses only the create. The refusal names both settings that send the
// policy to a team: with the owner team alone the next plan makes the same
// global create.
func TestAGlobalCreateThePlanRefusesNamesBothSettings(t *testing.T) {
	w := newWorld(t)
	w.step.JSMPlan = "standard"
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
	w.escalations("team-1")
	w.known("U1")
	w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"))))
	it := w.plan().item("P1")
	w.site.Fail(http.MethodPost, w.escalationsPath(""), jsmfake.Fault{Status: http.StatusPaymentRequired})

	out, err := w.step.Apply(t.Context(), it, w.accounts())
	if !errors.Is(err, httperr.ErrNotInPlan) || len(out.Messages) != 1 || out.Messages[0].Code != "global_refused" {
		t.Fatalf("the outcome: %+v, %v", out, err)
	}
	for _, setting := range []string{"--jsm-plan free", "--escalation-owner-team"} {
		if text := out.Messages[0].Text; !strings.Contains(text, setting) {
			t.Errorf("the message does not name %s: %s", setting, text)
		}
	}

	w.step.OwnerTeam = "team-1"
	if got := w.plan().create("P1"); got.Team != "" {
		t.Errorf("with the owner team alone P1 goes to %q", got.Team)
	}
	w.step.JSMPlan = "free"
	if got := w.plan().create("P1"); got.Team != "team-1" {
		t.Errorf("with both settings P1 goes to %q", got.Team)
	}
}

// A refusal about a name the run's texts cannot show says where the name is,
// and not that it is withheld: the create was sent under it.
func TestApplyDoesNotCallAKeptNameWithheld(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(policyOf("P1", "Basic Escalation", 0, rule(10, user("U1"))))
	it := w.plan().item("P1")
	w.site.Fail(http.MethodPost, w.escalationsPath(""), jsmfake.Fault{Status: http.StatusConflict})

	before := len(w.site.Requests())
	out, err := w.step.Apply(t.Context(), it, w.accounts())
	if !errors.Is(err, httperr.ErrConflict) || len(out.Messages) != 1 || out.Messages[0].Code != "name_taken" {
		t.Fatalf("the outcome: %+v, %v", out, err)
	}
	if text := out.Messages[0].Text; !strings.Contains(text, unshown) || strings.Contains(text, "withheld") || strings.Contains(text, "Basic") {
		t.Errorf("the message: %s", text)
	}
	var sent createRequest
	if writes := w.writes(before); len(writes) != 1 || json.Unmarshal(writes[0].Body, &sent) != nil || sent.Name != "Basic Escalation" {
		t.Errorf("sent %+v", sent)
	}
}

// A create JSM answers without an ID names no object, and neither does one
// whose ID cannot be part of a path, so the engine looks the escalation up
// before it records a link to it.
func TestApplyWithoutAnIDNamesNoObject(t *testing.T) {
	for name, answer := range map[string]map[string]any{
		"no ID":                    {"name": "Primary"},
		"an ID that is not a path": {"id": "a/b"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.known("U1")
			w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"))))
			it := w.plan().item("P1")
			w.site.Answer(http.MethodPost, w.escalationsPath(""), http.StatusCreated, answer)
			out, err := w.step.Apply(t.Context(), it, w.accounts())
			if err != nil || out.JSM != nil || out.Declined || out.Status != http.StatusCreated {
				t.Errorf("the outcome: %+v, %v", out, err)
			}
		})
	}
}

// An item that is not one of the step's creates is refused before any call.
func TestApplyRefusesAnItemItDidNotPlan(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"))))
	it := w.plan().item("P1")
	manual, empty, elsewhere := it, it, renamed(t, it, "Primary", "a/b")
	manual.Action = review.Manual
	empty.Payload = []byte(`{"name":"Primary","rules":[]}`)
	before := len(w.site.Requests())
	for name, bad := range map[string]review.Item{"not a create": manual, "no rules": empty, "a team that is not a path": elsewhere} {
		if _, err := w.step.Apply(t.Context(), bad, w.accounts()); !errors.Is(err, errInvalid) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := w.step.Lookup(t.Context(), bad, nil, nil); !errors.Is(err, errInvalid) {
			t.Errorf("%s, looked up: %v", name, err)
		}
	}
	if sent := w.site.Requests()[before:]; len(sent) != 0 {
		t.Errorf("the site was sent %v", sent)
	}
}

// as is what JSM lists of an escalation named name that is enabled and
// notifies the account of U1 at once, which is what the items of these tests
// create.
func as(id, name string) map[string]any {
	return map[string]any{"id": id, "name": name, "enabled": true, "rules": []any{rules("account-U1", 0)}}
}

// rules is one rule as JSM lists it.
func rules(account string, delay int) map[string]any {
	return map[string]any{"condition": "if-not-acked", "notifyType": "default", "delay": delay, "recipient": map[string]any{"type": "user", "id": account}}
}

// A lookup finds the escalation by the name the plan fixed, where the item
// sends it. One the site had when the plan was made is not the one the
// create made, and two with the name cannot be told apart. Nor is one with
// the name the create's when it is not what the create makes: someone else
// can have made it since the plan, and the policy would be linked to it for
// good.
func TestLookup(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams"), http.StatusOK, []any{map[string]any{"teamId": "team-1"}})
	w.escalations("team-1")
	existing := map[string]any{"id": "E1", "name": "Existing"}
	w.escalations("", existing)
	w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"))))
	p := w.plan()
	it := p.item("P1")
	made := as("E9", "Primary")
	differing := func(change func(e map[string]any)) map[string]any {
		e := as("E9", "Primary")
		change(e)
		return e
	}

	for _, tc := range []struct {
		name   string
		it     review.Item
		team   string
		listed []map[string]any
		want   run.Lookup
	}{
		{"not there", it, "", []map[string]any{existing}, run.Lookup{Outcome: run.LookupNotFound}},
		{"there", it, "", []map[string]any{existing, made}, run.Lookup{Outcome: run.LookupFound, JSM: &review.Ref{Type: "escalation", ID: "E9"}}},
		{"a name that only starts the same", it, "", []map[string]any{{"id": "E9", "name": "Primary "}}, run.Lookup{Outcome: run.LookupNotFound}},
		{"a name in other letter case", it, "", []map[string]any{{"id": "E9", "name": "primary"}}, run.Lookup{Outcome: run.LookupNotFound}},
		{"an ID that is not a path", it, "", []map[string]any{{"id": "a/b", "name": "Primary"}}, run.Lookup{Outcome: run.LookupNotFound}},
		{"two with the name", it, "", []map[string]any{made, as("E10", "Primary")}, run.Lookup{}},
		{"one with the name that is disabled", it, "", []map[string]any{differing(func(e map[string]any) { e["enabled"] = false })}, run.Lookup{}},
		{"one with the name that notifies someone else", it, "", []map[string]any{differing(func(e map[string]any) { e["rules"] = []any{rules("account-U2", 0)} })}, run.Lookup{}},
		{"one with the name that notifies later", it, "", []map[string]any{differing(func(e map[string]any) { e["rules"] = []any{rules("account-U1", 5)} })}, run.Lookup{}},
		{"one with the name and a rule more", it, "", []map[string]any{differing(func(e map[string]any) { e["rules"] = []any{rules("account-U1", 0), rules("account-U2", 5)} })}, run.Lookup{}},
		{"one with the name and nothing else", it, "", []map[string]any{{"id": "E9", "name": "Primary"}}, run.Lookup{}},
		{"the create's next to one that is not", it, "", []map[string]any{made, {"id": "E10", "name": "Primary"}}, run.Lookup{}},
		{"only the one the site had at plan time", renamed(t, it, "Existing", ""), "", []map[string]any{existing}, run.Lookup{Outcome: run.LookupNotFound}},
		{"a new one next to the one the site had", renamed(t, it, "Existing", ""), "", []map[string]any{existing, as("E9", "Existing")},
			run.Lookup{Outcome: run.LookupFound, JSM: &review.Ref{Type: "escalation", ID: "E9"}}},
		{"in the team", renamed(t, it, "Primary", "team-1"), "team-1", []map[string]any{made}, run.Lookup{Outcome: run.LookupFound, JSM: &review.Ref{Type: "escalation", ID: "E9"}}},
		{"in the team, when only the site has it", renamed(t, it, "Primary", "team-1"), "", []map[string]any{made}, run.Lookup{Outcome: run.LookupNotFound}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.escalations("")
			w.escalations("team-1")
			w.escalations(tc.team, tc.listed...)
			got, err := w.step.Lookup(t.Context(), tc.it, w.accounts(), p.target)
			if err != nil || got.Outcome != tc.want.Outcome || (got.JSM == nil) != (tc.want.JSM == nil) || (got.JSM != nil && *got.JSM != *tc.want.JSM) {
				t.Errorf("found %+v (%v), %v", got, got.JSM, err)
			}
		})
	}

	t.Run("without the escalations the site had at plan time", func(t *testing.T) {
		w.escalations("", made)
		before := len(w.site.Requests())
		got, err := w.step.Lookup(t.Context(), it, nil, nil)
		if err != nil || got != (run.Lookup{}) {
			t.Errorf("found %+v, %v", got, err)
		}
		if sent := w.site.Requests()[before:]; len(sent) != 0 {
			t.Errorf("the site was sent %v", sent)
		}
	})
	t.Run("without an account for a user", func(t *testing.T) {
		w.escalations("", made)
		before := len(w.site.Requests())
		got, err := w.step.Lookup(t.Context(), it, nil, p.target)
		if err != nil || got != (run.Lookup{}) {
			t.Errorf("found %+v, %v", got, err)
		}
		if sent := w.site.Requests()[before:]; len(sent) != 0 {
			t.Errorf("the site was sent %v", sent)
		}
	})
	t.Run("a list that fails", func(t *testing.T) {
		w.site.Fail(http.MethodGet, w.escalationsPath(""), jsmfake.Fault{Status: http.StatusForbidden})
		if got, err := w.step.Lookup(t.Context(), it, w.accounts(), p.target); !errors.Is(err, httperr.ErrForbidden) || got != (run.Lookup{}) {
			t.Errorf("found %+v, %v", got, err)
		}
	})
}

// An escalation that repeats is the create's only with the create's repeat.
// One that does not repeat is not asked for the repeat JSM lists for it.
func TestLookupComparesTheRepeat(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(
		policyOf("P1", "Repeats", 2, rule(10, user("U1"))),
		policyOf("P2", "Runs once", 0, rule(10, user("U1"))),
	)
	p := w.plan()
	repeating := func(name string, count, wait int, also ...string) map[string]any {
		repeat := map[string]any{"count": count, "waitInterval": wait, "resetRecipientStates": false, "closeAlertAfterAll": false}
		for _, setting := range also {
			repeat[setting] = true
		}
		e := as("E9", name)
		e["repeat"] = repeat
		return e
	}
	// A site lists the repeat of an escalation that has none as null.
	once := as("E9", "Runs once")
	once["repeat"] = nil
	found := run.Lookup{Outcome: run.LookupFound, JSM: &review.Ref{Type: "escalation", ID: "E9"}}
	for _, tc := range []struct {
		name   string
		policy string
		listed map[string]any
		want   run.Lookup
	}{
		{"the same repeat", "P1", repeating("Repeats", 2, 10), found},
		{"another count", "P1", repeating("Repeats", 3, 10), run.Lookup{}},
		{"another wait", "P1", repeating("Repeats", 2, 5), run.Lookup{}},
		{"no repeat", "P1", as("E9", "Repeats"), run.Lookup{}},
		{"one that resets the states of its recipients", "P1", repeating("Repeats", 2, 10, "resetRecipientStates"), run.Lookup{}},
		{"one that closes the alert after its last repeat", "P1", repeating("Repeats", 2, 10, "closeAlertAfterAll"), run.Lookup{}},
		{"a repeat listed as null for one that has none", "P2", once, found},
		{"a repeat that is off for one that has none", "P2", repeating("Runs once", 0, 0), found},
		{"a repeat for one that has none", "P2", repeating("Runs once", 3, 10), run.Lookup{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.escalations("", tc.listed)
			got, err := w.step.Lookup(t.Context(), p.item(tc.policy), w.accounts(), p.target)
			if err != nil || got.Outcome != tc.want.Outcome || (got.JSM == nil) != (tc.want.JSM == nil) {
				t.Errorf("found %+v (%v), %v", got, got.JSM, err)
			}
		})
	}
}

// The description is part of what a create makes, so an escalation with the
// name, the rules and the repeat of the create and another description is
// someone else's. The space around a description says nothing, and a site
// can list an escalation that has none with a null.
func TestLookupComparesTheDescription(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	described := policyOf("P1", "Primary", 0, rule(10, user("U1")))
	described["description"] = "Escalation for the checkout service"
	w.policies(described, policyOf("P2", "Plain", 0, rule(10, user("U1"))))
	p := w.plan()
	saying := func(name string, description any) map[string]any {
		e := as("E9", name)
		e["description"] = description
		return e
	}
	found := run.Lookup{Outcome: run.LookupFound, JSM: &review.Ref{Type: "escalation", ID: "E9"}}
	for _, tc := range []struct {
		name   string
		policy string
		listed map[string]any
		want   run.Lookup
	}{
		{"the same description", "P1", saying("Primary", "Escalation for the checkout service"), found},
		{"the same description with space around it", "P1", saying("Primary", " Escalation for the checkout service\n"), found},
		{"another description", "P1", saying("Primary", "Escalation for the payments service"), run.Lookup{}},
		{"no description", "P1", as("E9", "Primary"), run.Lookup{}},
		{"a description listed as null for one that has none", "P2", saying("Plain", nil), found},
		{"a description for one that has none", "P2", saying("Plain", "Made by hand"), run.Lookup{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.escalations("", tc.listed)
			got, err := w.step.Lookup(t.Context(), p.item(tc.policy), w.accounts(), p.target)
			if err != nil || got.Outcome != tc.want.Outcome || (got.JSM == nil) != (tc.want.JSM == nil) {
				t.Errorf("found %+v (%v), %v", got, got.JSM, err)
			}
		})
	}
}

// A plan reviewed for one JSM plan is not run under another where that
// changes what its items do: JSM Free has neither global escalations nor
// repeat, and JSM Standard has no repeat. A command that states no JSM plan
// checks the items too, and must not be refused.
func TestCheckItemConfig(t *testing.T) {
	w := newWorld(t)
	w.known("U1")
	w.policies(policyOf("P1", "Primary", 0, rule(10, user("U1"))), policyOf("P2", "Repeats", 2, rule(10, user("U1"))))
	paid, repeating := w.plan().item("P1"), w.plan().item("P2")
	w.ownedBy()
	free := w.plan().item("P1")

	for _, tc := range []struct {
		name    string
		it      review.Item
		current string
		refused bool
	}{
		{"the same plan", paid, "premium", false},
		{"another plan that is not Free", paid, "standard", false},
		{"another plan with repeat, for an escalation that repeats", repeating, "enterprise", false},
		{"JSM Standard, for an escalation that repeats", repeating, "standard", true},
		{"no plan stated", paid, "", false},
		{"Free, after a plan that is not", paid, "free", true},
		{"Free again", free, "free", false},
		{"no plan stated, after Free", free, "", false},
		{"a plan that is not Free, after Free", free, "enterprise", true},
	} {
		err := Step{JSMPlan: tc.current}.CheckItemConfig(tc.it)
		if (err != nil) != tc.refused {
			t.Errorf("%s: %v", tc.name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "--jsm-plan") {
			t.Errorf("%s: the refusal does not name the setting: %v", tc.name, err)
		}
	}
	paid.Payload = []byte(`{}`)
	if err := (Step{JSMPlan: "premium"}).CheckItemConfig(paid); !errors.Is(err, errInvalid) {
		t.Errorf("an item without an escalation: %v", err)
	}
}
