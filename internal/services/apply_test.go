package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// teamsStep stands for the step that migrates teams: its run links each
// PagerDuty team to a JSM team, which is where the services step finds a
// service's owner.
type teamsStep map[string]string

func (teamsStep) Name() string { return "teams" }

func (teamsStep) Read(context.Context, review.Side, *discover.Writer) error { return nil }

func (s teamsStep) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	var p run.Planned
	for _, id := range []string{"PT1", "PT2"} {
		if s[id] != "" {
			p.Items = append(p.Items, review.Item{Key: "teams/" + id, Action: review.Map, Summary: "Link the team.",
				PagerDuty: &review.Ref{Type: refTeam, ID: id}, JSM: &review.Ref{Type: refTeam, ID: s[id]}})
		}
	}
	return p, nil
}

func (teamsStep) Apply(context.Context, review.Item, run.Results) (run.Outcome, error) {
	return run.Outcome{}, errors.New("the teams of these tests need no call")
}

func (teamsStep) Lookup(context.Context, review.Item, run.Results, *discover.Snapshot) (run.Lookup, error) {
	return run.Lookup{}, errors.New("the teams of these tests need no call")
}

// siteState is the site's services as its API serves and changes them.
type siteState struct {
	teams    []any
	services []*siteEntry
	made     int
	// inputs are the inputs of the creates the site received, and owners and
	// deletes count the owner calls and the deletes it received.
	inputs          []json.RawMessage
	owners, deletes int

	// What the next calls do instead of answering that they took effect:
	// refuse with a reason, or take effect and then lose the answer to a
	// failure behind the API.
	refuseCreate, refuseOwner, refuseDelete string
	loseCreate, loseOwner                   bool
	// dropCreate and dropOwner lose a call before it takes effect.
	dropCreate, dropOwner bool
	// failRead makes the read of one service fail behind the API, and
	// forbidRead makes the site refuse it to the credential.
	failRead, forbidRead bool
	// onRead, when set, is called while one service is read, before the read
	// is answered.
	onRead func()
	// ownAtCreate gives every new service this owner, as someone working in
	// JSM at the same time could.
	ownAtCreate string
	// ownerUnnamed makes the site say that a service has an owner without
	// naming the team.
	ownerUnnamed bool
	// unnamedCreate makes a create answer that it succeeded without naming
	// the service it made.
	unnamedCreate bool
}

type siteEntry struct{ id, name, owner string }

// String shows a service in a failure as it is, where a pointer would show
// only that it is the same one.
func (e *siteEntry) String() string {
	return fmt.Sprintf("{%s %q owner %q}", e.id, e.name, e.owner)
}

func (s *siteState) find(id any) int {
	return slices.IndexFunc(s.services, func(e *siteEntry) bool { return e.id == id })
}

func (s *siteState) listed(e *siteEntry) map[string]any {
	out := map[string]any{"id": e.id, "name": e.name, "opsgenieTeamRelationship": nil}
	switch {
	case e.owner == "":
	case s.ownerUnnamed:
		out["opsgenieTeamRelationship"] = map[string]any{"opsgenieTeam": nil}
	default:
		out["opsgenieTeamRelationship"] = map[string]any{"opsgenieTeam": map[string]any{"id": e.owner, "url": s.link(e.owner)}}
	}
	return out
}

// link is the link of Opsgenie team ari as the site lists the team, which is
// where a read finds the JSM team of a service's owner. With any other link
// every plan would take a service's own team for another one. A team the
// site does not list has none.
func (s *siteState) link(ari string) any {
	for _, t := range s.teams {
		if team := t.(map[string]any); team["id"] == ari {
			return team["url"]
		}
	}
	return nil
}

func refused(reason string) jsmfake.GraphQLAnswer {
	return jsmfake.GraphQLAnswer{Data: map[string]any{"success": false, "errors": []any{map[string]any{"message": reason, "extensions": map[string]any{"statusCode": 400}}}}}
}

// nameTaken is what the site of these tests says to a create under a name
// one of its services has.
const nameTaken = "A service with this name already exists."

func lost() jsmfake.GraphQLAnswer {
	return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("The service behind the gateway did not answer in time.", 504, "UpstreamTimeout")}}
}

// serveState makes the site of f the one state describes.
func (f *fakes) serveState(state *siteState) {
	input := func(r jsmfake.GraphQLRequest) map[string]any { return r.Variables["input"].(map[string]any) }
	f.site.GraphQL("opsgenie", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"allOpsgenieTeams": f.site.Connection(r, state.teams)}}
	})
	f.site.GraphQL("devOpsServices", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		var items []any
		filter, _ := r.Variables["filter"].(map[string]any)
		for _, e := range state.services {
			if filter == nil || strings.Contains(strings.ToLower(e.name), strings.ToLower(filter["nameContains"].(string))) {
				items = append(items, state.listed(e))
			}
		}
		return jsmfake.GraphQLAnswer{Data: f.site.Connection(r, items)}
	})
	f.site.GraphQL("devOpsService", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		if state.onRead != nil {
			state.onRead()
		}
		switch {
		case state.failRead:
			return lost()
		case state.forbidRead:
			return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("The credential cannot see this service.", 403, "Forbidden")}}
		}
		if i := state.find(r.Variables["id"]); i >= 0 {
			return jsmfake.GraphQLAnswer{Data: state.listed(state.services[i])}
		}
		return jsmfake.GraphQLAnswer{}
	})
	f.site.GraphQL("createDevOpsService", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		raw, _ := json.Marshal(input(r))
		state.inputs = append(state.inputs, raw)
		name := input(r)["name"].(string)
		switch {
		case state.refuseCreate != "":
			return refused(state.refuseCreate)
		case state.dropCreate:
			return lost()
		case slices.ContainsFunc(state.services, func(e *siteEntry) bool { return e.name == name }):
			// Atlassian's guide for creating a service asks for a name that
			// is unique in the site's schema, so this site takes no second
			// service of a name it has, exactly as written. That is the
			// guide's rule and not an answer anyone saw: what a real site
			// says to such a create was never tried.
			return refused(nameTaken)
		}
		state.made++
		e := &siteEntry{id: serviceARI(100 + state.made), name: name, owner: state.ownAtCreate}
		state.services = append(state.services, e)
		switch {
		case state.loseCreate:
			return lost()
		case state.unnamedCreate:
			return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "errors": nil, "service": nil}}
		}
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "errors": nil, "service": map[string]any{"id": e.id}}}
	})
	f.site.GraphQL("createDevOpsServiceAndOpsgenieTeamRelationship", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		state.owners++
		i := state.find(input(r)["serviceId"])
		switch {
		case state.refuseOwner != "":
			return refused(state.refuseOwner)
		case state.dropOwner:
			return lost()
		case i < 0:
			return refused("The service does not exist.")
		case state.services[i].owner != "":
			return refused("A service can be related to no more than one Opsgenie team.")
		}
		state.services[i].owner = input(r)["opsgenieTeamId"].(string)
		if state.loseOwner {
			return lost()
		}
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "errors": nil}}
	})
	f.site.GraphQL("deleteDevOpsService", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		state.deletes++
		i := state.find(input(r)["id"])
		if state.refuseDelete != "" || i < 0 {
			return refused(state.refuseDelete + "The service cannot be deleted.")
		}
		state.services = slices.Delete(state.services, i, i+1)
		return jsmfake.GraphQLAnswer{Data: map[string]any{"success": true, "errors": nil}}
	})
}

// migration is a workspace in which an earlier run migrated the teams: PT1
// is JSM team-1, which has Operations, and PT2 is team-2, which has none.
type migration struct {
	t      *testing.T
	f      *fakes
	site   *siteState
	engine *run.Engine
}

var clock = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

func newMigration(t *testing.T) *migration {
	t.Helper()
	ws, err := store.OpenWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), ws, testkit.NewMemoryKeyProvider(), store.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := &migration{t: t, f: newFakes(t), site: &siteState{teams: []any{siteTeam(1, "team-1")}}}
	m.f.serveState(m.site)
	m.engine = &run.Engine{Store: st, Workspace: ws, Accounts: accounts, Now: func() time.Time { return clock }}
	m.pagerDuty()
	if r := m.apply(m.plan()); len(r.Entries) != 2 || r.Entries[0].State != review.Done {
		t.Fatalf("the run that links the teams: %+v", r)
	}
	return m
}

// pagerDuty makes services the account's services.
func (m *migration) pagerDuty(services ...any) {
	m.f.pd.List("/services", "services", services)
}

func (m *migration) plan() *run.PlanVersion {
	m.t.Helper()
	ctx := context.Background()
	// The step is taken again at every plan, as a command builds it anew, so
	// a test can change the operator's choices between two plans.
	m.engine.Steps = []run.Step{teamsStep{"PT1": "team-1", "PT2": "team-2"}, m.f.step}
	source, err := m.engine.Read(ctx, review.PagerDuty)
	if err != nil {
		m.t.Fatal(err)
	}
	target, err := m.engine.Read(ctx, review.JSM)
	if err != nil {
		m.t.Fatal(err)
	}
	res, err := m.engine.Plan(ctx, source, target)
	if err != nil {
		m.t.Fatal(err)
	}
	return res.Version
}

// apply confirms v, accepting its warnings, and runs it.
func (m *migration) apply(v *run.PlanVersion) review.Run {
	m.t.Helper()
	return m.applyIn(context.Background(), v)
}

// applyIn is apply for a run that ends with ctx, as the run of a command
// that the operator stops does.
func (m *migration) applyIn(ctx context.Context, v *run.PlanVersion) review.Run {
	m.t.Helper()
	c := review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "account-1", At: clock, Via: review.ViaFile}
	for _, msg := range v.Plan.Messages {
		if msg.Class == messages.Warning {
			c.Accepted = append(c.Accepted, review.Accepted{ID: msg.ID(), Reason: "known and accepted"})
		}
	}
	res, err := m.engine.Apply(ctx, v, c)
	if err != nil {
		m.t.Fatal(err)
	}
	return res.Record
}

// entry returns the run's entry for key, which must be there.
func entry(t *testing.T, r review.Run, key string) review.Entry {
	t.Helper()
	for _, e := range r.Entries {
		if e.Key == key {
			return e
		}
	}
	t.Fatalf("the run has no entry %s", key)
	return review.Entry{}
}

func codes(e review.Entry) []string {
	out := make([]string, len(e.Messages))
	for i, m := range e.Messages {
		out[i] = string(m.Class) + " " + m.Code
	}
	return out
}

// planned are the services items of v, as "key action".
func planned(v *run.PlanVersion) []string {
	var out []string
	for _, it := range v.Plan.Items {
		if it.Step() == "services" {
			out = append(out, it.Key+" "+string(it.Action))
		}
	}
	return out
}

// noted are the messages of v about the PagerDuty service id, about its item
// or its owner's, as "class code".
func noted(v *run.PlanVersion, id string) []string {
	var out []string
	for _, msg := range v.Plan.Messages {
		if msg.Item == serviceKey(id) || msg.Item == ownerKey(id) {
			out = append(out, string(msg.Class)+" "+msg.Code)
		}
	}
	return out
}

var high = map[string]any{"type": "constant", "urgency": "high"}

// checkout is a PagerDuty service of team PT1, and search one without a team.
var (
	checkout = map[string]any{"id": "PSVC1", "name": "Checkout API", "description": "Takes the payments.", "status": "active",
		"incident_urgency_rule": high, "teams": []any{map[string]string{"id": "PT1", "summary": "Payments"}}}
	search = map[string]any{"id": "PSVC2", "name": "Search", "status": "active", "incident_urgency_rule": high}
)

func TestApplyCreatesEachServiceAndGivesItItsOwner(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout, search)

	v := m.plan()
	if got, want := planned(v), []string{"services/PSVC1 create", "services/owner/PSVC1 create", "services/PSVC2 create"}; !slices.Equal(got, want) || v.Blockers != 0 {
		t.Fatalf("planned %v with %d blockers, want %v", got, v.Blockers, want)
	}
	r := m.apply(v)
	for key, want := range map[string]review.Ref{
		"services/PSVC1":       {Type: refService, ID: serviceARI(101)},
		"services/owner/PSVC1": {Type: refTeam, ID: "team-1"},
		"services/PSVC2":       {Type: refService, ID: serviceARI(102)},
	} {
		if e := entry(t, r, key); e.State != review.Done || e.JSM == nil || *e.JSM != want || e.Status != 200 || e.Attempts != 1 {
			t.Errorf("%s: %+v", key, e)
		}
	}
	// What the site was asked to create: Tier 3, a Software Service, and the
	// owner team as responders, named as an Atlassian team.
	want := []string{
		`{"cloudId":"cloud-1","description":"Takes the payments.","name":"Checkout API","properties":[{"key":"responders","value":{"teams":["ari:cloud:identity::team/team-1"]}}],"serviceTier":{"level":3},"serviceType":{"key":"SOFTWARE_SERVICES"}}`,
		`{"cloudId":"cloud-1","name":"Search","serviceTier":{"level":3},"serviceType":{"key":"SOFTWARE_SERVICES"}}`,
	}
	for i, raw := range m.site.inputs {
		if string(raw) != want[i] {
			t.Errorf("create %d was sent\n%s\nwant\n%s", i, raw, want[i])
		}
	}
	// The owner is named as the Opsgenie team of that JSM team.
	if len(m.site.services) != 2 || m.site.services[0].owner != opsTeamARI(1) || m.site.services[1].owner != "" {
		t.Errorf("the site's services: %+v", m.site.services)
	}

	// The next plan finds both, by the links the run recorded, and has no
	// call to make and nothing to accept. It reads the owner the run set as
	// the service's own team, so it has nothing to say about the service.
	again := m.plan()
	if got := planned(again); !slices.Equal(got, []string{"services/PSVC1 map", "services/PSVC2 map"}) || again.Calls != 0 || again.Warnings != 0 {
		t.Errorf("the next plan: %v with %d calls and %d warnings", got, again.Calls, again.Warnings)
	}
	if got := noted(again, "PSVC1"); len(got) != 0 {
		t.Errorf("the next plan says %v about the service whose owner the run set", got)
	}
	if len(m.site.inputs) != 2 {
		t.Errorf("%d creates were sent", len(m.site.inputs))
	}
}

func TestAServiceWhoseOwnerIsRefusedIsRolledBack(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.refuseOwner = "The Opsgenie team must exist on the same site as the service."

	r := m.apply(m.plan())
	if e := entry(t, r, "services/PSVC1"); e.State != review.Done {
		t.Fatalf("the create: %+v", e)
	}
	owner := entry(t, r, "services/owner/PSVC1")
	if owner.State != review.Failed || owner.JSM != nil || owner.Status != 0 ||
		!slices.Equal(codes(owner), []string{"information rolled_back", "warning call_failed"}) {
		t.Errorf("the owner: %+v", owner)
	}
	if !strings.Contains(fmt.Sprint(owner.Messages), "must exist on the same site") {
		t.Errorf("the API's reason is not reported: %v", owner.Messages)
	}
	if len(m.site.services) != 0 {
		t.Fatalf("the service was not deleted: %+v", m.site.services)
	}

	// The next plan starts from nothing, and says why the link is gone.
	m.site.refuseOwner = ""
	v := m.plan()
	if got := planned(v); !slices.Equal(got, []string{"services/PSVC1 create", "services/owner/PSVC1 create"}) {
		t.Fatalf("the next plan: %v", got)
	}
	if !slices.ContainsFunc(v.Plan.Messages, func(msg messages.Message) bool { return msg.ID() == "services/PSVC1/linked_service_gone" }) {
		t.Errorf("the next plan does not say that the linked service is gone: %v", v.Plan.Messages)
	}
	if r = m.apply(v); entry(t, r, "services/owner/PSVC1").State != review.Done || len(m.site.services) != 1 {
		t.Errorf("the second run: %+v", r.Entries)
	}
}

func TestARollbackLooksAtTheServiceBeforeItDeletesIt(t *testing.T) {
	// Someone gave the new service an owner before the run could.
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.ownAtCreate = opsTeamARI(7)
	owner := entry(t, m.apply(m.plan()), "services/owner/PSVC1")
	if owner.State != review.Failed || !slices.Equal(codes(owner), []string{"manual_task rollback_not_made", "warning call_failed"}) || len(m.site.services) != 1 {
		t.Errorf("a service with an owner: %+v, site %+v", owner, m.site.services)
	}

	// The delete is refused: the service stays, and the operator is told.
	m = newMigration(t)
	m.pagerDuty(checkout)
	m.site.refuseOwner, m.site.refuseDelete = "No.", "Services that have incidents are kept. "
	owner = entry(t, m.apply(m.plan()), "services/owner/PSVC1")
	if owner.State != review.Failed || !slices.Equal(codes(owner), []string{"manual_task rollback_failed", "warning call_failed"}) || len(m.site.services) != 1 {
		t.Errorf("a delete that is refused: %+v, site %+v", owner, m.site.services)
	}
	if text := fmt.Sprint(owner.Messages); !strings.Contains(text, serviceARI(101)) || !strings.Contains(text, "Services that have incidents are kept.") {
		t.Errorf("the task does not name the service and the reason: %s", text)
	}
}

// The site counts the services the CLI created by the kind a request names.
// Every operation is a POST to one path, so only the create may name one:
// the owner's mutation and the rollback's delete create nothing. A create
// the API refuses names its kind too, in a 200, and is no create: the
// payload says so, and the run records no receipt for it.
func TestOnlyTheCreateOfAServiceNamesItsKind(t *testing.T) {
	named := func(m *migration, from int) map[string][]string {
		out := map[string][]string{}
		for _, r := range m.f.site.Requests()[from:] {
			var body struct {
				OperationName string `json:"operationName"`
			}
			if r.Path != jsmfake.GraphQLPath || json.Unmarshal(r.Body, &body) != nil {
				t.Fatalf("a request that is no GraphQL operation: %+v", r)
			}
			out[body.OperationName] = append(out[body.OperationName], r.Create)
		}
		return out
	}

	// A create, its owner refused, and the rollback that deletes it.
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.refuseOwner = "The Opsgenie team must exist on the same site as the service."
	v := m.plan()
	from := len(m.f.site.Requests())
	if owner := entry(t, m.apply(v), "services/owner/PSVC1"); owner.State != review.Failed || len(m.site.services) != 0 {
		t.Fatalf("the owner was not refused and rolled back: %+v, site %+v", owner, m.site.services)
	}
	got := named(m, from)
	if !slices.Equal(got["CreateService"], []string{"service"}) {
		t.Errorf("the create named %q, want service once", got["CreateService"])
	}
	for _, op := range []string{"SetServiceOwner", "DeleteService"} {
		if !slices.Equal(got[op], []string{""}) {
			t.Errorf("%s named %q, want one request that names no kind", op, got[op])
		}
	}
	for op, kinds := range got {
		if op != "CreateService" && slices.ContainsFunc(kinds, func(k string) bool { return k != "" }) {
			t.Errorf("%s named %q, and creates nothing", op, kinds)
		}
	}

	// A create the API answers 200 and refuses.
	m = newMigration(t)
	m.pagerDuty(checkout)
	m.site.refuseCreate = "Name - Text attribute value must be less than 255 characters long"
	v = m.plan()
	from = len(m.f.site.Requests())
	if create := entry(t, m.apply(v), "services/PSVC1"); create.State != review.Failed || create.Status != 0 || create.JSM != nil {
		t.Fatalf("the refused create: %+v", create)
	}
	if got := named(m, from); !slices.Equal(got["CreateService"], []string{"service"}) || len(m.site.services) != 0 {
		t.Errorf("the refused create named %q and the site has %d services, want service once and none", got["CreateService"], len(m.site.services))
	}
}

// The API answers 200 to a create it refused. Taken for a receipt, the 200
// would leave the item waiting for an object that was never made.
func TestACreateTheAPIRefusesIsAFailureAndItsOwnerIsNotSet(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.refuseCreate = "Name - Text attribute value must be less than 255 characters long"

	r := m.apply(m.plan())
	create := entry(t, r, "services/PSVC1")
	if create.State != review.Failed || create.Status != 0 || !slices.Equal(codes(create), []string{"warning call_failed"}) ||
		!strings.Contains(fmt.Sprint(create.Messages), "less than 255 characters") {
		t.Errorf("the create: %+v", create)
	}
	if owner := entry(t, r, "services/owner/PSVC1"); owner.State != review.Declined {
		t.Errorf("the owner: %+v", owner)
	}
	if r.State != review.Completed {
		t.Errorf("the run is %s", r.State)
	}
}

func TestACallWhoseAnswerIsLostIsLookedUpNotSentAgain(t *testing.T) {
	// The owner call took effect before its answer was lost. The service is
	// the one this run created and its owner the one the call names, so the
	// lookup can say that it did.
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.loseOwner = true
	r := m.apply(m.plan())
	owner := entry(t, r, "services/owner/PSVC1")
	if owner.State != review.Done || owner.JSM == nil || *owner.JSM != (review.Ref{Type: refTeam, ID: "team-1"}) ||
		!slices.Equal(codes(owner), []string{"information outcome_found"}) {
		t.Errorf("the owner: %+v", owner)
	}
	// A service whose owner may be set is never rolled back.
	if len(m.site.inputs) != 1 || len(m.site.services) != 1 || m.site.services[0].owner != opsTeamARI(1) {
		t.Errorf("the site: %d creates, %+v", len(m.site.inputs), m.site.services)
	}

	// The create took effect before its answer was lost. The site has a new
	// service of its name, and a name is not enough to take it for the
	// run's: the operator is told which service it is, and nothing is done
	// to it.
	m = newMigration(t)
	m.pagerDuty(checkout)
	m.site.loseCreate = true
	r = m.apply(m.plan())
	create := entry(t, r, "services/PSVC1")
	if create.State != review.Unknown || create.JSM != nil || !slices.Contains(codes(create), "manual_task outcome_unknown") {
		t.Errorf("the create: %+v", create)
	}
	if text := fmt.Sprint(create.Messages); !strings.Contains(text, serviceARI(101)) || !strings.Contains(text, "the JSM read this run compares with did not hold") ||
		strings.Contains(text, "The lookup failed") {
		t.Errorf("the task does not name the service the operator is to look at: %s", text)
	}
	if owner := entry(t, r, "services/owner/PSVC1"); owner.State != review.Pending {
		t.Errorf("the owner: %+v", owner)
	}
	if len(m.site.inputs) != 1 || len(m.site.services) != 1 || m.site.services[0].owner != "" || r.State == review.Completed {
		t.Errorf("the site: %d creates, %+v; the run is %s", len(m.site.inputs), m.site.services, r.State)
	}
}

// Someone made a service of the same name between the plan and the run, and
// the run's own create was lost before it made anything. That service is not
// the run's: it gets no owner from it, and no rollback deletes it.
func TestAServiceSomeoneElseMadeIsNeverTakenForTheRunsOwn(t *testing.T) {
	for name, theirOwner := range map[string]string{"without an owner": "", "with an owner": opsTeamARI(7)} {
		// Each on its own, so that what one shows does not end the other.
		t.Run(name, func(t *testing.T) {
			m := newMigration(t)
			m.pagerDuty(checkout)
			v := m.plan()
			m.site.services = append(m.site.services, &siteEntry{id: serviceARI(900), name: "Checkout API", owner: theirOwner})
			m.site.dropCreate = true
			// Were the service taken for the run's, this would roll it back.
			m.site.refuseOwner = "No."

			r := m.apply(v)
			create := entry(t, r, "services/PSVC1")
			if create.State != review.Unknown || create.JSM != nil || !strings.Contains(fmt.Sprint(create.Messages), serviceARI(900)) {
				t.Errorf("the create: %+v", create)
			}
			if owner := entry(t, r, "services/owner/PSVC1"); owner.State != review.Pending {
				t.Errorf("the owner: %+v", owner)
			}
			if len(m.site.services) != 1 || m.site.services[0].id != serviceARI(900) || m.site.services[0].owner != theirOwner {
				t.Errorf("the site's services after the run: %+v", m.site.services)
			}

			// Resume looks again, and still cannot tell.
			res, err := m.engine.Resume(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if e := entry(t, res.Record, "services/PSVC1"); e.State != review.Unknown {
				t.Errorf("the create after resume: %+v", e)
			}
			if len(m.site.services) != 1 || m.site.services[0].owner != theirOwner || len(m.site.inputs) != 1 {
				t.Errorf("the site after resume: %+v, %d creates", m.site.services, len(m.site.inputs))
			}
		})
	}
}

// A create that may have reached the site and made nothing is not sent
// again on the word of one lookup: the item stays unknown for resume, and
// its owner waits for it.
func TestACreateThatMayHaveBeenLostIsNotSentAgain(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.dropCreate = true
	r := m.apply(m.plan())
	create := entry(t, r, "services/PSVC1")
	if create.State != review.Unknown || create.JSM != nil || !slices.Contains(codes(create), "manual_task outcome_unknown") {
		t.Errorf("the create: %+v", create)
	}
	if owner := entry(t, r, "services/owner/PSVC1"); owner.State != review.Pending {
		t.Errorf("the owner: %+v", owner)
	}
	if len(m.site.inputs) != 1 || r.State == review.Completed {
		t.Errorf("%d creates were sent, and the run is %s", len(m.site.inputs), r.State)
	}
}

func TestALookupLeavesOutTheServicesOfTheSameNameThatWereThere(t *testing.T) {
	// Someone made a service of the create's name after the plan, and the
	// workspace read JSM again before the run, whose create made nothing.
	// The run compares with that newer read. The service it holds was there
	// before the run, so it is not what the create made, and the lookup
	// says that nothing was made.
	m := newMigration(t)
	m.site.services = []*siteEntry{{id: serviceARI(2), name: "Search and more"}}
	m.pagerDuty(search)
	v := m.plan()
	if got := planned(v); !slices.Equal(got, []string{"services/PSVC2 create"}) {
		t.Fatalf("planned %v", got)
	}
	m.site.services = append(m.site.services, &siteEntry{id: serviceARI(1), name: "search"})
	if newer, err := m.engine.Read(context.Background(), review.JSM); err != nil || !newer.Complete() {
		t.Fatalf("the JSM read after the plan: %v", err)
	}
	m.site.dropCreate = true

	e := entry(t, m.apply(v), "services/PSVC2")
	if e.State != review.Unknown || strings.Contains(fmt.Sprint(e.Messages), "The lookup failed") {
		t.Errorf("the create: %+v", e)
	}
	res, err := m.engine.Resume(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if e := entry(t, res.Record, "services/PSVC2"); e.State != review.Unknown || !slices.Contains(codes(e), "manual_task create_unresolved") {
		t.Errorf("the create after resume: %+v", e)
	}
}

func TestLookupsSayWhatTheyCannotTell(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	v := m.plan()
	atPlan, err := m.engine.LatestRead(context.Background(), review.JSM)
	if err != nil || atPlan == nil {
		t.Fatal(err)
	}
	var create, owner review.Item
	for _, it := range v.Plan.Items {
		switch it.Key {
		case "services/PSVC1":
			create = it
		case "services/owner/PSVC1":
			owner = it
		}
	}
	// why is what the lookup gives the operator to go on, when it cannot
	// tell. A lookup that worked gives it as a note, never as an error.
	var why string
	lookup := func(it review.Item, deps run.Results) run.LookupOutcome {
		t.Helper()
		got, err := m.f.step.Lookup(context.Background(), it, deps, atPlan)
		if err != nil {
			t.Fatalf("the lookup failed: %v", err)
		}
		if got.JSM != nil && got.Outcome != run.LookupFound {
			t.Fatalf("an object without a find: %+v", got)
		}
		why = got.Note
		return got.Outcome
	}
	done := run.Results{"services/PSVC1": {State: review.Done, JSM: &review.Ref{Type: refService, ID: serviceARI(5)}}}

	if got := lookup(create, nil); got != run.LookupNotFound || why != "" {
		t.Errorf("a create that made nothing: %v, %v", got, why)
	}
	// A new service of the name may be the create's and may be someone
	// else's: the lookup never says that it is the create's.
	m.site.services = []*siteEntry{{id: serviceARI(5), name: "CHECKOUT API"}}
	if got := lookup(create, nil); got != run.LookupUnattributed || !strings.Contains(why, serviceARI(5)) || !strings.HasSuffix(why, ".") {
		t.Errorf("a new service of the name: %v, %v", got, why)
	}
	m.site.services = append(m.site.services, &siteEntry{id: serviceARI(6), name: "Checkout API"})
	if got := lookup(create, nil); got != run.LookupUnattributed || !strings.Contains(why, "2 JSM services") || !strings.HasSuffix(why, ".") {
		t.Errorf("two new services of the name: %v, %v", got, why)
	}

	if got := lookup(owner, done); got != run.LookupNotFound || why != "" {
		t.Errorf("a service without an owner: %v, %v", got, why)
	}
	// Another team as the owner is not what this call does, so its effect is
	// absent.
	m.site.services[0].owner = opsTeamARI(9)
	if got := lookup(owner, done); got != run.LookupNotFound || why != "" {
		t.Errorf("a service another team owns: %v, %v", got, why)
	}
	// An owner the site does not name may be this call's team, as it is here:
	// the lookup cannot tell, and says which service it is and what it saw.
	m.site.services[0].owner, m.site.ownerUnnamed = opsTeamARI(1), true
	if got := lookup(owner, done); got != run.LookupUnknown ||
		!strings.Contains(why, review.Quote(serviceARI(5))) || !strings.Contains(why, "does not name it") {
		t.Errorf("a service whose owner the site does not name: %v, %v", got, why)
	}
	m.site.ownerUnnamed = false
	if got := lookup(owner, done); got != run.LookupFound {
		t.Errorf("a service its team owns: %v", got)
	}
	if got := lookup(owner, run.Results{"services/PSVC1": {State: review.Failed}}); got != run.LookupUnknown {
		t.Errorf("an owner whose service was not created: %v", got)
	}
	m.site.services = nil
	if got := lookup(owner, done); got != run.LookupNotFound {
		t.Errorf("a service the site no longer has: %v", got)
	}
}

// A plan with a call for services is not run while the site's plan is stated
// as JSM Free: it was made while another plan was stated, and the engine asks
// before a run exists.
func TestAPlansCallsAreRefusedWhileTheSiteIsStatedAsFree(t *testing.T) {
	it := review.Item{Key: "services/PSVC1", Action: review.Create}
	if err := (Step{JSMPlan: "free"}).CheckItemConfig(it); err == nil || !strings.Contains(err.Error(), "--jsm-plan") {
		t.Errorf("stated as free: %v", err)
	}
	for _, plan := range []string{"", "standard", "premium", "enterprise"} {
		if err := (Step{JSMPlan: plan}).CheckItemConfig(it); err != nil {
			t.Errorf("stated as %q: %v", plan, err)
		}
	}
}

// A plan with a call for services is not run either once the site answered
// the command's pre-flight check that its plan has no services, whatever
// plan is stated: the call could only fail, after the calls before it took
// effect. The step is told the answer and makes no request to learn it,
// which a step without a client shows. Its text says what the site
// answered, then when the plan can be applied, and what a plan made for
// JSM Free would hold. Only apply tells the step the answer: a run that
// has started has to end, so a resume sends the call.
func TestAPlansCallsAreRefusedOnASiteThatAnsweredThatItHasNoServices(t *testing.T) {
	for _, it := range []review.Item{
		{Key: "services/PSVC1", Action: review.Create},
		{Key: "services/owner/PSVC1", Action: review.Create},
	} {
		for _, plan := range []string{"", "standard", "premium", "enterprise"} {
			err := (Step{JSMPlan: plan, NotInPlan: true}).CheckItemConfig(it)
			if err == nil {
				t.Errorf("%s, stated as %q: the call is not refused", it.Key, plan)
				continue
			}
			text, at := err.Error(), 0
			for _, want := range []string{
				"the site answered that its plan has no services",
				"apply it once the site has services again",
				"a plan made with --jsm-plan free lists each service to create by hand",
			} {
				i := strings.Index(text[at:], want)
				if i < 0 {
					t.Errorf("%s, stated as %q: the refusal does not say %q after %q: %s", it.Key, plan, want, text[:at], text)
					break
				}
				at += i + len(want)
			}
		}
	}
	// What the operator states is theirs to change, so it is named first.
	if err := (Step{JSMPlan: "free", NotInPlan: true}).CheckItemConfig(review.Item{}); err == nil || !strings.Contains(err.Error(), "stated as JSM Free now") {
		t.Errorf("stated as free on a site that answered too: %v", err)
	}
}
