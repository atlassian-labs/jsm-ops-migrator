package services

import (
	"context"
	"fmt"
	"iter"
	"reflect"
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
)

// linked are the links of earlier runs, as a plan finds them: a PagerDuty
// object to the JSM object of the same type.
type linked map[review.Ref]string

func (l linked) Find(pd review.Ref, jsmType string) (review.Ref, bool) {
	id, ok := l[pd]
	return review.Ref{Type: jsmType, ID: id}, ok && pd.Type == jsmType
}

// All gives the links as ones that no call made: each is to an object that
// was there.
func (l linked) All() iter.Seq[run.Mapping] { return l.all(false) }

func (l linked) all(called bool) iter.Seq[run.Mapping] {
	return func(yield func(run.Mapping) bool) {
		for pd, id := range l {
			if !yield(run.Mapping{PagerDuty: pd, JSM: review.Ref{Type: pd.Type, ID: id}, Called: called}) {
				return
			}
		}
	}
}

// made are links whose JSM objects a run created.
type made struct{ linked }

func (m made) All() iter.Seq[run.Mapping] { return m.all(true) }

func teamRef(id string) review.Ref    { return review.Ref{Type: refTeam, ID: id} }
func serviceRef(id string) review.Ref { return review.Ref{Type: refService, ID: id} }

// active is an enabled PagerDuty service with these teams.
func active(id, name string, teams ...sourceTeam) sourceService {
	return sourceService{ID: id, source: source{Name: name, Status: "active", Teams: teams}}
}

var (
	payments = sourceTeam{ID: "PT1", Name: "Payments"}
	platform = sourceTeam{ID: "PT2", Name: "Platform"}
	// teams links both PagerDuty teams to JSM teams, of which only the
	// first has Operations in site.
	teams = linked{teamRef("PT1"): "team-1", teamRef("PT2"): "team-2"}
	site  = targets{services: map[string]target{}, opsTeams: map[string]string{"team-1": opsTeamARI(1)}}
)

func planOf(t *testing.T, s Step, sources []sourceService, tg targets, l links) run.Planned {
	t.Helper()
	p, err := s.plan(sources, tg, l, "")
	if err != nil {
		t.Fatal(err)
	}
	// What the step plans must be a plan the engine takes: keys, references,
	// dependencies and payloads without sensitive data.
	if err := (review.Plan{Version: 1, Items: p.Items, Messages: p.Messages}).Check(); err != nil {
		t.Fatalf("the engine refuses the plan: %v", err)
	}
	return p
}

// item returns the planned item with key, which must be there.
func item(t *testing.T, p run.Planned, key string) review.Item {
	t.Helper()
	for _, it := range p.Items {
		if it.Key == key {
			return it
		}
	}
	t.Fatalf("no item %s among %v", key, keys(p))
	return review.Item{}
}

func keys(p run.Planned) []string {
	out := make([]string, len(p.Items))
	for i, it := range p.Items {
		out[i] = it.Key + " " + string(it.Action)
	}
	return out
}

// raised returns the messages about item (the plan's own for ""), as
// "class code".
func raised(p run.Planned, item string) []string {
	var out []string
	for _, m := range p.Messages {
		if m.Item == item {
			out = append(out, string(m.Class)+" "+m.Code)
		}
	}
	return out
}

func textOf(t *testing.T, p run.Planned, item, code string) string {
	t.Helper()
	for _, m := range p.Messages {
		if m.Item == item && m.Code == code {
			return m.Text
		}
	}
	t.Fatalf("no message %s about %q among %v", code, item, p.Messages)
	return ""
}

// pagerDutyRead reads these services as the PagerDuty read keeps them, for
// what takes a read and not the services.
type pagerDutyRead []sourceService

func (pagerDutyRead) Name() string { return Step{}.Name() }

func (r pagerDutyRead) Read(_ context.Context, _ review.Side, w *discover.Writer) error {
	for _, svc := range r {
		if err := w.Put(kindService, svc.ID, svc.source); err != nil {
			return err
		}
	}
	return nil
}

// linksOf returns what Links gives the steps after this one for sources.
func linksOf(t *testing.T, st *store.Store, s Step, sources []sourceService) []Link {
	t.Helper()
	read, err := discover.Read(t.Context(), st, review.PagerDuty, accounts[review.PagerDuty], []discover.Reader{pagerDutyRead(sources)}, time.Now)
	if err != nil || !read.Complete() {
		t.Fatalf("the read of the services: %v, %v", err, read.Problems())
	}
	links, err := s.Links(t.Context(), read)
	if err != nil {
		t.Fatal(err)
	}
	return links
}

func TestAServiceIsCreatedWithItsTeamAsOwnerAndResponders(t *testing.T) {
	svc := active("PSVC1", "Checkout API", payments)
	svc.Description = "Takes the payments."
	p := planOf(t, Step{}, []sourceService{svc, active("PSVC2", "Search")}, site, teams)

	if got, want := keys(p), []string{"services/PSVC1 create", "services/owner/PSVC1 create", "services/PSVC2 create"}; !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	create, owner := item(t, p, "services/PSVC1"), item(t, p, "services/owner/PSVC1")
	if string(create.Payload) != `{"name":"Checkout API","description":"Takes the payments.","team":"team-1"}` ||
		*create.PagerDuty != serviceRef("PSVC1") || create.JSM != nil || len(create.DependsOn) != 0 {
		t.Errorf("create item: %+v with %s", create, create.Payload)
	}
	if !strings.Contains(create.Summary, `"Checkout API"`) || !strings.Contains(create.Summary, "Tier 3") || !strings.Contains(create.Summary, `team "Payments" (PT1)`) {
		t.Errorf("create summary: %s", create.Summary)
	}
	if string(owner.Payload) != fmt.Sprintf(`{"team":"team-1","opsgenie_team":%q,"created":true}`, opsTeamARI(1)) ||
		!slices.Equal(owner.DependsOn, []string{"services/PSVC1"}) || *owner.PagerDuty != serviceRef("PSVC1") {
		t.Errorf("owner item: %+v with %s", owner, owner.Payload)
	}
	// No PagerDuty team means no owner, and nothing to wait for.
	alone := item(t, p, "services/PSVC2")
	if string(alone.Payload) != `{"name":"Search"}` || !strings.Contains(alone.Summary, "without an owner") {
		t.Errorf("a service without a team: %s, %s", alone.Payload, alone.Summary)
	}
	if got := raised(p, ""); !slices.Equal(got, []string{"information related_data_not_migrated"}) || len(p.Messages) != 1 {
		t.Errorf("messages: %v", p.Messages)
	}
}

func TestAmongSeveralTeamsTheOperatorChoosesTheOwner(t *testing.T) {
	svc := active("PSVC1", "Checkout API", platform, payments)

	p := planOf(t, Step{}, []sourceService{svc}, site, teams)
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 manual"}) {
		t.Fatalf("without a choice: %v", got)
	}
	text := textOf(t, p, "services/PSVC1", "owner_choice_required")
	for _, want := range []string{`team "Platform" (PT2)`, `team "Payments" (PT1)`, "--service-owners PSVC1=TEAM"} {
		if !strings.Contains(text, want) {
			t.Errorf("the blocker lacks %q: %s", want, text)
		}
	}
	if got := raised(p, "services/PSVC1"); !slices.Equal(got, []string{"blocker owner_choice_required"}) {
		t.Errorf("messages: %v", got)
	}
	// The teams are named in the order of their IDs, so PagerDuty listing
	// them in another order makes no other plan. The service keeps the
	// order PagerDuty gave.
	swapped := planOf(t, Step{}, []sourceService{active("PSVC1", "Checkout API", payments, platform)}, site, teams)
	if again := textOf(t, swapped, "services/PSVC1", "owner_choice_required"); again != text ||
		!strings.Contains(text, `team "Payments" (PT1), team "Platform" (PT2)`) || svc.Teams[0] != platform {
		t.Errorf("the teams in another order: %s\nand before: %s\nthe service's teams: %v", again, text, svc.Teams)
	}
	// The order is that of the IDs and not of the names: a team that is
	// renamed keeps its place.
	billing := sourceTeam{ID: "PT3", Name: "Billing"}
	three := planOf(t, Step{}, []sourceService{active("PSVC1", "Checkout API", billing, platform, payments)}, site, teams)
	if text := textOf(t, three, "services/PSVC1", "owner_choice_required"); !strings.Contains(text, `team "Payments" (PT1), team "Platform" (PT2), team "Billing" (PT3)`) {
		t.Errorf("three teams whose names have another order than their IDs: %s", text)
	}

	chosen := Step{Choices: Choices{Owners: map[string]string{"PSVC1": "PT1"}}}
	p = planOf(t, chosen, []sourceService{svc}, site, teams)
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 create", "services/owner/PSVC1 create"}) ||
		!strings.Contains(string(item(t, p, "services/PSVC1").Payload), `"team":"team-1"`) {
		t.Errorf("with a choice: %v", got)
	}

	// A team the service does not have is a typing mistake, not a choice,
	// also for a service with a single team.
	wrong := Step{Choices: Choices{Owners: map[string]string{"PSVC1": "PT9", "PSVC2": "PT2", "PSVC3": "PT1"}}}
	p = planOf(t, wrong, []sourceService{svc, active("PSVC2", "Search", payments), active("PSVC3", "Reports")}, site, teams)
	for _, key := range []string{"services/PSVC1", "services/PSVC2", "services/PSVC3"} {
		if got := raised(p, key); !slices.Equal(got, []string{"blocker owner_choice_invalid"}) || item(t, p, key).Action != review.Manual {
			t.Errorf("%s with a team it does not have: %v", key, got)
		}
	}
	if text := textOf(t, p, "services/PSVC1", "owner_choice_invalid"); !strings.Contains(text, `PagerDuty lists team "Payments" (PT1), team "Platform" (PT2) for it. Correct the setting`) {
		t.Errorf("the blocker of a service with teams: %s", text)
	}
	// A service without a team has no team to correct the choice to.
	if text := textOf(t, p, "services/PSVC3", "owner_choice_invalid"); !strings.Contains(text, "PagerDuty lists no team for it") ||
		!strings.Contains(text, "Remove the service from the setting") || strings.Contains(text, "Correct") {
		t.Errorf("the blocker of a service without a team: %s", text)
	}
}

func TestAServiceWaitsForItsOwnerTeam(t *testing.T) {
	p := planOf(t, Step{}, []sourceService{
		active("PSVC1", "Checkout API", sourceTeam{ID: "PT9", Name: "Unmigrated"}),
		active("PSVC2", "Search", platform),
	}, site, teams)
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 skip", "services/PSVC2 skip"}) {
		t.Fatalf("planned %v", got)
	}
	if got := raised(p, "services/PSVC1"); !slices.Equal(got, []string{"manual_task owner_team_not_migrated"}) {
		t.Errorf("a team that is not migrated: %v", got)
	}
	// Only a team with Operations can own a service.
	if got := raised(p, "services/PSVC2"); !slices.Equal(got, []string{"manual_task owner_team_without_operations"}) ||
		!strings.Contains(textOf(t, p, "services/PSVC2", "owner_team_without_operations"), `"team-2"`) {
		t.Errorf("a team without Operations: %v", got)
	}
}

func TestServicesPagerDutyHasOffAreLeftOutWithOneWarning(t *testing.T) {
	with := func(id, status string) sourceService {
		s := active(id, "Service "+id)
		s.Status = status
		return s
	}
	s := Step{Choices: Choices{Exclude: map[string]bool{"PSVC5": true, "PSVC1": true}, Defer: map[string]bool{"PSVC6": true}}}
	p := planOf(t, s, []sourceService{
		with("PSVC1", "disabled"), with("PSVC2", "disabled"), with("PSVC3", "maintenance"), with("PSVC4", "warning"),
		with("PSVC5", "active"), with("PSVC6", "critical"), with("PSVC7", "paused"), with("PSVC8", "critical"),
	}, site, teams)

	want := []string{"services/PSVC1 skip", "services/PSVC2 skip", "services/PSVC3 skip", "services/PSVC4 create",
		"services/PSVC5 skip", "services/PSVC6 skip", "services/PSVC7 manual", "services/PSVC8 create"}
	if got := keys(p); !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	for key, why := range map[string]string{
		"services/PSVC1": "excluded with --exclude-services", "services/PSVC2": "disabled", "services/PSVC3": "in maintenance",
		"services/PSVC6": "deferred with --defer-services", "services/PSVC7": "a status for it that this build does not know",
	} {
		if s := item(t, p, key).Summary; !strings.Contains(s, why) {
			t.Errorf("%s: %s", key, s)
		}
	}
	// One warning for all of them, and none for what the operator left out.
	if got := raised(p, ""); !slices.Equal(got, []string{"warning skipped_by_status", "information related_data_not_migrated"}) {
		t.Errorf("the plan's messages: %v", got)
	}
	if text := textOf(t, p, "", "skipped_by_status"); !strings.HasSuffix(text, ": PSVC2, PSVC3.") {
		t.Errorf("the warning: %s", text)
	}
	if got := raised(p, "services/PSVC7"); !slices.Equal(got, []string{"manual_task status_unknown"}) {
		t.Errorf("an unknown status: %v", got)
	}

	// A long list names the first services and counts the rest.
	var many []sourceService
	for i := range maxListed + 5 {
		many = append(many, with(fmt.Sprintf("PSVC%02d", i), "disabled"))
	}
	p = planOf(t, Step{}, many, site, teams)
	if text := textOf(t, p, "", "skipped_by_status"); !strings.Contains(text, "PSVC19 and 5 more") || strings.Contains(text, "PSVC20") {
		t.Errorf("a long warning: %s", text)
	}
}

func TestAServiceTheSiteHasIsLinkedNotCreatedAgain(t *testing.T) {
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{
		serviceARI(1): {Name: "checkout api"},
		serviceARI(2): {Name: "Search"},
		serviceARI(3): {Name: "Billing"},
		serviceARI(4): {Name: "billing"},
		serviceARI(5): {NameWithheld: true},
	}}
	sources := []sourceService{
		active("PSVC1", "Checkout API"), active("PSVC2", "Renamed since"), active("PSVC3", "Billing"),
		active("PSVC4", "Reports"), active("PSVC5", ""),
	}
	sources[4].NameWithheld = true
	earlier := linked{serviceRef("PSVC2"): serviceARI(2), serviceRef("PSVC4"): serviceARI(9), serviceRef("PSVC5"): serviceARI(5)}

	p := planOf(t, Step{}, sources, tg, earlier)
	want := []string{"services/PSVC1 map", "services/PSVC2 map", "services/PSVC3 manual", "services/PSVC4 create", "services/PSVC5 map"}
	if got := keys(p); !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	// A name is all that ties PSVC1 to the site's service, so someone accepts it.
	byName := item(t, p, "services/PSVC1")
	if *byName.JSM != (review.Ref{Type: refService, ID: serviceARI(1)}) || !slices.Equal(raised(p, byName.Key), []string{"warning matched_by_name"}) {
		t.Errorf("a service matched by name: %+v, %v", byName.JSM, raised(p, byName.Key))
	}
	// A link an earlier run made needs no one, whatever the names are now.
	for key, ari := range map[string]string{"services/PSVC2": serviceARI(2), "services/PSVC5": serviceARI(5)} {
		if it := item(t, p, key); it.JSM.ID != ari || len(raised(p, key)) != 0 {
			t.Errorf("%s: linked to %v with %v", key, it.JSM, raised(p, key))
		}
	}
	if got := raised(p, "services/PSVC3"); !slices.Equal(got, []string{"blocker several_services_match"}) {
		t.Errorf("a name two JSM services have: %v", got)
	}
	// The service PSVC4 was linked to is gone, for example rolled back.
	if got := raised(p, "services/PSVC4"); !slices.Equal(got, []string{"information linked_service_gone"}) {
		t.Errorf("a link to a service that is gone: %v", got)
	}

	// A service the operator names to create is not linked by its name. It
	// is not created under a name the site has either: that takes a name of
	// its own (TestNoServiceIsCreatedUnderANameTheSiteHas).
	create := Step{Choices: Choices{Create: map[string]bool{"PSVC1": true, "PSVC3": true}}}
	p = planOf(t, create, sources, tg, earlier)
	for _, key := range []string{"services/PSVC1", "services/PSVC3"} {
		if it := item(t, p, key); it.Action != review.Manual || it.JSM != nil || !slices.Equal(raised(p, key), []string{"blocker create_name_in_use"}) {
			t.Errorf("%s with %s: %s, %v", key, createFlag, it.Action, raised(p, key))
		}
	}
}

func TestPagerDutyServicesWithOneNameAreLeftToTheOperator(t *testing.T) {
	sources := []sourceService{active("PSVC1", "Search"), active("PSVC2", "SEARCH"), active("PSVC3", "Reports")}
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{serviceARI(1): {Name: "search"}}}

	p := planOf(t, Step{}, sources, tg, linked{})
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 manual", "services/PSVC2 manual", "services/PSVC3 create"}) {
		t.Fatalf("planned %v", got)
	}
	if text := textOf(t, p, "services/PSVC2", "name_not_unique"); !strings.Contains(text, "PSVC1, PSVC2") {
		t.Errorf("the task: %s", text)
	}

	// With one of them left out, the other is the service of that name.
	p = planOf(t, Step{Choices: Choices{Defer: map[string]bool{"PSVC2": true}}}, sources, tg, linked{})
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 map", "services/PSVC2 skip", "services/PSVC3 create"}) {
		t.Errorf("with one deferred: %v", got)
	}
	// One an earlier run linked keeps its link, and its name stays taken.
	p = planOf(t, Step{}, sources, tg, linked{serviceRef("PSVC2"): serviceARI(1)})
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 manual", "services/PSVC2 map", "services/PSVC3 create"}) {
		t.Errorf("with one linked: %v", got)
	}
}

func TestWhatThePlanCannotCarryIsReportedNotDropped(t *testing.T) {
	long := active("PSVC1", strings.Repeat("n", maxName-1)+"é😀 and more")
	noDescription := active("PSVC2", "Search")
	noDescription.DescriptionWithheld = true
	noDescription.Settings = []string{lowUrgency, autoResolve, integrations}
	noName := active("PSVC3", "")
	noName.NameWithheld = true
	unnamed := active("PSVC4", "")
	mapped := active("PSVC5", "Reports")
	mapped.Settings = []string{integrations}

	p := planOf(t, Step{}, []sourceService{long, noDescription, noName, unnamed, mapped}, site, linked{serviceRef("PSVC5"): serviceARI(5)})
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 create", "services/PSVC2 create", "services/PSVC3 manual", "services/PSVC4 manual", "services/PSVC5 create"}) {
		t.Fatalf("planned %v", got)
	}
	// The name is cut where JSM stops taking it, between two characters.
	if got, want := string(item(t, p, "services/PSVC1").Payload), fmt.Sprintf(`{"name":%q}`, strings.Repeat("n", maxName-1)+"é"); got != want {
		t.Errorf("a long name: %s", got)
	}
	for key, want := range map[string][]string{
		"services/PSVC1": {"information name_truncated"},
		"services/PSVC2": {"manual_task description_withheld"},
		"services/PSVC3": {"manual_task name_withheld"},
		"services/PSVC4": {"manual_task name_missing"},
		"services/PSVC5": {"information linked_service_gone"},
	} {
		if got := raised(p, key); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", key, got, want)
		}
	}
	if s := item(t, p, "services/PSVC2").Summary; !strings.HasSuffix(s, " Not migrated: low urgency, auto-resolve, integrations.") {
		t.Errorf("the summary of a service with settings: %s", s)
	}
	if text := textOf(t, p, "", "settings_not_migrated"); !strings.Contains(text, "low urgency (1), auto-resolve (1), integrations (2).") {
		t.Errorf("the settings in use: %s", text)
	}
}

func TestCustomFieldValuesAreListedWithTheirService(t *testing.T) {
	withFields := active("PSVC1", "Search")
	withFields.Fields = []fieldValue{
		{Name: "Lead", Withheld: true}, {Name: "Regions", Value: "eu, us"}, {Name: "Routing key", Withheld: true, ByName: true},
		{Name: "Support tier", Value: "gold"}, {Value: "nameless"},
	}
	off := active("PSVC2", "Batch")
	off.Status = "disabled"
	off.Fields = []fieldValue{{Name: "Owner", Withheld: true}}
	unread := active("PSVC4", "Reports")
	unread.FieldsUnread = "HTTP 404"
	sources := []sourceService{withFields, off, active("PSVC3", "Mail"), unread}

	p := planOf(t, Step{}, sources, site, teams)
	want := `The service's custom fields are not migrated. In PagerDuty, ` +
		`"Lead" has a value that is withheld, because it looks like it holds a phone number or a credential; ` +
		`"Regions" is "eu, us"; ` +
		`"Routing key" has a value that is withheld, because the field's name says that it holds a credential or contact data; ` +
		`"Support tier" is "gold"; a field without a name the plan can show is "nameless".`
	if text := textOf(t, p, "services/PSVC1", "custom_fields_not_migrated"); text != want {
		t.Errorf("the values of a service: %s", text)
	}
	// A service that is left out loses its values too, so they are listed.
	if got := raised(p, "services/PSVC2"); !slices.Equal(got, []string{"information custom_fields_not_migrated"}) {
		t.Errorf("a service that is left out: %v", got)
	}
	if got := raised(p, "services/PSVC3"); len(got) != 0 {
		t.Errorf("a service without values: %v", got)
	}
	// A service whose values could not be read is not one without values:
	// its own item says so, and what the operator can do about it.
	if got := raised(p, "services/PSVC4"); !slices.Equal(got, []string{"manual_task custom_fields_not_read"}) {
		t.Errorf("a service whose values were not read: %v", got)
	}
	want = "The custom field values of this service could not be read (HTTP 404), so the plan does not list them. Look them up in PagerDuty, or run plan again."
	if text := textOf(t, p, "services/PSVC4", "custom_fields_not_read"); text != want {
		t.Errorf("a service whose values were not read: %s", text)
	}
	listed := " Custom fields are not migrated either: the plan lists the values each service has in a message of its own."
	if text := textOf(t, p, "", "related_data_not_migrated"); !strings.HasSuffix(text, "and the plan does not read them."+listed) {
		t.Errorf("the note on what is not migrated: %s", text)
	}
	if got := raised(p, ""); !slices.Equal(got, []string{"warning skipped_by_status", "information related_data_not_migrated"}) {
		t.Errorf("the plan's messages: %v", got)
	}

	// The read stopped asking, or got no values at all: the plan says so
	// once, as something to do, and promises no list beside it.
	note := "PagerDuty did not give the custom field values of 1 of the 4 services."
	p, err := Step{}.plan(sources, site, teams, note)
	if err != nil {
		t.Fatal(err)
	}
	if err := (review.Plan{Version: 1, Items: p.Items, Messages: p.Messages}).Check(); err != nil {
		t.Fatalf("the engine refuses the plan: %v", err)
	}
	if got := raised(p, ""); !slices.Equal(got, []string{"warning skipped_by_status", "manual_task custom_fields_not_listed", "information related_data_not_migrated"}) ||
		textOf(t, p, "", "custom_fields_not_listed") != note {
		t.Errorf("with a read that stopped asking: %v", got)
	}
	if text := textOf(t, p, "", "related_data_not_migrated"); !strings.HasSuffix(text, "and the plan does not read them.") {
		t.Errorf("the note beside a read that stopped asking: %s", text)
	}

	// An account without values has nothing to list, and nothing is promised.
	p = planOf(t, Step{}, []sourceService{active("PSVC3", "Mail")}, site, teams)
	if text := textOf(t, p, "", "related_data_not_migrated"); !strings.HasSuffix(text, "and the plan does not read them.") {
		t.Errorf("the note for services without values: %s", text)
	}
}

// listedInPlanJSON is the list of a service's custom field values as
// plan.json holds it: after the redactor of the review files, which reads a
// key and its value where it finds a word, a colon and a text.
func listedInPlanJSON(t *testing.T, fields []fieldValue) string {
	t.Helper()
	svc := active("PSVC1", "Search")
	svc.Fields = fields
	p := planOf(t, Step{}, []sourceService{svc}, site, teams)
	data, err := review.Encode(review.Plan{Version: 1, Items: p.Items, Messages: p.Messages})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := review.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range decoded.Messages {
		if m.ID() == "services/PSVC1/custom_fields_not_migrated" {
			return m.Text
		}
	}
	t.Fatal("plan.json has no list of the service's custom field values")
	return ""
}

func TestTheRedactorLeavesTheListOfCustomFieldValuesAsItIs(t *testing.T) {
	for name, fields := range map[string][]fieldValue{
		"names the redactor knows as keys": {
			{Name: "Stage", Value: "production"}, {Name: "Address", Value: "Building 4, floor 2"}, {Name: "Escalate to", Value: "Tier 2"},
			{Name: "Device", Value: "router"}, {Name: "Secret", Value: "no"},
		},
		"a withheld value between two others":  {{Name: "Stage", Value: "production"}, {Name: "Hotline phone", Withheld: true}, {Name: "Support tier", Value: "gold"}},
		"a value withheld for its name, first": {{Name: "Admin password", Withheld: true, ByName: true}, {Name: "Support tier", Value: "gold"}},
		"a value withheld for its name, last":  {{Name: "Support tier", Value: "gold"}, {Name: "Admin password", Withheld: true, ByName: true}},
		"a colon and an equals sign in values": {{Name: "Owner", Value: "team: payments"}, {Name: "Notes", Value: "see the wiki; owner=platform"}},
		"values that start with a sign":        {{Name: "Mode", Value: "= fast"}, {Name: "Other mode", Value: ": slow"}},
		"a colon in a name":                    {{Name: "Owner: team", Value: "payments"}, {Name: "Support tier", Value: "gold"}},
		"times and links":                      {{Name: "Window", Value: "09:00-17:00"}, {Name: "Go live", Value: "2026-01-01T00:00:00Z"}, {Name: "Runbook", Value: "https://wiki.example.com/pages/12345678"}},
		"a field without a name":               {{Value: "gold"}, {Withheld: true}},
		// What the redactor would cut out of the sentence is said to be withheld.
		"values the redactor takes for credentials": {{Name: "Support plan", Value: "Basic monitoring"}, {Name: "Routing", Value: "to: payments@example.com"}},
		// A value that ends as a pair begins is harmless alone. In the
		// sentence, what follows it is the value of its key.
		"values that end in a key and a sign": {
			{Name: "Header", Value: "cookie:"}, {Name: "Kind", Value: "phone:"}, {Name: "Mode", Value: "token="},
			{Name: "Step", Value: "reset password: "}, {Name: "Support tier", Value: "gold"},
		},
		"a value that ends in a key and a sign, last": {{Name: "Support tier", Value: "gold"}, {Name: "Header", Value: "cookie:"}},
		"a value that ends in a sign and no key":      {{Name: "Notes", Value: "see below:"}, {Name: "Checksum", Value: "dGVzdA=="}, {Name: "Support tier", Value: "gold"}},
		// A quotation mark left open after a key is closed by the next one,
		// which can be an apostrophe in any field after it.
		"a value that leaves a quotation mark open": {{Name: "Login", Value: "password='"}, {Name: "Stage", Value: "production"}, {Name: "Lead", Value: "the team's"}},
		"a name that leaves a quotation mark open":  {{Name: `Phone:"`, Value: "gold"}, {Name: "Stage", Value: "production"}},
	} {
		raw, inFile := listFields(fields), listedInPlanJSON(t, fields)
		if inFile != raw || !strings.HasSuffix(inFile, ".") {
			t.Errorf("%s: the list\n%s\nis in plan.json as\n%s", name, raw, inFile)
		}
		if strings.Contains(inFile, "[redacted]") {
			t.Errorf("%s: the redactor took a value out: %s", name, inFile)
		}
	}
	want := `The service's custom fields are not migrated. In PagerDuty, ` +
		`"Support plan" has a value that is withheld, because it looks like it holds a phone number or a credential; ` +
		`"Routing" has a value that is withheld, because it looks like it holds a phone number or a credential; ` +
		`a field without a name the plan can show is "on".`
	fields := []fieldValue{{Name: "Support plan", Value: "Basic monitoring"}, {Name: "Routing", Value: "to: payments@example.com"}, {Name: "Basic monitoring", Value: "on"}}
	if got := listedInPlanJSON(t, fields); got != want {
		t.Errorf("a name and values the redactor takes for credentials: %s", got)
	}
	// Only the field whose text makes the pair is said without it: the
	// others keep their names and values, and a sign alone makes no pair.
	// Nor are two spaces, which every review file writes as one, a change
	// the redactor made.
	want = `The service's custom fields are not migrated. In PagerDuty, ` +
		`"Header" has a value that is withheld, because it looks like it holds a phone number or a credential; ` +
		`"Notes" is "see below:"; "Checksum" is "dGVzdA=="; ` +
		`"Login" has a value that is withheld, because it looks like it holds a phone number or a credential; ` +
		`a field without a name the plan can show is "gold"; "Lead" is "the team's"; "Motto" is "Stay calm".`
	fields = []fieldValue{
		{Name: "Header", Value: "phone:"}, {Name: "Notes", Value: "see below:"}, {Name: "Checksum", Value: "dGVzdA=="},
		{Name: "Login", Value: "password='"}, {Name: `Phone:"`, Value: "gold"}, {Name: "Lead", Value: "the team's"}, {Name: "Motto", Value: "Stay  calm"},
	}
	if got := listedInPlanJSON(t, fields); got != want {
		t.Errorf("names and values that make a pair only in the sentence: %s", got)
	}
}

func TestOnAFreeSiteEveryServiceIsForTheOperator(t *testing.T) {
	off := active("PSVC2", "Batch")
	off.Status = "disabled"
	// The site was not read, so no link can be checked against it.
	p := planOf(t, Step{JSMPlan: "free"}, []sourceService{active("PSVC1", "Checkout API", payments, platform), off, active("PSVC3", "Search")},
		targets{services: map[string]target{}, opsTeams: map[string]string{}}, linked{serviceRef("PSVC3"): serviceARI(3)})
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 manual", "services/PSVC2 skip", "services/PSVC3 manual"}) {
		t.Fatalf("planned %v", got)
	}
	if got := raised(p, ""); !slices.Equal(got, []string{"warning skipped_by_status", "information free_plan", "information related_data_not_migrated"}) ||
		len(p.Messages) != 3 {
		t.Errorf("messages: %v", p.Messages)
	}
}

func TestTheOwnerOfALinkedServiceIsComparedNotChanged(t *testing.T) {
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{
		serviceARI(1): {Name: "Checkout API", Owned: true, OwnerTeam: "team-1"},
		serviceARI(2): {Name: "Search"},
		serviceARI(3): {Name: "Reports", Owned: true, OwnerTeam: "team-7"},
		serviceARI(4): {Name: "Batch", Owned: true},
		serviceARI(5): {Name: "Mail"},
	}}
	earlier := linked{teamRef("PT1"): "team-1"}
	for i := 1; i <= 5; i++ {
		earlier[serviceRef(fmt.Sprintf("PSVC%d", i))] = serviceARI(i)
	}
	p := planOf(t, Step{}, []sourceService{
		active("PSVC1", "Checkout API", payments), active("PSVC2", "Search", payments), active("PSVC3", "Reports", payments),
		active("PSVC4", "Batch", payments), active("PSVC5", "Mail", sourceTeam{ID: "PT9"}),
	}, tg, earlier)
	for key, want := range map[string][]string{
		"services/PSVC1": nil,
		"services/PSVC2": {"information owner_not_set"},
		"services/PSVC3": {"information owner_differs"},
		"services/PSVC4": {"information owner_differs"},
		// The owner in PagerDuty has no JSM team to compare with.
		"services/PSVC5": nil,
	} {
		if it := item(t, p, key); it.Action != review.Map || !slices.Equal(raised(p, key), want) {
			t.Errorf("%s: %s with %v, want map with %v", key, it.Action, raised(p, key), want)
		}
	}
}

// A service a run created that has no owner team gets it from the next plan:
// the owner call was lost, refused or skipped, and nothing else makes it
// again. Where the plan cannot set the owner yet, the service's item says
// what that waits for. A service that was only linked is someone else's, and
// stays as it is.
func TestTheOwnerOfAServiceARunCreatedIsSetByALaterPlan(t *testing.T) {
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{
		serviceARI(1): {Name: "Checkout API"},
		serviceARI(2): {Name: "Search", Owned: true, OwnerTeam: "team-7"},
		serviceARI(3): {Name: "Reports"},
		serviceARI(4): {Name: "Batch"},
		serviceARI(5): {Name: "Mail"},
		serviceARI(6): {Name: "Billing"},
		serviceARI(7): {Name: "Ledger", Owned: true, OwnerTeam: "team-7"},
	}}
	earlier := linked{teamRef("PT1"): "team-1", teamRef("PT2"): "team-2"}
	for i := 1; i <= 7; i++ {
		earlier[serviceRef(fmt.Sprintf("PSVC%d", i))] = serviceARI(i)
	}
	sources := []sourceService{
		active("PSVC1", "Checkout API", payments), active("PSVC2", "Search", payments),
		// Its owner has a JSM team without Operations, which can own nothing.
		active("PSVC3", "Reports", platform),
		// PagerDuty lists two teams for it, and the operator chose neither.
		active("PSVC4", "Batch", platform, payments),
		// Its owner has no JSM team.
		active("PSVC5", "Mail", sourceTeam{ID: "PT9", Name: "Unmigrated"}),
		// No PagerDuty team means no owner, so nothing is outstanding, and
		// neither is it for a service someone gave an owner.
		active("PSVC6", "Billing"), active("PSVC7", "Ledger", platform, payments),
	}

	p := planOf(t, Step{}, sources, tg, made{earlier})
	want := []string{"services/PSVC1 map", "services/owner/PSVC1 create", "services/PSVC2 map", "services/PSVC3 map",
		"services/PSVC4 map", "services/PSVC5 map", "services/PSVC6 map", "services/PSVC7 map"}
	if got := keys(p); !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	owner := item(t, p, "services/owner/PSVC1")
	if string(owner.Payload) != fmt.Sprintf(`{"team":"team-1","opsgenie_team":%q}`, opsTeamARI(1)) ||
		!slices.Equal(owner.DependsOn, []string{"services/PSVC1"}) || *owner.PagerDuty != serviceRef("PSVC1") {
		t.Errorf("owner item: %+v with %s", owner, owner.Payload)
	}
	// The summary says what is known: not who left the service without its
	// owner, which may be someone who removed it in JSM since.
	if !strings.Contains(owner.Summary, "an earlier run created and which has no owner team now") || len(raised(p, "services/PSVC1")) != 0 {
		t.Errorf("owner summary %q, messages %v", owner.Summary, raised(p, "services/PSVC1"))
	}
	// An owner that is there is never replaced, and one that cannot be set
	// yet is a task that says what the operator can do about it.
	for key, want := range map[string][]string{
		"services/PSVC2": {"information owner_differs"},
		"services/PSVC3": {"manual_task owner_outstanding"},
		"services/PSVC4": {"manual_task owner_outstanding"},
		"services/PSVC5": {"manual_task owner_outstanding"},
		"services/PSVC6": nil,
		"services/PSVC7": nil,
	} {
		if got := raised(p, key); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", key, got, want)
		}
	}
	for key, want := range map[string][]string{
		"services/PSVC3": {`team "Platform" (PT2)`, `JSM team "team-2"`, "the JSM read lists no Operations for that team", "The run of a plan that migrates the team turns Operations on for it"},
		"services/PSVC4": {`team "Payments" (PT1), team "Platform" (PT2)`, "--service-owners PSVC4=TEAM", "or set the owner in JSM"},
		"services/PSVC5": {`team "Unmigrated" (PT9)`, "is not linked to a JSM team yet", "The run of a plan that migrates the team links it"},
	} {
		text := textOf(t, p, key, "owner_outstanding")
		for _, part := range append(want, "An earlier run created this JSM service, and it has no owner team now.") {
			if !strings.Contains(text, part) {
				t.Errorf("%s: the task lacks %q: %s", key, part, text)
			}
		}
		// Leaving out a service the site already has settles nothing.
		if strings.Contains(text, deferFlag) || strings.Contains(text, excludeFlag) {
			t.Errorf("%s: the task offers to leave the service out: %s", key, text)
		}
	}

	// The same services, linked and not created by a run.
	p = planOf(t, Step{}, sources, tg, earlier)
	want = []string{"services/PSVC1 map", "services/PSVC2 map", "services/PSVC3 map", "services/PSVC4 map",
		"services/PSVC5 map", "services/PSVC6 map", "services/PSVC7 map"}
	if got := keys(p); !slices.Equal(got, want) {
		t.Fatalf("for services a run only linked: %v, want %v", got, want)
	}
	for key, want := range map[string][]string{
		"services/PSVC1": {"information owner_not_set"},
		"services/PSVC2": {"information owner_differs"},
		"services/PSVC3": {"information owner_not_set"},
		"services/PSVC4": nil,
		"services/PSVC5": nil,
		"services/PSVC6": nil,
		"services/PSVC7": nil,
	} {
		if got := raised(p, key); !slices.Equal(got, want) {
			t.Errorf("%s, only linked: %v, want %v", key, got, want)
		}
	}
}

// A choice that names no team of the service is a mistake, whatever the plan
// does with the service: Links gives the steps after this one no owner for
// it. So the plan says it on every service Links reports as not left out,
// and once.
func TestAnOwnerChoiceThatIsNoTeamOfTheServiceBlocksWhateverThePlanDoesWithTheService(t *testing.T) {
	long := strings.Repeat("a", maxName+45)
	with := func(change func(*sourceService)) []sourceService {
		svc := active("PSVC1", "Checkout API", platform, payments)
		change(&svc)
		return []sourceService{svc}
	}
	plain := with(func(*sourceService) {})
	status := func(status string) []sourceService {
		return with(func(svc *sourceService) { svc.Status = status })
	}
	named := func(name string) []sourceService {
		return with(func(svc *sourceService) { svc.Name = name })
	}
	// has is a site with services of these names.
	has := func(names ...string) targets {
		tg := targets{opsTeams: site.opsTeams, services: map[string]target{}}
		for i, name := range names {
			tg.services[serviceARI(i+1)] = target{Name: name}
		}
		return tg
	}
	own := linked{teamRef("PT1"): "team-1", serviceRef("PSVC1"): serviceARI(1)}
	only := map[string]bool{"PSVC1": true}

	st := testkit.NewStore(t)
	for _, tc := range []struct {
		name    string
		step    Step
		sources []sourceService
		site    targets
		links   links
		// action is what the plan does with the service, and with a message
		// that shows which way the plan went, where that way has one.
		action  review.Action
		with    string
		leftOut bool
	}{
		{"excluded", Step{Choices: Choices{Exclude: only}}, plain, has(), teams, review.Skip, "", true},
		{"deferred", Step{Choices: Choices{Defer: only}}, plain, has(), teams, review.Skip, "", true},
		{"disabled", Step{}, status("disabled"), has(), teams, review.Skip, "", true},
		{"in maintenance", Step{}, status("maintenance"), has(), teams, review.Skip, "", true},
		{"of a status this build does not know", Step{}, status("paused"), has(), teams, review.Manual, "manual_task status_unknown", false},
		{"on a free site", Step{JSMPlan: "free"}, plain, has(), teams, review.Manual, "", false},
		{"with a JSM read that holds no services", Step{}, plain, targets{notRead: true, whyNotRead: statedFree}, teams, review.Manual, "", false},
		{"linked by an earlier run", Step{}, plain, has("Checkout API"), own, review.Map, "", false},
		{"created by an earlier run", Step{}, plain, has("Checkout API"), made{own}, review.Map, "", false},
		{"linked, with one team", Step{}, with(func(svc *sourceService) { svc.Teams = []sourceTeam{payments} }), has("Checkout API"), own, review.Map, "", false},
		{"without a name", Step{}, named(""), has(), teams, review.Manual, "manual_task name_missing", false},
		{"with a name that is withheld", Step{}, with(func(svc *sourceService) { svc.Name, svc.NameWithheld = "", true }), has(), teams, review.Manual, "manual_task name_withheld", false},
		{"with the name of another PagerDuty service", Step{}, append(plain, active("PSVC2", "checkout api")), has(), teams, review.Manual, "manual_task name_not_unique", false},
		{"with the name of a JSM service", Step{}, plain, has("Checkout API"), teams, review.Map, "warning matched_by_name", false},
		{"with the name of two JSM services", Step{}, plain, has("Checkout API", "checkout api"), teams, review.Manual, "blocker several_services_match", false},
		{"with the name of a JSM service that stands for another", Step{}, plain, has("Checkout API"), linked{serviceRef("PSVC7"): serviceARI(1)}, review.Manual, "blocker service_linked_elsewhere", false},
		{"with the cut name of another PagerDuty service", Step{}, append(named(long), active("PSVC2", long[:maxName])), has(), teams, review.Manual, "manual_task cut_name_not_unique", false},
		{"with the cut name of a JSM service", Step{}, named(long), has(long[:maxName]), teams, review.Manual, "blocker cut_name_in_use", false},
		{"to create", Step{}, plain, has(), teams, review.Manual, "", false},
		{"named to create, with the name of a JSM service", Step{Choices: Choices{Create: only}}, plain, has("Checkout API"), teams, review.Manual, "blocker create_name_in_use", false},
		{"to create under a name of its own", Step{Choices: Choices{Create: only, CreateAs: map[string]string{"PSVC1": "Checkout v2"}}}, plain, has("Checkout API"), teams, review.Manual, "", false},
		{"whose linked service is gone", Step{}, plain, has(), linked{serviceRef("PSVC1"): serviceARI(9)}, review.Manual, "information linked_service_gone", false},
		{"without a team", Step{}, with(func(svc *sourceService) { svc.Teams = nil }), has(), teams, review.Manual, "", false},
	} {
		tc.step.Choices.Owners = map[string]string{"PSVC1": "PT9"}
		p := planOf(t, tc.step, tc.sources, tc.site, tc.links)
		got := raised(p, "services/PSVC1")
		if it := item(t, p, "services/PSVC1"); it.Action != tc.action || (tc.with != "" && !slices.Contains(got, tc.with)) {
			t.Errorf("a service %s: %s with %v, want %s with %q", tc.name, it.Action, got, tc.action, tc.with)
		}
		said := 0
		for _, m := range got {
			if m == "blocker owner_choice_invalid" {
				said++
			}
		}
		link := linksOf(t, st, tc.step, tc.sources)[0]
		if link.Service != "PSVC1" || link.OwnerTeam != "" || link.LeftOut != tc.leftOut || said > 1 || (said == 1) == link.LeftOut {
			t.Errorf("a service %s: the plan says it %d times in %v, and Links gives %+v", tc.name, said, got, link)
		}
		if said == 1 {
			if text := textOf(t, p, "services/PSVC1", "owner_choice_invalid"); !strings.Contains(text, `"PT9"`) || !strings.Contains(text, ownersFlag) {
				t.Errorf("a service %s: the blocker does not name the choice: %s", tc.name, text)
			}
		}
	}

	// Several teams and no choice yet block nothing that is only linked.
	p := planOf(t, Step{}, plain, has("Checkout API"), teams)
	if got := raised(p, "services/PSVC1"); !slices.Equal(got, []string{"warning matched_by_name"}) {
		t.Errorf("without a choice: %v", got)
	}
}

// Only the whole name says that a JSM service is the PagerDuty service, and
// a JSM service stands for one PagerDuty service.
func TestALinkByNameNeedsTheWholeNameAndAServiceNoOtherStandsFor(t *testing.T) {
	long := strings.Repeat("a", maxName+45)
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{
		serviceARI(1): {Name: long[:maxName]},
		serviceARI(2): {Name: "Payments"},
	}}
	// PSVC2 was linked as "Payments" and renamed since. PSVC3 has that name now.
	earlier := linked{serviceRef("PSVC2"): serviceARI(2)}
	sources := []sourceService{active("PSVC1", long), active("PSVC2", "Payments v2"), active("PSVC3", "Payments")}

	p := planOf(t, Step{}, sources, tg, earlier)
	if got, want := keys(p), []string{"services/PSVC1 manual", "services/PSVC2 map", "services/PSVC3 manual"}; !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	if got := raised(p, "services/PSVC1"); !slices.Equal(got, []string{"blocker cut_name_in_use"}) {
		t.Errorf("a name that matches only when cut: %v", got)
	}
	if got := raised(p, "services/PSVC3"); !slices.Equal(got, []string{"blocker service_linked_elsewhere"}) {
		t.Errorf("a name whose JSM service stands for another: %v", got)
	}
	if text := textOf(t, p, "services/PSVC3", "service_linked_elsewhere"); !strings.Contains(text, `"PSVC2"`) || !strings.Contains(text, createFlag) {
		t.Errorf("the blocker does not name the other service and the way on: %s", text)
	}
	// A service this tool created under a cut name is such a service in
	// another workspace, and renaming is the one way to link it.
	if text := textOf(t, p, "services/PSVC1", "cut_name_in_use"); !strings.Contains(text, "shorten the name in PagerDuty to that service's name") ||
		!strings.Contains(text, createFlag) || !strings.Contains(text, deferFlag) || !strings.Contains(text, excludeFlag) {
		t.Errorf("the blocker does not name the ways on: %s", text)
	}
	if it := item(t, p, "services/PSVC2"); it.JSM == nil || it.JSM.ID != serviceARI(2) || len(raised(p, it.Key)) != 0 {
		t.Errorf("the service the link was made for: %+v, %v", it.JSM, raised(p, it.Key))
	}

	// A service the operator names to create is not linked. Under a name the
	// site has, whole or cut to fit, it is not created either.
	create := Step{Choices: Choices{Create: map[string]bool{"PSVC1": true, "PSVC3": true}}}
	p = planOf(t, create, sources, tg, earlier)
	for _, key := range []string{"services/PSVC1", "services/PSVC3"} {
		if it := item(t, p, key); it.Action != review.Manual || !slices.Equal(raised(p, key), []string{"blocker create_name_in_use"}) {
			t.Errorf("%s with %s: %s with %v", key, createFlag, it.Action, raised(p, key))
		}
	}

	// A service that stands for no other is linked, beside one that does.
	tg.services[serviceARI(3)] = target{Name: "payments"}
	p = planOf(t, Step{}, sources, tg, earlier)
	if it := item(t, p, "services/PSVC3"); it.Action != review.Map || it.JSM.ID != serviceARI(3) {
		t.Errorf("a second JSM service of the name: %s to %+v", it.Action, it.JSM)
	}
}

// The JSM service an earlier run linked stays that PagerDuty service's,
// whatever became of the service since. Left out or gone from PagerDuty, it
// can come back, and the JSM service would then stand for two.
func TestAJSMServiceStaysWithThePagerDutyServiceARunLinkedItTo(t *testing.T) {
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{serviceARI(2): {Name: "Payments"}}}
	earlier := linked{serviceRef("PSVC2"): serviceARI(2)}
	only := map[string]bool{"PSVC2": true}
	// PSVC2 was linked as "Payments". PSVC3 has that name now.
	renamed := func(change func(*sourceService)) []sourceService {
		svc := active("PSVC2", "Payments v2")
		change(&svc)
		return []sourceService{svc, active("PSVC3", "Payments")}
	}
	const now = `linked it to PagerDuty service "PSVC2", which is named "Payments v2" now, and`
	for _, tc := range []struct {
		name    string
		step    Step
		sources []sourceService
		want    string
	}{
		{"renamed", Step{}, renamed(func(*sourceService) {}), now},
		{"excluded", Step{Choices: Choices{Exclude: only}}, renamed(func(*sourceService) {}), now},
		{"deferred", Step{Choices: Choices{Defer: only}}, renamed(func(*sourceService) {}), now},
		{"disabled", Step{}, renamed(func(svc *sourceService) { svc.Status = "disabled" }), now},
		{"of a name that is withheld", Step{}, renamed(func(svc *sourceService) { svc.Name, svc.NameWithheld = "", true }),
			`linked it to PagerDuty service "PSVC2", and`},
		{"gone from PagerDuty", Step{}, []sourceService{active("PSVC3", "Payments")},
			`linked it to PagerDuty service "PSVC2", which PagerDuty no longer lists, and`},
	} {
		p := planOf(t, tc.step, tc.sources, tg, earlier)
		if it := item(t, p, "services/PSVC3"); it.Action != review.Manual || !slices.Equal(raised(p, it.Key), []string{"blocker service_linked_elsewhere"}) {
			t.Errorf("beside a service that is %s: %s with %v", tc.name, it.Action, raised(p, it.Key))
			continue
		}
		if text := textOf(t, p, "services/PSVC3", "service_linked_elsewhere"); !strings.Contains(text, tc.want) {
			t.Errorf("beside a service that is %s, the blocker lacks %q: %s", tc.name, tc.want, text)
		}
	}

	// A read can hold a name that the workspace would not store now: one made
	// by a build that withheld less. The blocker then names the service by
	// its ID alone. A failure does not print the text, which would hold what
	// no test output may.
	p := planOf(t, Step{}, renamed(func(svc *sourceService) { svc.Name = "Call (415) 555-0142" }), tg, earlier)
	if text := textOf(t, p, "services/PSVC3", "service_linked_elsewhere"); strings.Contains(text, "555") ||
		!strings.Contains(text, `linked it to PagerDuty service "PSVC2", and`) {
		t.Error("the blocker names the other service by a name the workspace would not store")
	}
}

// The links of earlier runs come in no order. Of two to one JSM service the
// plan names the same one every time, or the same state would make a new
// plan version at every plan.
func TestTwoLinksToOneJSMServiceGiveTheSamePlanEveryTime(t *testing.T) {
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{serviceARI(2): {Name: "Payments"}}}
	earlier := linked{serviceRef("PSVC2"): serviceARI(2), serviceRef("PSVC1"): serviceARI(2), serviceRef("PSVC4"): serviceARI(2)}
	sources := []sourceService{active("PSVC3", "Payments")}
	first := textOf(t, planOf(t, Step{}, sources, tg, earlier), "services/PSVC3", "service_linked_elsewhere")
	if !strings.Contains(first, `PagerDuty service "PSVC1"`) {
		t.Errorf("the blocker does not name the first of the services: %s", first)
	}
	for range 20 {
		if text := textOf(t, planOf(t, Step{}, sources, tg, earlier), "services/PSVC3", "service_linked_elsewhere"); text != first {
			t.Fatalf("the same links gave two texts:\n%s\n%s", first, text)
		}
	}
}

// A name that is cut to fit is the name of a create only: it takes nothing
// from a service that has the name whole.
func TestANameCutToFitGivesWayToTheServiceThatHasItWhole(t *testing.T) {
	whole := strings.Repeat("a", maxName)
	long := whole + " and more"
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{serviceARI(1): {Name: whole}}}
	sources := []sourceService{active("PSVC1", long), active("PSVC2", whole)}

	// However the operator would have the long one planned, the other is
	// the service of that name.
	for _, tc := range []struct {
		name string
		step Step
	}{
		{"as it is", Step{}},
		{"with " + createFlag, Step{Choices: Choices{Create: map[string]bool{"PSVC1": true}}}},
	} {
		p := planOf(t, tc.step, sources, tg, linked{})
		if got, want := keys(p), []string{"services/PSVC1 manual", "services/PSVC2 map"}; !slices.Equal(got, want) {
			t.Errorf("%s: planned %v, want %v", tc.name, got, want)
			continue
		}
		if got := raised(p, "services/PSVC1"); !slices.Equal(got, []string{"manual_task cut_name_not_unique"}) {
			t.Errorf("%s: the service whose name is cut: %v", tc.name, got)
			continue
		}
		if got := raised(p, "services/PSVC2"); !slices.Equal(got, []string{"warning matched_by_name"}) {
			t.Errorf("%s: the service that has the name whole: %v", tc.name, got)
		}
		text := textOf(t, p, "services/PSVC1", "cut_name_not_unique")
		for _, want := range []string{"PSVC1, PSVC2", "Shorten the name in PagerDuty", deferFlag, excludeFlag} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: the task lacks %q: %s", tc.name, want, text)
			}
		}
		// Creating it under the cut name is what the other's name forbids,
		// so the one create the task offers is under a name of its own.
		if strings.Count(text, createFlag) != 1 || !strings.Contains(text, createFlag+" PSVC1=NAME") {
			t.Errorf("%s: the task offers %s otherwise than with a name: %s", tc.name, createFlag, text)
		}
	}

	// The other service can be one an earlier run linked, which gets no name
	// from this plan. So the task says what the names are, and not what a
	// service would get.
	ledger := targets{opsTeams: site.opsTeams, services: map[string]target{serviceARI(2): {Name: "Ledger"}}}
	p := planOf(t, Step{}, sources, ledger, linked{serviceRef("PSVC2"): serviceARI(2)})
	if got, want := keys(p), []string{"services/PSVC1 manual", "services/PSVC2 map"}; !slices.Equal(got, want) ||
		!slices.Equal(raised(p, "services/PSVC1"), []string{"manual_task cut_name_not_unique"}) {
		t.Errorf("beside a service that is linked: planned %v with %v, want %v", got, raised(p, "services/PSVC1"), want)
	} else if text := textOf(t, p, "services/PSVC1", "cut_name_not_unique"); !strings.Contains(text, "whole or cut to fit, the names of PagerDuty services PSVC1, PSVC2 are the same") {
		t.Errorf("beside a service that is linked: %s", text)
	}

	// On a site without the name, the one that has it whole is created.
	p = planOf(t, Step{}, sources, site, linked{})
	if got, want := keys(p), []string{"services/PSVC1 manual", "services/PSVC2 create"}; !slices.Equal(got, want) ||
		string(item(t, p, "services/PSVC2").Payload) != fmt.Sprintf(`{"name":%q}`, whole) {
		t.Errorf("on a site without the name: %v, want %v", got, want)
	}
	// With that one left out, the cut name is free for the create.
	p = planOf(t, Step{Choices: Choices{Defer: map[string]bool{"PSVC2": true}}}, sources, site, linked{})
	if got, want := keys(p), []string{"services/PSVC1 create", "services/PSVC2 skip"}; !slices.Equal(got, want) ||
		!slices.Equal(raised(p, "services/PSVC1"), []string{"information name_truncated"}) {
		t.Errorf("with the other left out: %v with %v, want %v", got, raised(p, "services/PSVC1"), want)
	}

	// A cut can end in a space, which is no part of the name. The site's
	// services are read without the spaces around their names, so the
	// service a create under the cut name leaves is found only by the name
	// without it.
	short := strings.Repeat("a", maxName-1)
	spaced := []sourceService{active("PSVC1", short+" and more")}
	tg = targets{opsTeams: site.opsTeams, services: map[string]target{serviceARI(1): {Name: short}}}
	p = planOf(t, Step{}, spaced, tg, linked{})
	if got := raised(p, "services/PSVC1"); !slices.Equal(got, []string{"blocker cut_name_in_use"}) {
		t.Errorf("a cut that ends in a space, beside a JSM service of the cut name: %v with %v", keys(p), got)
	}
	p = planOf(t, Step{}, append(spaced, active("PSVC2", short)), site, linked{})
	if got, want := keys(p), []string{"services/PSVC1 manual", "services/PSVC2 create"}; !slices.Equal(got, want) {
		t.Errorf("a cut that ends in a space, beside a PagerDuty service of the cut name: %v, want %v", got, want)
	}
	p = planOf(t, Step{}, spaced, site, linked{})
	if got, want := string(item(t, p, "services/PSVC1").Payload), fmt.Sprintf(`{"name":%q}`, short); got != want {
		t.Errorf("a cut that ends in a space: the create sends %s", got)
	}

	// A link by the whole name comes first: JSM may count the limit another
	// way, and then has a service of a name that this step would cut.
	astral := strings.Repeat("a", maxName-1) + "\U0001F600"
	tg = targets{opsTeams: site.opsTeams, services: map[string]target{serviceARI(1): {Name: astral}}}
	p = planOf(t, Step{}, []sourceService{active("PSVC1", astral), active("PSVC2", astral[:maxName-1])}, tg, linked{})
	if got, want := keys(p), []string{"services/PSVC1 map", "services/PSVC2 create"}; !slices.Equal(got, want) {
		t.Errorf("a long name a JSM service has whole: %v, want %v", got, want)
	}

	// Two names that are one name only when cut both give way, and not as
	// two services of one name.
	p = planOf(t, Step{}, []sourceService{active("PSVC1", long), active("PSVC3", whole+" or less")}, site, linked{})
	for _, key := range []string{"services/PSVC1", "services/PSVC3"} {
		if got := raised(p, key); !slices.Equal(got, []string{"manual_task cut_name_not_unique"}) || item(t, p, key).Action != review.Manual {
			t.Errorf("%s, one of two names with one cut form: %s with %v", key, item(t, p, key).Action, got)
		}
	}
	// Two services of one whole name have the same name, however long it is.
	p = planOf(t, Step{}, []sourceService{active("PSVC1", long), active("PSVC3", strings.ToUpper(long))}, site, linked{})
	for _, key := range []string{"services/PSVC1", "services/PSVC3"} {
		if got := raised(p, key); !slices.Equal(got, []string{"manual_task name_not_unique"}) {
			t.Errorf("%s, one of two services of one long name: %v", key, got)
		}
	}
}

// A service whose own link is to a JSM service the site no longer has is
// planned as one no run has linked. Its item says so, or nothing would say
// why a service that was migrated is asked about again.
func TestAServiceWhoseLinkedServiceIsGoneSaysSoWhateverThePlanMakesOfIt(t *testing.T) {
	long := strings.Repeat("a", maxName+45)
	// has is a site with services of these names.
	has := func(names ...string) targets {
		tg := targets{opsTeams: site.opsTeams, services: map[string]target{}}
		for i, name := range names {
			tg.services[serviceARI(i+1)] = target{Name: name}
		}
		return tg
	}
	gone := linked{serviceRef("PSVC1"): serviceARI(9)}
	one := func(name string) []sourceService { return []sourceService{active("PSVC1", name)} }
	withheld := one("")
	withheld[0].NameWithheld = true
	unknown := one("Search")
	unknown[0].Status = "paused"

	for _, tc := range []struct {
		name    string
		step    Step
		sources []sourceService
		site    targets
		links   links
		want    []string
	}{
		{"without a name", Step{}, one(""), has(), gone, []string{"manual_task name_missing", "information linked_service_gone"}},
		{"with a name that is withheld", Step{}, withheld, has(), gone, []string{"manual_task name_withheld", "information linked_service_gone"}},
		{"with the name of another PagerDuty service", Step{}, append(one("Search"), active("PSVC2", "SEARCH")), has(), gone,
			[]string{"manual_task name_not_unique", "information linked_service_gone"}},
		{"with the name of a JSM service", Step{}, one("Search"), has("Search"), gone, []string{"warning matched_by_name", "information linked_service_gone"}},
		{"with the name of two JSM services", Step{}, one("Search"), has("Search", "search"), gone,
			[]string{"blocker several_services_match", "information linked_service_gone"}},
		{"with the name of a JSM service that stands for another", Step{}, one("Search"), has("Search"),
			linked{serviceRef("PSVC1"): serviceARI(9), serviceRef("PSVC7"): serviceARI(1)},
			[]string{"blocker service_linked_elsewhere", "information linked_service_gone"}},
		{"with the cut name of another PagerDuty service", Step{}, append(one(long), active("PSVC2", long[:maxName])), has(), gone,
			[]string{"manual_task cut_name_not_unique", "information linked_service_gone"}},
		{"with the cut name of a JSM service", Step{}, one(long), has(long[:maxName]), gone, []string{"blocker cut_name_in_use", "information linked_service_gone"}},
		{"to create", Step{}, one("Search"), has(), gone, []string{"information linked_service_gone"}},
		// Where the plan does not look for the service on the site, it
		// cannot say that the site no longer has it.
		{"that is left out", Step{Choices: Choices{Defer: map[string]bool{"PSVC1": true}}}, one("Search"), has(), gone, nil},
		{"of a status this build does not know", Step{}, unknown, has(), gone, []string{"manual_task status_unknown"}},
		{"on a free site", Step{JSMPlan: "free"}, one("Search"), has(), gone, nil},
		{"with a JSM read that holds no services", Step{}, one("Search"), targets{notRead: true, whyNotRead: statedFree}, gone, nil},
	} {
		p := planOf(t, tc.step, tc.sources, tc.site, tc.links)
		if got := raised(p, "services/PSVC1"); !slices.Equal(got, tc.want) {
			t.Errorf("a service %s: %v, want %v", tc.name, got, tc.want)
			continue
		}
		if !slices.Contains(tc.want, "information linked_service_gone") {
			continue
		}
		// Only a create plans the service again.
		text := textOf(t, p, "services/PSVC1", "linked_service_gone")
		if created := item(t, p, "services/PSVC1").Action == review.Create; !strings.Contains(text, "a JSM service that the site no longer has") ||
			strings.Contains(text, "planned again") != created {
			t.Errorf("a service %s: %s", tc.name, text)
		}
	}
}

// A JSM read that holds none of the site's services says nothing about which
// of the PagerDuty services the site has. Planned from, it would have them
// all created.
func TestAJSMReadThatHoldsNoneOfTheSitesServicesIsNotPlannedFrom(t *testing.T) {
	off := active("PSVC2", "Batch")
	off.Status = "disabled"
	sources := []sourceService{active("PSVC1", "Checkout API", payments), off, active("PSVC3", "Search"), active("PSVC4", "Reports")}
	earlier := linked{teamRef("PT1"): "team-1", serviceRef("PSVC3"): serviceARI(3)}
	unread := func(why string) targets {
		return targets{services: map[string]target{}, opsTeams: map[string]string{}, notRead: true, whyNotRead: why}
	}
	excluded := func(ids ...string) Choices {
		c := Choices{Exclude: map[string]bool{}}
		for _, id := range ids {
			c.Exclude[id] = true
		}
		return c
	}

	// The read was made while the site's plan was stated as free.
	p := planOf(t, Step{JSMPlan: "standard", Choices: excluded("PSVC4")}, sources, unread(statedFree), earlier)
	if got, want := keys(p), []string{"services/PSVC1 manual", "services/PSVC2 skip", "services/PSVC3 manual", "services/PSVC4 skip"}; !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	// One blocker for the step, and nothing on the items.
	if got := raised(p, ""); !slices.Equal(got, []string{"blocker services_not_read", "warning skipped_by_status", "information related_data_not_migrated"}) ||
		len(p.Messages) != 3 {
		t.Errorf("messages: %v", p.Messages)
	}
	if s := item(t, p, "services/PSVC1").Summary; !strings.Contains(s, "is not planned: the JSM read holds none of the site's services") {
		t.Errorf("the summary: %s", s)
	}
	text := textOf(t, p, "", "services_not_read")
	for _, want := range []string{"stated as JSM Free", `The site's plan is stated as "standard" now`, "with --only jsm, or without --only"} {
		if !strings.Contains(text, want) {
			t.Errorf("the blocker lacks %q: %s", want, text)
		}
	}
	// Stating the plan as free is no way out of a read that was made so.
	if strings.Contains(text, jsmPlanFlag) {
		t.Errorf("the blocker names %s: %s", jsmPlanFlag, text)
	}
	p = planOf(t, Step{}, sources, unread(statedFree), earlier)
	if text := textOf(t, p, "", "services_not_read"); !strings.Contains(text, "No plan is stated for the site now") {
		t.Errorf("without a stated plan: %s", text)
	}

	// The site itself answered that its plan has no services. Read again,
	// it answers the same, so the blocker names the way out of that too.
	p = planOf(t, Step{JSMPlan: "premium"}, sources, unread(notInPlan), earlier)
	text = textOf(t, p, "", "services_not_read")
	for _, want := range []string{"the site answered that its plan does not include what this step reads", `The site's plan is stated as "premium" now`,
		"If the site has services by now, run plan again with --only jsm, or without --only", "If it has none, state its plan as free with --jsm-plan free"} {
		if !strings.Contains(text, want) {
			t.Errorf("the blocker of a read the site refused lacks %q: %s", want, text)
		}
	}
	// A site that answers so after the first page of its services leaves a
	// read that holds some of them and the mark. Nothing is planned from that
	// read either: a service it lacks is not one the site lacks.
	partial := unread(notInPlan)
	partial.services[serviceARI(3)] = target{Name: "Search"}
	p = planOf(t, Step{JSMPlan: "premium"}, sources, partial, earlier)
	if got, want := keys(p), []string{"services/PSVC1 manual", "services/PSVC2 skip", "services/PSVC3 manual", "services/PSVC4 manual"}; !slices.Equal(got, want) {
		t.Errorf("from a read that holds some of the services and the mark: %v, want %v", got, want)
	}

	// A plan that plans none of the services from the read has nothing to block.
	p = planOf(t, Step{JSMPlan: "standard", Choices: excluded("PSVC1", "PSVC3", "PSVC4")}, sources, unread(statedFree), earlier)
	if got := raised(p, ""); !slices.Equal(got, []string{"warning skipped_by_status", "information related_data_not_migrated"}) {
		t.Errorf("with every service left out: %v", got)
	}
	if p := planOf(t, Step{JSMPlan: "standard"}, nil, unread(statedFree), earlier); len(p.Messages) != 0 {
		t.Errorf("without a PagerDuty service: %v", p.Messages)
	}
	// On a site that is still stated as free, the read is the one to plan from.
	p = planOf(t, Step{JSMPlan: "free"}, sources, unread(statedFree), earlier)
	if got := raised(p, ""); !slices.Equal(got, []string{"warning skipped_by_status", "information free_plan", "information related_data_not_migrated"}) {
		t.Errorf("on a site still stated as free: %v", got)
	}
}

func TestChoicesAreReadStrictlyAndReportedWhenTheyMatchNothing(t *testing.T) {
	got, err := ParseChoices(" PSVC1=PT1, PSVC2 = PT2 ,PSVC1=PT1,", "PSVC3,, PSVC4", "PSVC5", "PSVC6")
	want := Choices{
		Owners:  map[string]string{"PSVC1": "PT1", "PSVC2": "PT2"},
		Exclude: map[string]bool{"PSVC3": true, "PSVC4": true}, Defer: map[string]bool{"PSVC5": true}, Create: map[string]bool{"PSVC6": true},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if empty, err := ParseChoices("", "", "", ""); err != nil || len(empty.services()) != 0 {
		t.Errorf("no choices: %+v, %v", empty, err)
	}
	for _, tc := range []struct{ owners, exclude, deferred, create, want string }{
		{"PSVC1", "", "", "", "want SERVICE=TEAM"},
		{"PSVC1=", "", "", "", "want SERVICE=TEAM"},
		{"PSVC1=PT1,PSVC1=PT2", "", "", "", "two owners"},
		{"", "PSVC1", "PSVC1", "", "in both --exclude-services and --defer-services"},
		{"", "", "PSVC1", "PSVC1", "in both --defer-services and --create-services"},
		{"", "PS VC1", "", "", "is not a PagerDuty service ID"},
	} {
		if _, err := ParseChoices(tc.owners, tc.exclude, tc.deferred, tc.create); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}

	p := planOf(t, Step{Choices: Choices{Owners: map[string]string{"PSVC8": "PT1"}, Exclude: map[string]bool{"PSVC9": true, "PSVC1": true}}},
		[]sourceService{active("PSVC1", "Search")}, site, teams)
	if text := textOf(t, p, "", "choice_unmatched"); !strings.HasSuffix(text, `: "PSVC8", "PSVC9".`) ||
		!slices.Contains(raised(p, ""), "warning choice_unmatched") {
		t.Errorf("choices that match nothing: %s", text)
	}
	// Without any PagerDuty service, a choice is still a mistake to report.
	p = planOf(t, Step{Choices: Choices{Defer: map[string]bool{"PSVC9": true}}}, nil, site, teams)
	if got := raised(p, ""); !slices.Equal(got, []string{"warning choice_unmatched"}) {
		t.Errorf("no services: %v", got)
	}
	if p := planOf(t, Step{}, nil, site, teams); len(p.Items) != 0 || len(p.Messages) != 0 {
		t.Errorf("no services and no choices: %+v", p)
	}
}

func TestNamesAreComparedWithoutCaseAndCutBetweenCharacters(t *testing.T) {
	for _, pair := range [][2]string{{"Search", "SEARCH"}, {"straße", "STRAßE"}, {"Ωmega", "ωMEGA"}, {"K2", "K2"}, {"", ""}} {
		if !strings.EqualFold(pair[0], pair[1]) || fold(pair[0]) != fold(pair[1]) {
			t.Errorf("%q and %q should be the same name", pair[0], pair[1])
		}
	}
	for _, pair := range [][2]string{{"Search", "Search "}, {"straße", "strasse"}, {"a", "b"}} {
		if strings.EqualFold(pair[0], pair[1]) || fold(pair[0]) == fold(pair[1]) {
			t.Errorf("%q and %q should be two names", pair[0], pair[1])
		}
	}
	for _, tc := range []struct {
		name string
		want string
		cut  bool
	}{
		{"Search", "Search", false},
		{strings.Repeat("a", maxName), strings.Repeat("a", maxName), false},
		{strings.Repeat("a", maxName+1), strings.Repeat("a", maxName), true},
		// A character outside the basic plane counts twice where the limit
		// is counted in UTF-16, so it goes when only one unit is left.
		{strings.Repeat("a", maxName-1) + "😀", strings.Repeat("a", maxName-1), true},
		{strings.Repeat("a", maxName-2) + "😀", strings.Repeat("a", maxName-2) + "😀", false},
		// A cut ends before the spaces it would end in, whichever they are.
		{strings.Repeat("a", maxName-1) + " and more", strings.Repeat("a", maxName-1), true},
		{strings.Repeat("a", maxName-3) + " \t\u00a0and more", strings.Repeat("a", maxName-3), true},
	} {
		if got, cut := fit(tc.name); got != tc.want || cut != tc.cut {
			t.Errorf("fit(%d characters) = %d characters, cut %v", len([]rune(tc.name)), len([]rune(got)), cut)
		}
	}
}

func TestPlanReadsBothSnapshotsAndLinksGiveTheSameOwners(t *testing.T) {
	f := newFakes(t)
	high := map[string]any{"type": "constant", "urgency": "high"}
	f.pd.List("/services", "services", []any{
		map[string]any{"id": "PSVC1", "name": "Checkout API", "status": "active", "incident_urgency_rule": high,
			"teams": []any{map[string]string{"id": "PT1", "summary": "Payments"}}, "escalation_policy": map[string]string{"id": "PEP1"}},
		map[string]any{"id": "PSVC2", "name": "Search", "status": "active", "incident_urgency_rule": high,
			"teams":             []any{map[string]string{"id": "PT1", "summary": "Payments"}, map[string]string{"id": "PT2", "summary": "Platform"}},
			"escalation_policy": map[string]string{"id": "PEP1"}},
		map[string]any{"id": "PSVC3", "name": "Batch", "status": "disabled", "incident_urgency_rule": high, "escalation_policy": map[string]string{"id": "PEP2"}},
		map[string]any{"id": "PSVC4", "name": "Reports", "status": "active", "incident_urgency_rule": high},
	})
	f.serve([]any{siteTeam(1, "team-1")}, []any{siteService(1, "Reports", nil)})
	f.step.Choices = Choices{Owners: map[string]string{"PSVC2": "PT2"}}

	st := testkit.NewStore(t)
	source, target := f.read(t, st, review.PagerDuty), f.read(t, st, review.JSM)
	if !source.Complete() || !target.Complete() {
		t.Fatal(source.Problems(), target.Problems())
	}
	// No team is migrated in this workspace, so the services that have one wait.
	p, err := f.step.Plan(t.Context(), run.PlanInput{PagerDuty: source, JSM: target})
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(p); !slices.Equal(got, []string{"services/PSVC1 skip", "services/PSVC2 skip", "services/PSVC3 skip", "services/PSVC4 map"}) {
		t.Errorf("planned %v", got)
	}
	if got := raised(p, "services/PSVC2"); !slices.Equal(got, []string{"manual_task owner_team_not_migrated"}) ||
		!strings.Contains(textOf(t, p, "services/PSVC2", "owner_team_not_migrated"), `team "Platform" (PT2)`) {
		t.Errorf("the service with a chosen owner: %v", got)
	}
	if n := len(messagesOfClass(p, messages.Blocker)); n != 0 {
		t.Errorf("%d blockers", n)
	}

	links, err := f.step.Links(t.Context(), source)
	want := []Link{
		{Service: "PSVC1", Policy: "PEP1", OwnerTeam: "PT1"},
		{Service: "PSVC2", Policy: "PEP1", OwnerTeam: "PT2"},
		{Service: "PSVC3", Policy: "PEP2", LeftOut: true},
		{Service: "PSVC4"},
	}
	if err != nil || !reflect.DeepEqual(links, want) {
		t.Errorf("links %+v, %v", links, err)
	}
	// Until the operator chooses, a service with several teams has no owner.
	f.step.Choices = Choices{}
	if links, err = f.step.Links(t.Context(), source); err != nil || links[1].OwnerTeam != "" {
		t.Errorf("without the choice: %+v, %v", links, err)
	}
}

// The spaces around a JSM service's name are no part of it: read with them,
// the service would not be the one of its name, and the plan would create a
// second. The same holds for a name that is cut to fit and ends in a space
// where it is cut.
func TestAJSMServiceIsFoundByItsNameWithoutTheSpacesAroundIt(t *testing.T) {
	f := newFakes(t)
	short := strings.Repeat("a", maxName-1)
	f.pd.List("/services", "services", []any{
		map[string]any{"id": "PSVC1", "name": "Search", "status": "active", "incident_urgency_rule": high},
		map[string]any{"id": "PSVC2", "name": short + " and more", "status": "active", "incident_urgency_rule": high},
	})
	// The third has the name of PSVC2 as far as a JSM name goes, which ends
	// in the space the name has there.
	f.serve(nil, []any{siteService(1, "  Search \t", nil), siteService(2, "   ", nil), siteService(3, short+" ", nil)})

	st := testkit.NewStore(t)
	pagerDuty, jsm := f.read(t, st, review.PagerDuty), f.read(t, st, review.JSM)
	if !pagerDuty.Complete() || !jsm.Complete() {
		t.Fatal(pagerDuty.Problems(), jsm.Problems())
	}
	got, err := readTargets(t.Context(), jsm)
	if err != nil || !reflect.DeepEqual(got.services, map[string]target{serviceARI(1): {Name: "Search"}, serviceARI(2): {}, serviceARI(3): {Name: short}}) {
		t.Fatalf("read %+v, %v", got.services, err)
	}
	p, err := f.step.Plan(t.Context(), run.PlanInput{PagerDuty: pagerDuty, JSM: jsm})
	if err != nil {
		t.Fatal(err)
	}
	if it := item(t, p, "services/PSVC1"); it.Action != review.Map || it.JSM == nil || it.JSM.ID != serviceARI(1) ||
		!slices.Equal(raised(p, it.Key), []string{"warning matched_by_name"}) {
		t.Errorf("planned %v with %v", keys(p), raised(p, "services/PSVC1"))
	}
	// Created again, the site would have two services of the cut name.
	if it := item(t, p, "services/PSVC2"); it.Action != review.Manual || !slices.Equal(raised(p, it.Key), []string{"blocker cut_name_in_use"}) {
		t.Errorf("the service whose cut name the site has: %v with %v", keys(p), raised(p, "services/PSVC2"))
	}
}

func messagesOfClass(p run.Planned, class messages.Class) []messages.Message {
	var out []messages.Message
	for _, m := range p.Messages {
		if m.Class == class {
			out = append(out, m)
		}
	}
	return out
}

// linkedSince are links that a run wrote after the JSM read with this ID,
// to objects the run created when called is set.
type linkedSince struct {
	linked
	read   int64
	called bool
}

func (l linkedSince) All() iter.Seq[run.Mapping] {
	return func(yield func(run.Mapping) bool) {
		for m := range l.all(l.called) {
			m.NewerThanJSMRead = l.read
			if !yield(m) {
				return
			}
		}
	}
}

// The run that links a team turns Operations on for it too. A JSM read from
// before that run lists no Operations for the team, which says nothing about
// the site, so the plan asks for a new read and not for Operations.
func TestAReadOlderThanTheTeamsLinkDoesNotSayTheTeamLacksOperations(t *testing.T) {
	sources := []sourceService{active("PSVC1", "Search", platform)}
	old := site
	old.read = 4
	p := planOf(t, Step{}, sources, old, linkedSince{linked: teams, read: 4})
	if got := raised(p, "services/PSVC1"); !slices.Equal(got, []string{"manual_task owner_team_read_older_than_link"}) {
		t.Fatalf("a read from before the link: %v", got)
	}
	text := textOf(t, p, "services/PSVC1", "owner_team_read_older_than_link")
	if !strings.Contains(text, "Run plan again without --only, or with --only jsm") || strings.Contains(text, "turns Operations on") {
		t.Errorf("the task: %s", text)
	}
	if it := item(t, p, "services/PSVC1"); it.Action != review.Skip || !strings.Contains(it.Summary, "the JSM read is older than the run that linked its owner team") {
		t.Errorf("item: %+v", it)
	}
	// A read made since is the site's word.
	newer := site
	newer.read = 5
	p = planOf(t, Step{}, sources, newer, linkedSince{linked: teams, read: 4})
	if got := raised(p, "services/PSVC1"); !slices.Equal(got, []string{"manual_task owner_team_without_operations"}) {
		t.Errorf("a read made after the link: %v", got)
	}

	// The same holds for the owner of a service that an earlier run created
	// and that the read holds without one.
	created := linked{teamRef("PT2"): "team-2", serviceRef("PSVC1"): serviceARI(1)}
	for read, want := range map[int64]string{
		4: "which an earlier run linked after the JSM read this plan uses was made",
		5: "the JSM read lists no Operations for that team",
	} {
		tg := targets{read: read, opsTeams: site.opsTeams, services: map[string]target{serviceARI(1): {Name: "Search"}}}
		p = planOf(t, Step{}, sources, tg, linkedSince{linked: created, read: 4, called: true})
		if text := textOf(t, p, "services/PSVC1", "owner_outstanding"); !strings.Contains(text, want) {
			t.Errorf("read %d: the task lacks %q: %s", read, want, text)
		}
	}
}
