package services

import (
	"cmp"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

const (
	testSite  = "acme.atlassian.net"
	testCloud = "cloud-1"
)

// fakes are a PagerDuty account and an Atlassian site, with a step that
// reaches them.
type fakes struct {
	pd   *pdfake.Fake
	site *jsmfake.Fake
	step Step
}

func newFakes(t *testing.T) *fakes {
	t.Helper()
	account := pdfake.New(t, "test-key")
	site := jsmfake.New(t, jsmfake.Account{
		Site: testSite, CloudID: testCloud, OrgID: "org-1",
		Email: "operator@example.com", Token: "atl-token-value-1234",
	})
	return &fakes{pd: account, site: site, step: Step{
		PD: account.Client(), Graph: graphql.New(site.Client(), testSite), CloudID: testCloud, JSMPlan: "standard",
	}}
}

var accounts = map[review.Side]review.MigrationAccount{
	review.PagerDuty: {ID: "acme.pagerduty.com"},
	review.JSM:       {ID: testCloud, OrgID: "org-1"},
}

func (f *fakes) read(t *testing.T, st *store.Store, side review.Side) *discover.Snapshot {
	t.Helper()
	s, err := discover.Read(t.Context(), st, side, accounts[side], []discover.Reader{f.step}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// opsTeamARI and serviceARI are the IDs the site gives an Opsgenie team and
// a service: the tests need only that they differ from the JSM team's ID.
func opsTeamARI(n int) string {
	return fmt.Sprintf("ari:cloud:opsgenie:%s:team/ops-%d", testCloud, n)
}

func serviceARI(n int) string {
	return fmt.Sprintf("ari:cloud:graph::service/%s/service-%d", testCloud, n)
}

// siteTeam is an Opsgenie team as the API lists it, for JSM team id.
func siteTeam(n int, jsmTeam string) map[string]any {
	return map[string]any{"id": opsTeamARI(n), "url": "jira/ops/teams/" + jsmTeam}
}

// siteService is a service as the API lists it. owner is the Opsgenie team
// that owns it, or nil.
func siteService(n int, name string, owner map[string]any) map[string]any {
	svc := map[string]any{"id": serviceARI(n), "name": name, "opsgenieTeamRelationship": nil}
	if owner != nil {
		svc["opsgenieTeamRelationship"] = map[string]any{"opsgenieTeam": owner}
	}
	return svc
}

// serve makes the site list these teams and services.
func (f *fakes) serve(teams, services []any) {
	f.site.GraphQL("opsgenie", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Data: map[string]any{"allOpsgenieTeams": f.site.Connection(r, teams)}}
	})
	f.site.GraphQL("devOpsServices", func(r jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		kept := services
		if filter, ok := r.Variables["filter"].(map[string]any); ok {
			kept = nil
			for _, svc := range services {
				name := svc.(map[string]any)["name"].(string)
				if strings.Contains(strings.ToLower(name), strings.ToLower(filter["nameContains"].(string))) {
					kept = append(kept, svc)
				}
			}
		}
		return jsmfake.GraphQLAnswer{Data: f.site.Connection(r, kept)}
	})
}

func TestThePagerDutyReadKeepsWhatAServiceBecomesAndWhatIsLeftOut(t *testing.T) {
	f := newFakes(t)
	f.pd.List("/services", "services", []any{
		map[string]any{
			"id": "PSVC1", "name": "Checkout API", "description": "Takes the payments.", "status": "critical",
			"teams":                               []any{map[string]string{"id": "PT1", "name": "Payments", "summary": "ignored"}, map[string]string{"id": "PT2", "summary": "Platform"}},
			"escalation_policy":                   map[string]string{"id": "PEP1", "summary": "Payments on call"},
			"incident_urgency_rule":               map[string]any{"type": "use_support_hours", "during_support_hours": map[string]string{"urgency": "high"}, "outside_support_hours": map[string]string{"urgency": "low"}},
			"acknowledgement_timeout":             600,
			"auto_resolve_timeout":                14400,
			"scheduled_actions":                   []any{map[string]string{"type": "urgency_change"}},
			"alert_grouping_parameters":           map[string]any{"type": "intelligent"},
			"auto_pause_notifications_parameters": map[string]any{"enabled": true, "timeout": 300},
			"integrations":                        []any{map[string]string{"id": "PI1"}},
			"addons":                              []any{map[string]string{"id": "PA1"}},
			"response_play":                       map[string]string{"id": "PR1"},
		},
		map[string]any{
			"id": "PSVC2", "name": "Search", "status": "active",
			"incident_urgency_rule":               map[string]any{"type": "constant", "urgency": "high"},
			"alert_grouping_parameters":           map[string]any{"type": nil},
			"auto_pause_notifications_parameters": map[string]any{"enabled": false},
			"escalation_policy":                   map[string]string{"id": "PEP2"},
		},
		map[string]any{"id": "PSVC3", "name": "Batch", "status": "disabled", "incident_urgency_rule": map[string]any{"type": "constant", "urgency": "severity_based"}},
	})

	s := f.read(t, testkit.NewStore(t), review.PagerDuty)
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	got, err := sourceServices(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	want := []sourceService{
		{ID: "PSVC1", source: source{
			Name: "Checkout API", Description: "Takes the payments.", Status: "critical",
			Teams: []sourceTeam{{"PT1", "Payments"}, {"PT2", "Platform"}}, Policy: "PEP1",
			Settings: []string{supportHoursUrgency, ackTimeout, autoResolve, scheduledActions, alertGrouping, autoPause, integrations, addons, responsePlay},
		}},
		{ID: "PSVC2", source: source{Name: "Search", Status: "active", Policy: "PEP2"}},
		{ID: "PSVC3", source: source{Name: "Batch", Status: "disabled", Settings: []string{severityUrgency}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read\n%+v\nwant\n%+v", got, want)
	}
	// The teams, the policy and the auto-pause setting come only when asked for.
	if q := f.pd.Requests()[0].Query; !reflect.DeepEqual(q["include[]"], serviceInclude) {
		t.Errorf("the list was asked with %v", q)
	}
}

func TestTheUrgencyRuleSaysWhetherIncidentsCanBeOfLowUrgency(t *testing.T) {
	rule := func(kind, urgency, during, outside string) *urgencyRule {
		r := &urgencyRule{Type: kind, Urgency: urgency}
		r.During.Urgency, r.Outside.Urgency = during, outside
		return r
	}
	for _, tc := range []struct {
		rule *urgencyRule
		want string
	}{
		{rule("constant", "high", "", ""), ""},
		{rule("constant", "low", "", ""), lowUrgency},
		{rule("constant", "severity_based", "", ""), severityUrgency},
		{rule("use_support_hours", "", "high", "high"), ""},
		{rule("use_support_hours", "", "high", "low"), supportHoursUrgency},
		{rule("use_support_hours", "", "severity_based", "high"), supportHoursUrgency},
		{rule("constant", "", "", ""), unknownUrgency},
		{rule("something_new", "high", "", ""), unknownUrgency},
		{nil, unknownUrgency},
	} {
		if got := tc.rule.setting(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.rule, got, tc.want)
		}
	}
}

// A name or a description that holds a phone number or a credential would
// make the snapshot refuse the service, and the whole read with it.
func TestANameOrDescriptionWithSensitiveDataIsWithheldNotRefused(t *testing.T) {
	f := newFakes(t)
	high := map[string]any{"type": "constant", "urgency": "high"}
	f.pd.List("/services", "services", []any{
		map[string]any{"id": "PSVC1", "name": "Checkout API", "status": "active", "incident_urgency_rule": high,
			"description": "Page the lead at +1 415 555 0123."},
		map[string]any{"id": "PSVC2", "name": "Hook https://user:hunter2hunter2@hooks.example.com/in", "status": "active", "incident_urgency_rule": high,
			"teams": []any{map[string]string{"id": "PT1", "summary": "On call +1 415 555 0123"}}},
	})
	s := f.read(t, testkit.NewStore(t), review.PagerDuty)
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	got, err := sourceServices(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	want := []sourceService{
		{ID: "PSVC1", source: source{Name: "Checkout API", DescriptionWithheld: true, Status: "active"}},
		{ID: "PSVC2", source: source{NameWithheld: true, Status: "active", Teams: []sourceTeam{{ID: "PT1"}}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read\n%+v\nwant\n%+v", got, want)
	}
}

func TestAServiceListPastPagerDutysWindowIsReadByTeamAndByName(t *testing.T) {
	f := newFakes(t)
	services := make([]any, pd.Window+2)
	for i := range services {
		services[i] = map[string]any{"id": fmt.Sprintf("PSVC%d", i), "name": fmt.Sprintf("Service %d", i), "status": "active"}
	}
	id := func(item any) string { return item.(map[string]any)["id"].(string) }
	ofTeam, teamless := id(services[pd.Window]), id(services[pd.Window+1])
	f.pd.List("/teams", "teams", []any{map[string]string{"id": "PT1"}})
	f.pd.List("/services", "services", services, pdfake.Filter(func(q url.Values, item any) bool {
		switch {
		case q.Has("team_ids[]"):
			return id(item) == "PSVC0" || id(item) == ofTeam
		case q.Has("query"):
			return q.Get("query") == "b" && id(item) == teamless
		}
		return true
	}))
	s := f.read(t, testkit.NewStore(t), review.PagerDuty)
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	for _, id := range []string{ofTeam, teamless} {
		if ok, err := s.Get(t.Context(), "services", kindService, id, new(source)); err != nil || !ok {
			t.Errorf("%s was not read: %v", id, err)
		}
	}
	// The parts are asked for like the whole list.
	for _, r := range f.pd.Requests() {
		if r.Path == "/services" && !reflect.DeepEqual(r.Query["include[]"], serviceInclude) {
			t.Fatalf("a part was asked with %v", r.Query)
		}
	}
}

func TestAServiceListThatCannotBeReadInFullIsIncomplete(t *testing.T) {
	svc := func(id, name string) map[string]any {
		return map[string]any{"id": id, "name": name, "status": "active"}
	}
	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"a service that changed between two pages", map[string]any{"services": []any{svc("PSVC1", "Search"), svc("PSVC1", "Search v2")}, "more": false, "total": 1}, "changed during the read"},
		{"fewer services than PagerDuty counts", map[string]any{"services": []any{svc("PSVC1", "Search"), svc("PSVC1", "Search")}, "more": false, "total": 2}, "read 1 services, PagerDuty reports 2"},
		{"a team without an ID", map[string]any{"services": []any{map[string]any{"id": "PSVC1", "name": "Search", "teams": []any{map[string]string{"summary": "Payments"}}}}, "more": false, "total": 1}, "PagerDuty team ID"},
	} {
		f := newFakes(t)
		f.pd.Answer("/services", tc.body)
		s := f.read(t, testkit.NewStore(t), review.PagerDuty)
		if s.Complete() || !strings.Contains(fmt.Sprint(s.Problems()), tc.want) {
			t.Errorf("%s: complete %v, problems %v", tc.name, s.Complete(), s.Problems())
		}
	}

	// Past the window, with no team or name search that finds the rest.
	f := newFakes(t)
	services := make([]any, pd.Window+1)
	for i := range services {
		services[i] = svc(fmt.Sprintf("PSVC%d", i), "Service")
	}
	f.pd.List("/teams", "teams", []any{})
	f.pd.List("/services", "services", services, pdfake.Filter(func(q url.Values, _ any) bool { return !q.Has("query") }))
	if s := f.read(t, testkit.NewStore(t), review.PagerDuty); s.Complete() || !strings.Contains(fmt.Sprint(s.Problems()), "paging limit") {
		t.Errorf("a list past the window: complete %v, problems %v", s.Complete(), s.Problems())
	}
}

func TestTheJSMReadKeepsTheSitesServicesAndTheTeamsThatCanOwnOne(t *testing.T) {
	f := newFakes(t)
	teams := make([]any, 130)
	for i := range teams {
		teams[i] = siteTeam(i, fmt.Sprintf("team-%03d", i))
	}
	f.serve(teams, []any{
		siteService(1, "Checkout API", teams[7].(map[string]any)),
		siteService(2, "Search", nil),
		siteService(3, "Ring +1 415 555 0123", map[string]any{"id": opsTeamARI(999), "url": "https://elsewhere.example.com/teams/9"}),
	})

	s := f.read(t, testkit.NewStore(t), review.JSM)
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	got, err := readTargets(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	wantServices := map[string]target{
		serviceARI(1): {Name: "Checkout API", Owned: true, OwnerTeam: "team-007"},
		serviceARI(2): {Name: "Search"},
		serviceARI(3): {NameWithheld: true, Owned: true},
	}
	if !reflect.DeepEqual(got.services, wantServices) {
		t.Errorf("services\n%+v\nwant\n%+v", got.services, wantServices)
	}
	// The API cuts a page of teams to a hundred, so the list takes two.
	if len(got.opsTeams) != 130 || got.opsTeams["team-129"] != opsTeamARI(129) {
		t.Errorf("read %d teams, team-129 is %q", len(got.opsTeams), got.opsTeams["team-129"])
	}
}

func TestAJSMReadThatFailsOrCannotTellATeamIsIncomplete(t *testing.T) {
	denied := func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("This request is not allowed.", 403, "Forbidden")}}
	}
	for _, tc := range []struct {
		name  string
		setup func(f *fakes)
		want  string
	}{
		{"teams that may not be read", func(f *fakes) { f.site.GraphQL("opsgenie", denied) }, "reading the site's Opsgenie teams"},
		{"services that may not be read", func(f *fakes) { f.site.GraphQL("devOpsServices", denied) }, "reading the site's services"},
		{"a team whose link has another form", func(f *fakes) {
			f.serve([]any{siteTeam(1, "team-1"), map[string]any{"id": opsTeamARI(2), "url": "jira/ops/teams/team-2/schedules"}}, nil)
		}, "a team's link is not jira/ops/teams/"},
		{"a team without a link", func(f *fakes) { f.serve([]any{map[string]any{"id": opsTeamARI(1), "url": nil}}, nil) }, "a team's link"},
	} {
		f := newFakes(t)
		f.serve([]any{siteTeam(1, "team-1")}, nil)
		tc.setup(f)
		s := f.read(t, testkit.NewStore(t), review.JSM)
		if s.Complete() || !strings.Contains(fmt.Sprint(s.Problems()), tc.want) {
			t.Errorf("%s: complete %v, problems %v", tc.name, s.Complete(), s.Problems())
		}
	}
}

// A free site has no services, so nothing there is read and nothing fails.
func TestAFreeSiteIsNotRead(t *testing.T) {
	f := newFakes(t)
	f.step.JSMPlan = "free"
	s := f.read(t, testkit.NewStore(t), review.JSM)
	if !s.Complete() || len(f.site.Requests()) != 0 {
		t.Fatalf("complete %v after %d requests: %v", s.Complete(), len(f.site.Requests()), s.Problems())
	}
}

// fieldsOf makes the account define a custom field, and service have these
// values of it.
func (f *fakes) fieldsOf(service string, values ...any) {
	f.pd.Answer("/services/custom_fields", map[string]any{"fields": []any{map[string]string{"id": "PF1"}}})
	f.pd.Answer("/services/"+service+"/custom_fields/values", map[string]any{"custom_fields": values})
}

// field is a custom field value as PagerDuty lists it.
func field(name, displayName string, value any) map[string]any {
	return map[string]any{"name": name, "display_name": displayName, "value": value}
}

// services makes these the account's services, all enabled.
func (f *fakes) services(ids ...string) {
	var list []any
	for _, id := range ids {
		list = append(list, map[string]any{"id": id, "name": "Service " + id, "status": "active",
			"incident_urgency_rule": map[string]any{"type": "constant", "urgency": "high"}})
	}
	f.pd.List("/services", "services", list)
}

// valueCalls are the services whose custom field values were asked for, in
// the order of the calls.
func (f *fakes) valueCalls() []string {
	var out []string
	for _, r := range f.pd.Requests() {
		if service, ok := strings.CutSuffix(strings.TrimPrefix(r.Path, "/services/"), "/custom_fields/values"); ok {
			out = append(out, service)
		}
	}
	return out
}

func TestTheValuesOfCustomFieldsAreReadForTheReport(t *testing.T) {
	f := newFakes(t)
	f.services("PSVC1", "PSVC2", "PSVC3")
	f.fieldsOf("PSVC1",
		field("tier", "Support tier", "gold"),
		field("regions", "Regions", []any{"eu", "us"}),
		field("replicas", "", 3),
		field("public", "Public", true),
		field("unset", "Unset", nil),
		field("empty", "Empty", ""),
		field("lead", "Lead", "+1 415 555 0123"),
		field("shift", "Shift lead", "(415) 555-0142"),
		// A display name that cannot be kept gives way to the other name,
		// and a field neither of whose names can be kept has none.
		field("desk", "Desk (415) 555-0143", "third floor"),
		field("415-555-0144", "Line (415) 555-0145", "nameless"),
	)
	f.fieldsOf("PSVC2")
	// PSVC3 has no answer registered, so PagerDuty answers 404 for it.

	s := f.read(t, testkit.NewStore(t), review.PagerDuty)
	// The values are for the report only, so one that cannot be read does
	// not make the services incomplete.
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	got, err := sourceServices(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	// By name, whatever the order PagerDuty lists them in.
	want := []fieldValue{
		{Value: "nameless"},
		{Name: "Lead", Withheld: true},
		{Name: "Public", Value: "true"},
		{Name: "Regions", Value: "eu, us"},
		{Name: "Shift lead", Withheld: true},
		{Name: "Support tier", Value: "gold"},
		{Name: "desk", Value: "third floor"},
		{Name: "replicas", Value: "3"},
	}
	if !reflect.DeepEqual(got[0].Fields, want) || got[1].Fields != nil || got[2].Fields != nil {
		t.Errorf("read\n%+v\nwant\n%+v", got[0].Fields, want)
	}
	// The plan says on the item of PSVC3 that its values are not listed.
	if got[0].FieldsUnread != "" || got[1].FieldsUnread != "" || got[2].FieldsUnread != "HTTP 404" {
		t.Errorf("why the values were not read: %q, %q, %q", got[0].FieldsUnread, got[1].FieldsUnread, got[2].FieldsUnread)
	}
	if note, err := fieldsNote(t.Context(), s); note != "" || err != nil {
		t.Errorf("the note: %q, %v", note, err)
	}
	wantText := `The service's custom fields are not migrated. In PagerDuty, ` +
		`a field without a name the plan can show is "nameless"; ` +
		`"Lead" has a value that is withheld, because it looks like it holds a phone number or a credential; ` +
		`"Public" is "true"; "Regions" is "eu, us"; ` +
		`"Shift lead" has a value that is withheld, because it looks like it holds a phone number or a credential; ` +
		`"Support tier" is "gold"; "desk" is "third floor"; "replicas" is "3".`
	if text := listFields(got[0].Fields); text != wantText {
		t.Errorf("listed as: %s", text)
	}
}

// The teams step keeps a name without the spaces around it, so the services
// step does: with them, "Checkout API " is not the JSM service "Checkout
// API", and a create would send a name that ends in a space.
func TestAPagerDutyNameIsKeptWithoutTheSpacesAroundIt(t *testing.T) {
	f := newFakes(t)
	f.pd.List("/services", "services", []any{
		map[string]any{"id": "PSVC1", "name": " Checkout API\t", "status": "active"},
		map[string]any{"id": "PSVC2", "name": " \u00a0 ", "status": "active"},
	})
	s := f.read(t, testkit.NewStore(t), review.PagerDuty)
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	got, err := sourceServices(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	// A name of nothing but spaces is a missing name, not a withheld one.
	want := []sourceService{
		{ID: "PSVC1", source: source{Name: "Checkout API", Status: "active", Settings: []string{unknownUrgency}}},
		{ID: "PSVC2", source: source{Status: "active", Settings: []string{unknownUrgency}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read\n%+v\nwant\n%+v", got, want)
	}
}

// PagerDuty bounds a text at 200 characters and a list at ten texts. What
// it documents is listed whole, and what goes past it is screened before it
// is cut: a cut can leave the first digits of a number.
func TestACustomFieldValueIsScreenedWholeAndCutOnlyPastPagerDutysBounds(t *testing.T) {
	ten := make([]any, 10)
	for i := range ten {
		ten[i] = fmt.Sprintf("%d%s", i, strings.Repeat("v", 199))
	}
	filler := strings.Repeat("n", maxFieldValue-12) + " "
	f := newFakes(t)
	f.services("PSVC1")
	f.fieldsOf("PSVC1",
		field("a_list", "A list", ten),
		field("b_long", "B long", strings.Repeat("n", maxFieldValue+10)),
		// The number starts before the cut and ends after it.
		field("c_number", "C number", filler+"(415) 555-0142 is the lead"),
		field("d_number", "D number", []any{filler, "(415) 555-0142"}),
		// No number as a whole: one only once the cut ends the run of digits.
		field("e_run", "E run", filler[1:]+"1-4155550142"+strings.Repeat("9", 11)),
	)
	s := f.read(t, testkit.NewStore(t), review.PagerDuty)
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	got, err := sourceServices(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	fields := got[0].Fields
	if len(fields) != 5 {
		t.Fatalf("read %d values", len(fields))
	}
	if list := fields[0].Value; len(list) != 10*200+9*2 || strings.Count(list, ", ") != 9 || !strings.HasSuffix(list, "9"+strings.Repeat("v", 199)) {
		t.Errorf("a list within the bounds is not kept whole: %d characters", len(list))
	}
	if long := fields[1].Value; long != strings.Repeat("n", maxFieldValue)+"\u2026" {
		t.Errorf("a value past the bounds: %d characters", len([]rune(long)))
	}
	for _, v := range fields[2:] {
		if !v.Withheld || v.ByName || v.Value != "" {
			t.Errorf("%s: withheld %v, and %d characters are kept", v.Name, v.Withheld, len(v.Value))
		}
	}
}

// A routing key under "Routing key" has no form a pattern could know: the
// name is what says that the value is one.
func TestACustomFieldValueIsWithheldWhenTheNameSaysWhatItIs(t *testing.T) {
	type named struct {
		name, display string
		value         any
	}
	keys := []any{"0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"}
	// secrets are the values the snapshot must not hold, in any form.
	secrets := []string{
		"hunter2hunter2", "hunter2hunter3", "hunter2hunter4", "u7Qm2xL9pR4sT8vW", "w3Zk9pT6mN1cV5bX", "89abcdef0123456789abcdef01234567",
		"4155550142", "4155550143", "4155550144", "4155550145", "4155550146", "4155550147", "555 01 48", "555 01 49", "555 01 50",
		keys[0].(string), keys[1].(string),
	}
	groups := []struct {
		fields   []named
		withheld bool
		wrong    string
	}{
		{[]named{
			{"admin_password", "Admin password", "hunter2hunter2"},
			{"routing_key", "Routing key", "89abcdef0123456789abcdef01234567"},
			{"oncall_phone", "On-call phone", "4155550142"},
			// Numbers no form of a text knows, under a word that says what they are.
			{"hotline", "Hotline", 4155550143},
			{"fax", "Fax", "555 01 48"},
			{"api_token", "", "u7Qm2xL9pR4sT8vW"},
			// Only one of the two names says it.
			{"pd_routing_key", "Events", keys[0]},
			{"field_7", "Console password", "hunter2hunter3"},
			// A field of several values is named for all of them.
			{"routing_keys", "Routing keys", keys},
			{"phones", "Phones", []any{"4155550144", "4155550145"}},
			{"passwords", "Passwords", "hunter2hunter4"},
			{"tokens", "Tokens", "w3Zk9pT6mN1cV5bX"},
			{"addresses", "Addresses", "4155550146"},
			{"hotlines", "Hotlines", 4155550147},
			{"faxes", "Faxes", []any{"555 01 49", "555 01 50"}},
		}, true, "the value is kept"},
		{[]named{
			{"link_to_runbook", "Link to runbook", "https://wiki.example.com/pages/12345678"},
			{"tos", "ToS", "https://www.example.com/terms/20260115"},
			{"escalate_to", "Escalate to", "Tier 2"},
			{"address", "Address", "Building 4, floor 2"},
			{"has_password", "Has password", true},
			{"has_token", "Has token", false},
			{"cost_center", "Cost center", "9080706050"},
			{"keyboard", "Keyboard", "qwerty"},
			{"cell", "Cell", "B-12"},
			{"cells", "Cells", "B-12, B-13"},
			{"status", "Status", "live"},
			{"classes", "Classes", "gold, silver"},
		}, false, "the value is withheld"},
		// Withheld for nothing: the word says more than the field means.
		{[]named{
			{"device_type", "Device type", "router"},
			{"devices", "Devices", "two routers"},
			{"token_bucket", "Token bucket size", 100},
			{"secret_rotation", "Secret rotation policy", "quarterly"},
			{"secrets", "Secrets", "in the vault"},
			{"phone_support", "Phone support", "yes"},
			{"cookie_policy", "Cookie policy", "strict"},
			{"ip_address", "IP address", "10.20.30.40"},
			{"mobile_build", "Mobile build", "20260115"},
		}, true, "the value is kept now, which is better: move the case to what a name does not say"},
		// Kept, although a reader takes the name for what the value is: the
		// rule knows the names of the workspace's own keys and a few words for
		// a phone, not every name people give such a field.
		{[]named{
			{"pager", "Pager", "4155550151"},
			{"oncall_number", "On-call number", "4155550152"},
			{"contact_number", "Contact number", "4155550153"},
			{"sms", "SMS", "4155550154"},
			{"cellphone", "Cellphone", "4155550155"},
			{"phone2", "Phone2", "4155550156"},
			{"telefon", "Telefon", "4155550157"},
			{"service_key", "Service key", "00112233445566778899aabbccddeeff"},
			{"pagerduty_key", "PagerDuty key", "112233445566778899aabbccddeeff00"},
			{"routingkey", "Routingkey", "2233445566778899aabbccddeeff0011"},
			{"credentials", "Credentials", "k3Yq8Zr1Vn5Tb2Xw"},
			{"pin", "PIN", "4821"},
			{"slack_webhook", "Slack webhook", "https://hooks.example.com/in/T0A1B2C3"},
		}, false, "the value is withheld now, which is better: move the case to what a name says"},
	}
	f := newFakes(t)
	f.services("PSVC1")
	var listed []any
	for _, group := range groups {
		for _, n := range group.fields {
			listed = append(listed, field(n.name, n.display, n.value))
		}
	}
	f.fieldsOf("PSVC1", listed...)
	s := f.read(t, testkit.NewStore(t), review.PagerDuty)
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	got, err := sourceServices(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]fieldValue{}
	for _, v := range got[0].Fields {
		read[v.Name] = v
	}
	if len(read) != len(listed) {
		t.Errorf("read %d values, want %d", len(read), len(listed))
	}
	for _, group := range groups {
		for _, n := range group.fields {
			want := fieldValue{Name: cmp.Or(n.display, n.name), Value: fmt.Sprint(n.value)}
			if group.withheld {
				want.Value, want.Withheld, want.ByName = "", true, true
			}
			if v := read[want.Name]; v != want {
				t.Errorf("%s: %s (withheld %v, by its name %v, with %d characters kept)", want.Name, group.wrong, v.Withheld, v.ByName, len(v.Value))
			}
		}
	}
	// The snapshot holds none of them, in any form.
	objects, err := s.List(t.Context(), "services", kindFields)
	if err != nil || len(objects) != 1 {
		t.Fatalf("%d objects, %v", len(objects), err)
	}
	for i, secret := range secrets {
		if strings.Contains(string(objects[0].Payload), secret) {
			t.Errorf("the snapshot holds the value of field %d", i)
		}
	}
	text := listFields(got[0].Fields)
	for _, wantText := range []string{
		`"Routing key" has a value that is withheld, because the field's name says that it holds a credential or contact data`,
		`"Routing keys" has a value that is withheld, because the field's name says that it holds a credential or contact data`,
		`"Link to runbook" is "https://wiki.example.com/pages/12345678"`,
		`"Has password" is "true"`,
	} {
		if !strings.Contains(text, wantText) {
			t.Errorf("the list lacks %s", wantText)
		}
	}
}

// The list of a service's values is part of the plan's text, and so of what
// makes a plan a new version. PagerDuty promises no order, and a name that
// ends in a colon would make the redactor of the review files take the value
// after it for the value of a key.
func TestCustomFieldsAreKeptByNameWithoutAColonAtItsEnd(t *testing.T) {
	values := []any{
		field("site", "Address:", "Building 4, floor 2"),
		field("owner", "Escalate to =", "Tier 2"),
		field("stage", " Stage : ", "production"),
		field("contact", "Contact:", "(415) 555-0142"),
		// A name that is nothing without its colon falls back to the other.
		field("tier", ":", "gold"),
		field("same", "Same", "b"),
		field("same_again", "Same", "a"),
	}
	var texts []string
	for _, order := range [][]any{values, {values[6], values[5], values[4], values[3], values[2], values[1], values[0]}} {
		f := newFakes(t)
		f.services("PSVC1")
		f.fieldsOf("PSVC1", order...)
		s := f.read(t, testkit.NewStore(t), review.PagerDuty)
		if !s.Complete() {
			t.Fatal(s.Problems())
		}
		got, err := sourceServices(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		want := []fieldValue{
			{Name: "Address", Value: "Building 4, floor 2"}, {Name: "Contact", Withheld: true}, {Name: "Escalate to", Value: "Tier 2"},
			{Name: "Same", Value: "a"}, {Name: "Same", Value: "b"}, {Name: "Stage", Value: "production"}, {Name: "tier", Value: "gold"},
		}
		if !reflect.DeepEqual(got[0].Fields, want) {
			t.Errorf("read\n%+v\nwant\n%+v", got[0].Fields, want)
		}
		texts = append(texts, listFields(got[0].Fields))
	}
	if texts[0] != texts[1] {
		t.Errorf("the same values in another order are listed differently:\n%s\n%s", texts[0], texts[1])
	}
	// As PagerDuty named them, the fields would lose their values to the
	// redactor: "Address:" and a text read as a key and its value.
	want := `The service's custom fields are not migrated. In PagerDuty, "Address" is "Building 4, floor 2"; ` +
		`"Contact" has a value that is withheld, because it looks like it holds a phone number or a credential; ` +
		`"Escalate to" is "Tier 2"; "Same" is "a"; "Same" is "b"; "Stage" is "production"; "tier" is "gold".`
	fields := []fieldValue{
		{Name: "Address", Value: "Building 4, floor 2"}, {Name: "Contact", Withheld: true}, {Name: "Escalate to", Value: "Tier 2"},
		{Name: "Same", Value: "a"}, {Name: "Same", Value: "b"}, {Name: "Stage", Value: "production"}, {Name: "tier", Value: "gold"},
	}
	if got := listedInPlanJSON(t, fields); got != want || texts[0] != want {
		t.Errorf("the list in plan.json:\n%s\nas the plan made it:\n%s\nwant\n%s", got, texts[0], want)
	}
}

func TestAFailedReadOfCustomFieldValuesIsSaidWhereThePlanCanSayIt(t *testing.T) {
	notFound, unavailable := pdfake.Fault{Status: 404}, pdfake.Fault{Status: 503}
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("PSVC%02d", i+1)
		}
		return out
	}
	read := func(f *fakes) (services []sourceService, note string) {
		t.Helper()
		s := f.read(t, testkit.NewStore(t), review.PagerDuty)
		// The values are for the report only: the services are complete.
		if !s.Complete() {
			t.Fatal(s.Problems())
		}
		services, err := sourceServices(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		if note, err = fieldsNote(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		return services, note
	}
	unread := func(services []sourceService) (out []string) {
		for _, svc := range services {
			if svc.FieldsUnread != "" {
				out = append(out, svc.ID+" "+svc.FieldsUnread)
			}
		}
		return out
	}

	// Some services fail: each says so itself, and no call is given up.
	f := newFakes(t)
	f.services(ids(9)...)
	for _, id := range ids(9) {
		f.fieldsOf(id, field("tier", "Support tier", "gold"))
	}
	// Four fail one after another, a fifth after one that answered, and
	// never five.
	for _, id := range []string{"PSVC02", "PSVC03", "PSVC04", "PSVC05", "PSVC07"} {
		f.pd.Fail("/services/"+id+"/custom_fields/values", notFound)
	}
	services, note := read(f)
	if got, want := unread(services), []string{"PSVC02 HTTP 404", "PSVC03 HTTP 404", "PSVC04 HTTP 404", "PSVC05 HTTP 404", "PSVC07 HTTP 404"}; !slices.Equal(got, want) || note != "" {
		t.Errorf("some services failed: %v with the note %q, want %v and no note", got, note, want)
	}
	if got := f.valueCalls(); !slices.Equal(got, ids(9)) {
		t.Errorf("some services failed: asked %v", got)
	}
	if len(services[0].Fields) != 1 || len(services[5].Fields) != 1 || len(services[1].Fields) != 0 {
		t.Errorf("some services failed: the values of the others are not all kept")
	}

	// No service could be read: the plan says it once, not on every item.
	f = newFakes(t)
	f.services(ids(3)...)
	f.fieldsOf("PSVC01")
	for _, id := range ids(3) {
		f.pd.Fail("/services/"+id+"/custom_fields/values", pdfake.Fault{Status: 403})
	}
	services, note = read(f)
	want := "PagerDuty did not give the custom field values of 3 of the 3 services (most recently: HTTP 403). " +
		"The plan lists no values. Look them up in PagerDuty, or run plan again."
	if got := unread(services); len(got) != 0 || note != want {
		t.Errorf("no service could be read: %v with the note\n%s\nwant\n%s", got, note, want)
	}

	// What cannot be read is no answer, and the note does not call it one.
	f = newFakes(t)
	f.services(ids(2)...)
	f.fieldsOf("PSVC01")
	for _, id := range ids(2) {
		f.pd.Answer("/services/"+id+"/custom_fields/values", map[string]any{"custom_fields": "not a list"})
	}
	services, note = read(f)
	want = "PagerDuty did not give the custom field values of 2 of the 2 services (most recently: no answer that could be read). " +
		"The plan lists no values. Look them up in PagerDuty, or run plan again."
	if got := unread(services); len(got) != 0 || note != want {
		t.Errorf("no answer could be read: %v with the note\n%s\nwant\n%s", got, note, want)
	}

	// Five calls fail one after another: the read stops asking. Each of them
	// had the client's retries, which the fake's client makes three times.
	f = newFakes(t)
	f.services(ids(12)...)
	for _, id := range ids(12) {
		f.fieldsOf(id, field("tier", "Support tier", "gold"))
	}
	f.pd.Fail("/services/PSVC02/custom_fields/values", notFound)
	for _, id := range []string{"PSVC04", "PSVC05", "PSVC06", "PSVC07", "PSVC08"} {
		f.pd.Fail("/services/"+id+"/custom_fields/values", unavailable, unavailable, unavailable)
	}
	services, note = read(f)
	want = "PagerDuty did not give the custom field values of 6 of the 12 services (most recently: HTTP 503), " +
		"so the read stopped asking and left 4 more unasked. " +
		"The plan lists the values of the other services only, and a service without a message about its custom fields can be one that was not read. " +
		"Look the values up in PagerDuty, or run plan again."
	if got := unread(services); len(got) != 0 || note != want {
		t.Errorf("five calls failed one after another: %v with the note\n%s\nwant\n%s", got, note, want)
	}
	calls := f.valueCalls()
	if got := slices.Compact(slices.Clone(calls)); !slices.Equal(got, ids(8)) || len(calls) != 3+5*3 {
		t.Errorf("five calls failed one after another: %d calls, for %v", len(calls), got)
	}
	if len(services[0].Fields) != 1 || len(services[2].Fields) != 1 || len(services[8].Fields) != 0 {
		t.Errorf("five calls failed one after another: the values read before are not kept")
	}

	// PagerDuty rejects the key: every later call would fail as well.
	f = newFakes(t)
	f.services(ids(4)...)
	for _, id := range ids(4) {
		f.fieldsOf(id, field("tier", "Support tier", "gold"))
	}
	f.pd.Fail("/services/PSVC02/custom_fields/values", pdfake.Fault{Status: 401})
	services, note = read(f)
	want = "PagerDuty did not give the custom field values of 1 of the 4 services (most recently: HTTP 401), " +
		"so the read stopped asking and left 2 more unasked. " +
		"The plan lists the values of the other services only, and a service without a message about its custom fields can be one that was not read. " +
		"Look the values up in PagerDuty, or run plan again."
	if got := f.valueCalls(); len(unread(services)) != 0 || note != want || !slices.Equal(got, ids(2)) {
		t.Errorf("a rejected key: asked %v, with the note\n%s\nwant\n%s", got, note, want)
	}

	// An ID that cannot be part of a path is never sent, and is no failed
	// call: five of them one after another, by ID, do not stop the read.
	f = newFakes(t)
	f.services("PS#VC1", "PS%VC2", "PS/VC3", "PS/VC4", "PS?VC5", "PSVC6", `PS\VC7`)
	f.fieldsOf("PSVC6", field("tier", "Support tier", "gold"))
	services, note = read(f)
	if got := f.valueCalls(); !slices.Equal(got, []string{"PSVC6"}) || note != "" || len(unread(services)) != 6 ||
		unread(services)[0] != "PS#VC1 its ID cannot be part of a request" || len(services[5].Fields) != 1 {
		t.Errorf("IDs that cannot be part of a path: asked %v, unread %v, note %q", got, unread(services), note)
	}
}

func TestCustomFieldsCostOneCallWhereTheAccountDefinesNone(t *testing.T) {
	calls := func(f *fakes) (n int) {
		for _, r := range f.pd.Requests() {
			if strings.Contains(r.Path, "custom_fields") {
				n++
			}
		}
		return n
	}
	services := []any{
		map[string]any{"id": "PSVC1", "name": "Search", "status": "active"},
		map[string]any{"id": "PSVC2", "name": "Mail", "status": "active"},
	}

	f := newFakes(t)
	f.pd.List("/services", "services", services)
	f.pd.Answer("/services/custom_fields", map[string]any{"fields": []any{}})
	s := f.read(t, testkit.NewStore(t), review.PagerDuty)
	if note, err := fieldsNote(t.Context(), s); !s.Complete() || calls(f) != 1 || note != "" || err != nil {
		t.Errorf("no fields: complete %v, %d calls, note %q, %v", s.Complete(), calls(f), note, err)
	}

	// An account whose plan has no custom fields has no values to list.
	f = newFakes(t)
	f.pd.List("/services", "services", services)
	f.pd.Fail("/services/custom_fields", pdfake.Fault{Status: 402})
	s = f.read(t, testkit.NewStore(t), review.PagerDuty)
	if note, err := fieldsNote(t.Context(), s); !s.Complete() || calls(f) != 1 || note != "" || err != nil {
		t.Errorf("not in the plan: complete %v, %d calls, note %q, %v", s.Complete(), calls(f), note, err)
	}

	// Any other failure is said, with what the operator can do about it,
	// and still leaves the services complete.
	f = newFakes(t)
	f.pd.List("/services", "services", services)
	f.pd.Fail("/services/custom_fields", pdfake.Fault{Status: 403})
	s = f.read(t, testkit.NewStore(t), review.PagerDuty)
	want := "PagerDuty did not give the account's service custom fields (HTTP 403), so the plan lists no values. Look them up in PagerDuty, or run plan again."
	if note, err := fieldsNote(t.Context(), s); !s.Complete() || calls(f) != 1 || note != want || err != nil {
		t.Errorf("not allowed: complete %v, %d calls, %v, with the note\n%s\nwant\n%s", s.Complete(), calls(f), err, note, want)
	}

	// Without a service there is nothing to ask about.
	f = newFakes(t)
	f.pd.List("/services", "services", nil)
	if s = f.read(t, testkit.NewStore(t), review.PagerDuty); !s.Complete() || calls(f) != 0 {
		t.Errorf("no services: complete %v, %d calls", s.Complete(), calls(f))
	}
}
