package services

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// A number of the range North America keeps for fiction, in national format,
// which only the step's own screen knows for a phone number: with a space,
// so that it cannot be an ID, with hyphens alone, so that it can, and as a
// run of digits, which is a number only after a word that says so.
const (
	fictionalNumber = "(415) 555-0142"
	hyphenedNumber  = "415-555-0142"
	numberDigits    = "4155550142"
)

// An entry of --create-services is a service's ID, or the ID and the name
// the service is created under.
func TestAnEntryOfCreateServicesCanGiveTheServiceAName(t *testing.T) {
	whole := strings.Repeat("n", maxName)
	got, err := ParseChoices("", "", "", " PSVC1 , PSVC2 = Reports EU ,PSVC3=a=b,PSVC2=Reports EU,PSVC1,, PSVC4="+whole)
	want := Choices{
		Owners: map[string]string{}, Exclude: map[string]bool{}, Defer: map[string]bool{},
		Create:   map[string]bool{"PSVC1": true, "PSVC2": true, "PSVC3": true, "PSVC4": true},
		CreateAs: map[string]string{"PSVC2": "Reports EU", "PSVC3": "a=b", "PSVC4": whole},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	// What is inside a name is kept as it was typed, a run of spaces too,
	// whatever stands around the entry. A plan that repeats another is
	// handed the setting as that plan was given it, and must read the same
	// names from it.
	if c, err := ParseChoices("", "", "", " PSVC2 = Reports  EU ,, PSVC3=Ledger East "); err != nil || c.CreateAs["PSVC2"] != "Reports  EU" || c.CreateAs["PSVC3"] != "Ledger East" {
		t.Errorf("names with spaces inside and around them: %+v, %v", c, err)
	}
	// A list without a name is what it was before entries could have one.
	if got, err := ParseChoices("", "", "", "PSVC1"); err != nil || got.CreateAs != nil {
		t.Errorf("a list without a name: %+v, %v", got, err)
	}

	for _, tc := range []struct {
		name, create, want string
		// never is what the error must not repeat.
		never string
	}{
		{"an empty name", "PSVC1=", `gives service "PSVC1" an empty name`, ""},
		{"a name of spaces", "PSVC1=   ", `gives service "PSVC1" an empty name`, ""},
		{"a name that is too long", "PSVC1=" + whole + "n", `gives service "PSVC1" a name that is longer than the 255 characters`, "nnnn"},
		{"two names for one service", "PSVC1=Reports EU,PSVC1=Reports US", `lists service "PSVC1" twice`, "Reports"},
		{"a service with and without a name", "PSVC1,PSVC1=Reports EU", `lists service "PSVC1" twice`, "Reports"},
		{"a service without and with a name", "PSVC1=Reports EU,PSVC1", `lists service "PSVC1" twice`, "Reports"},
		{"a name with a comma", "PSVC1=Reports, EU West", `a name without a comma, which separates the entries, not "EU West" as the ID`, ""},
		{"no ID", "=Reports", `not "" as the ID`, "Reports"},
		{"an ID with a space", "PS VC1=Reports", `not "PS VC1" as the ID`, "Reports"},
		{"a name with a phone number", "PSVC1=Hotline " + fictionalNumber, `gives service "PSVC1" a name that looks like it holds a phone number or a credential`, "555"},
		{"a name with a credential", "PSVC1=Hook https://user:hunter2hunter2@hooks.example.com/in", `gives service "PSVC1" a name that looks like it holds a phone number or a credential`, "hunter2"},
		{"a long name with a phone number", "PSVC1=" + whole + " " + fictionalNumber, `looks like it holds a phone number or a credential`, "555"},
		{"a phone number after a comma", "PSVC1=Hotline, " + fictionalNumber, "not " + withheldEntry + " as the ID", "555"},
		// What follows a comma can pass for an ID, and the plan would repeat
		// an ID that is no service's.
		{"a phone number after a comma that can be an ID", "PSVC1=Hotline, " + hyphenedNumber, "not " + withheldEntry + " as the ID", "555"},
		{"a phone number that can be an ID, alone", hyphenedNumber, "not " + withheldEntry + " as the ID", "555"},
		{"digits after a comma that are a phone number with the name", "PSVC1=Hotline, " + numberDigits + ",PSVC2", `holds, after the name of service "PSVC1", an entry that is not repeated here`, "555"},
		{"the same digits before what is no ID", "PSVC1=Hotline, " + numberDigits + " EU", `holds, after the name of service "PSVC1", an entry that is not repeated here`, "555"},
		// An entry that is refused for itself is not read with what follows.
		{"a name with a phone number before an ID", "PSVC1=Hotline " + fictionalNumber + ",PSVC2", `gives service "PSVC1" a name that looks like it holds a phone number or a credential`, "555"},
		{"a name for what is no ID, before digits", "PS VC1=Hotline, " + numberDigits, `not "PS VC1" as the ID`, "555"},
	} {
		c, err := ParseChoices("", "", "", tc.create)
		// Where the setting holds what no test output may, a failure prints
		// neither the choices nor the error.
		switch {
		case err != nil && strings.Contains(err.Error(), createFlag) && strings.Contains(err.Error(), tc.want):
		case tc.never == "":
			t.Errorf("%s: %+v, %v", tc.name, c, err)
			continue
		default:
			t.Errorf("%s: the setting was read, or refused with another error", tc.name)
			continue
		}
		if tc.never != "" && strings.Contains(err.Error(), tc.never) {
			t.Errorf("%s: the error repeats what it refuses", tc.name)
		}
		// Each of these settings has one mistake, which is said once.
		if strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: the setting is refused more than once", tc.name)
		}
		if len(c.CreateAs["PSVC1"]) > maxName || !isStorable(c.CreateAs["PSVC1"]) {
			t.Errorf("%s: the choices keep a name that cannot be used", tc.name)
		}
		for id := range c.Create {
			if !isStorable(id) {
				t.Errorf("%s: the choices keep an ID that no plan may hold", tc.name)
			}
		}
	}
	// The entries after a name are read with it only to screen them: what
	// holds nothing of the kind is read as before, digits included.
	if c, err := ParseChoices("", "", "", "PSVC1=Tier, 12345678,PSVC2,PSVC3=Hotline,PSVC4"); err != nil || len(c.Create) != 5 || len(c.CreateAs) != 2 {
		t.Errorf("IDs after names: %+v, %v", c, err)
	}
	// A name can be typed into a list that takes none. It is refused there
	// as what is no ID, and not repeated where it looks like it holds a
	// phone number. What does not look so is repeated, as it was.
	for list, read := range map[string]func(string) error{
		ownersFlag:  func(v string) error { _, err := ParseChoices(v, "", "", ""); return err },
		excludeFlag: func(v string) error { _, err := ParseChoices("", v, "", ""); return err },
		deferFlag:   func(v string) error { _, err := ParseChoices("", "", v, ""); return err },
	} {
		if err := read("PSVC1=Hotline " + fictionalNumber); err == nil || !strings.Contains(err.Error(), list) || !strings.Contains(err.Error(), withheldEntry) || strings.Contains(err.Error(), "555") {
			t.Errorf("%s: a name with a phone number is read, or the error repeats it", list)
		}
		if err := read("PS VC1"); err == nil || !strings.Contains(err.Error(), `"PS VC1"`) {
			t.Errorf("%s: an entry that is no ID: %v", list, err)
		}
		// Written with hyphens and no space, a number passes for an ID,
		// alone and inside a name, and for the team of an owner pair. Kept,
		// the plan would repeat it as an ID that is no service's, or as a
		// team that is not the service's.
		for _, typed := range []string{hyphenedNumber, "PSVC1=" + hyphenedNumber, "PSVC1=Hotline-" + hyphenedNumber, hyphenedNumber + "=PT1"} {
			if err := read(typed); err == nil || !strings.Contains(err.Error(), list) || !strings.Contains(err.Error(), withheldEntry) || strings.Contains(err.Error(), "555") {
				t.Errorf("%s: a phone number that can be an ID is read, or the error repeats it", list)
			}
		}
	}
	// One side of an owner pair can be refused where the pair, read whole,
	// is not: a contact number in the form JSM writes one, which is one only
	// as a whole text when it is this short. The error repeats neither side.
	if _, err := ParseChoices("PSVC1=1-555014", "", "", ""); err == nil ||
		!strings.Contains(err.Error(), withheldEntry) || strings.Contains(err.Error(), "555014") {
		t.Error("an owner pair whose team is a contact number is read, or the error repeats it")
	}
	if _, err := ParseChoices("", "PSVC1", "", "PSVC1=Reports EU"); err == nil || !strings.Contains(err.Error(), "in both --exclude-services and --create-services") {
		t.Errorf("a service that is excluded and named: %v", err)
	}

	// What follows a comma inside a name passes for an ID where it looks
	// like one. The service then gets the name without it, and the plan says
	// where the ID that matches nothing can come from.
	c, err := ParseChoices("", "PSVC9", "", "PSVC1=Reports,EU")
	if err != nil || c.CreateAs["PSVC1"] != "Reports" || !c.Create["EU"] {
		t.Fatalf("a name with a comma before what looks like an ID: %+v, %v", c, err)
	}
	p := planOf(t, Step{Choices: c}, []sourceService{active("PSVC1", "Search")}, site, teams)
	if text := textOf(t, p, "", "choice_unmatched"); !strings.Contains(text, `: "EU", "PSVC9".`) ||
		!strings.Contains(text, "what follows a comma inside a NAME is read as an entry of its own") {
		t.Errorf("an ID that is the rest of a name: %s", text)
	}
	// A list that gives no name has no name to cut.
	p = planOf(t, Step{Choices: Choices{Create: map[string]bool{"EU": true}}}, []sourceService{active("PSVC1", "Search")}, site, teams)
	if text := textOf(t, p, "", "choice_unmatched"); !strings.HasSuffix(text, `: "EU".`) {
		t.Errorf("an ID that matches nothing in a list without names: %s", text)
	}
	// Only an entry of --create-services can be the rest of a name, so an ID
	// of another list that matches nothing gets no word about a comma.
	if c, err = ParseChoices("", "PSVC9", "", "PSVC1=Reports"); err != nil {
		t.Fatal(err)
	}
	p = planOf(t, Step{Choices: c}, []sourceService{active("PSVC1", "Search")}, site, teams)
	if text := textOf(t, p, "", "choice_unmatched"); !strings.HasSuffix(text, `: "PSVC9".`) {
		t.Errorf("an ID that matches nothing in another list, beside a name: %s", text)
	}
}

// The four messages that send the operator to --create-services name what
// works since the plan creates no service under a name the site has: a name
// of the service's own, with the service's ID filled in.
func TestTheMessagesThatOfferACreateAskForANameOfItsOwn(t *testing.T) {
	long := strings.Repeat("a", maxName+45)
	for code, tc := range map[string]struct {
		sources []sourceService
		site    targets
		links   links
	}{
		"matched_by_name":          {[]sourceService{active("PSVC3", "Reports")}, has("reports"), linked{}},
		"several_services_match":   {[]sourceService{active("PSVC3", "Reports")}, has("reports", "REPORTS"), linked{}},
		"service_linked_elsewhere": {[]sourceService{active("PSVC3", "Reports")}, has("reports"), linked{serviceRef("PSVC7"): serviceARI(1)}},
		"cut_name_in_use":          {[]sourceService{active("PSVC3", long)}, has(long[:maxName]), linked{}},
	} {
		p := planOf(t, Step{}, tc.sources, tc.site, tc.links)
		text := textOf(t, p, "services/PSVC3", code)
		if strings.Count(text, createFlag) != 1 || !strings.Contains(text, "a name the site does not have with --create-services PSVC3=NAME") {
			t.Errorf("%s does not ask for a name of the service's own: %s", code, text)
		}
		for _, old := range []string{"second service", "Create another"} {
			if strings.Contains(text, old) {
				t.Errorf("%s offers a second service of the name: %s", code, text)
			}
		}
		// What the message offers is what the plan then does.
		p = planOf(t, Step{Choices: named(map[string]string{"PSVC3": "Reports v2"})}, tc.sources, tc.site, tc.links)
		if it := item(t, p, "services/PSVC3"); it.Action != review.Create || string(it.Payload) != `{"name":"Reports v2","chosen":true}` {
			t.Errorf("after %s, with a name of its own: %s %s with %v", code, it.Action, it.Payload, raised(p, it.Key))
		}
	}
}

// has is a site with services of these names, of which the first is
// serviceARI(1).
func has(names ...string) targets {
	tg := targets{opsTeams: site.opsTeams, services: map[string]target{}}
	for i, name := range names {
		tg.services[serviceARI(i+1)] = target{Name: name}
	}
	return tg
}

// named are the choices that create these services, each under the name it
// is given here, or under its PagerDuty name where that is empty.
func named(names map[string]string) Choices {
	c := Choices{Create: map[string]bool{}, CreateAs: map[string]string{}}
	for id, name := range names {
		c.Create[id] = true
		if name != "" {
			c.CreateAs[id] = name
		}
	}
	return c
}

// Atlassian asks for a name that is unique in the site's schema, so the
// plan creates no service under a name the site has: not the PagerDuty name
// of a service the operator would have created, not that name cut to fit,
// and not a name the operator gave.
func TestNoServiceIsCreatedUnderANameTheSiteHas(t *testing.T) {
	long := strings.Repeat("a", maxName+45)
	one := func(name string) []sourceService { return []sourceService{active("PSVC4", name)} }
	const (
		rule     = "Atlassian asks for a name that is unique in the site's schema, so the plan creates no service under a name the site already has, whatever its case."
		own      = "Give the service a name of its own with --create-services PSVC4=NAME"
		another  = "Give the service another name with --create-services PSVC4=NAME"
		link     = "; take it out of --create-services to link the two"
		leaveOut = "; or move it from --create-services to --defer-services or --exclude-services to leave it out; then run plan again."
	)
	for _, tc := range []struct {
		name    string
		choices Choices
		sources []sourceService
		site    targets
		links   links
		// want are the parts of the blocker, in their order, and never what
		// it must not hold.
		want  []string
		never string
	}{
		{"its PagerDuty name, which one JSM service has", named(map[string]string{"PSVC4": ""}), one("Reports"), has("reports"), linked{},
			[]string{`The site already has a service named "reports", which is this service's name.`, rule, own + link + leaveOut}, ""},
		{"its PagerDuty name, which two JSM services have", named(map[string]string{"PSVC4": ""}), one("Reports"), has("reports", "REPORTS"), linked{},
			[]string{`The site already has a service named "reports", which is this service's name.`, rule, own + leaveOut}, "link the two"},
		{"its PagerDuty name, of a JSM service that stands for another", named(map[string]string{"PSVC4": ""}), one("Reports"), has("reports"),
			linked{serviceRef("PSVC7"): serviceARI(1)},
			[]string{`The site already has a service named "reports", which is this service's name.`, rule, own + leaveOut}, "link the two"},
		{"its PagerDuty name cut to fit", named(map[string]string{"PSVC4": ""}), one(long), has(long[:maxName]), linked{},
			[]string{"The name is longer than the 255 characters a JSM service's name can have, and cut to fit it is the name of a service the site already has.", rule, own + leaveOut}, "link the two"},
		{"a name the operator gave", named(map[string]string{"PSVC4": "billing"}), one("Reports"), has("reports", "Billing"), linked{},
			[]string{`The site already has a service named "Billing", which is the name --create-services gives this service.`, rule, another + leaveOut}, "link the two"},
		{"its PagerDuty name, given as its name", named(map[string]string{"PSVC4": "REPORTS"}), one("Reports"), has("reports"), linked{},
			[]string{`The site already has a service named "reports", which is the name --create-services gives this service.`, rule, another + link + leaveOut}, ""},
		{"a name the operator gave, when its linked service is gone", named(map[string]string{"PSVC4": "Billing"}), one("Reports"), has("Billing"),
			linked{serviceRef("PSVC4"): serviceARI(9)},
			[]string{`The site already has a service named "Billing"`, rule, another + leaveOut}, "link the two"},
	} {
		p := planOf(t, Step{Choices: tc.choices}, tc.sources, tc.site, tc.links)
		it := item(t, p, "services/PSVC4")
		if it.Action != review.Manual || it.JSM != nil || len(it.Payload) != 0 || !slices.Contains(raised(p, it.Key), "blocker create_name_in_use") {
			t.Errorf("a create under %s: %s with %v", tc.name, it.Action, raised(p, it.Key))
			continue
		}
		text, at := textOf(t, p, it.Key, "create_name_in_use"), 0
		for _, want := range tc.want {
			i := strings.Index(text[at:], want)
			if i < 0 {
				t.Errorf("a create under %s: the blocker lacks %q after %q:\n%s", tc.name, want, text[:at], text)
				break
			}
			at += i + len(want)
		}
		if tc.never != "" && strings.Contains(text, tc.never) {
			t.Errorf("a create under %s: the blocker offers %q:\n%s", tc.name, tc.never, text)
		}
		if !strings.Contains(it.Summary, "is not migrated: ") {
			t.Errorf("a create under %s: %s", tc.name, it.Summary)
		}
	}

	// Under a name the site does not have, the service is created beside the
	// site's service of its PagerDuty name, and the item says under which
	// name.
	p := planOf(t, Step{Choices: named(map[string]string{"PSVC4": "Reports EU"})}, one("Reports"), has("reports"), linked{})
	it := item(t, p, "services/PSVC4")
	if it.Action != review.Create || string(it.Payload) != `{"name":"Reports EU","chosen":true}` || len(raised(p, it.Key)) != 0 {
		t.Errorf("a create under a name of its own: %s %s with %v", it.Action, it.Payload, raised(p, it.Key))
	}
	if want := `Create the JSM service "Reports" under the name "Reports EU", as a Software Service of Tier 3, without an owner`; !strings.HasPrefix(it.Summary, want) {
		t.Errorf("a create under a name of its own: %s", it.Summary)
	}
	// A name that is the PagerDuty name needs no word.
	p = planOf(t, Step{Choices: named(map[string]string{"PSVC4": "Reports"})}, one("Reports"), has(), linked{})
	if it := item(t, p, "services/PSVC4"); it.Action != review.Create || strings.Contains(it.Summary, "under the name") {
		t.Errorf("a create under the PagerDuty name, given as its name: %s: %s", it.Action, it.Summary)
	}
}

// The blocker of a name the site has is only raised for a service in
// --create-services, and a service is in one list alone. So its way to
// leave the service out is a move: the entry added to a second list stops
// the command, and the entry moved there leaves the service out.
func TestTheBlockerOfANameInUseLeavesTheServiceOutByAMove(t *testing.T) {
	one := []sourceService{active("PSVC4", "Reports")}
	p := planOf(t, Step{Choices: named(map[string]string{"PSVC4": ""})}, one, has("reports"), linked{})
	if text := textOf(t, p, "services/PSVC4", "create_name_in_use"); !strings.Contains(text, "or move it from --create-services to --defer-services or --exclude-services to leave it out") ||
		strings.Contains(text, "leave it out with") {
		t.Errorf("the blocker: %s", text)
	}
	for _, list := range []string{"exclude", "defer"} {
		in := map[string]string{list: "PSVC4"}
		if _, err := ParseChoices("", in["exclude"], in["defer"], "PSVC4"); err == nil {
			t.Errorf("%s: a service in this list and in --create-services was read", list)
		}
		moved, err := ParseChoices("", in["exclude"], in["defer"], "")
		if err != nil {
			t.Fatal(err)
		}
		left := planOf(t, Step{Choices: moved}, one, has("reports"), linked{})
		if it := item(t, left, "services/PSVC4"); it.Action != review.Skip || len(raised(left, it.Key)) != 0 {
			t.Errorf("%s: the service that was moved is %s with %v", list, it.Action, raised(left, it.Key))
		}
	}
}

// Whatever the operator chooses and whatever became of an earlier link, no
// way through the plan ends in a create under a name the JSM read holds.
func TestEveryWayToACreateGoesByTheNamesTheSiteHas(t *testing.T) {
	long := strings.Repeat("a", maxName+45)
	tg := has("Reports", "billing", long[:maxName], "Mail", "mail")
	tg.services[serviceARI(6)] = target{Name: "Claimed"}
	taken := map[string]bool{}
	for _, svc := range tg.services {
		taken[fold(svc.Name)] = true
	}
	created := 0
	for _, pdName := range []string{"Reports", "REPORTS", "Billing", long, "Mail", "Claimed", "Search"} {
		for _, choice := range []map[string]string{nil, {"PSVC1": ""}, {"PSVC1": "reports"}, {"PSVC1": "Billing"}, {"PSVC1": long[:maxName]}, {"PSVC1": "Claimed"}, {"PSVC1": "Search v2"}} {
			for _, earlier := range []links{
				linked{serviceRef("PSVC7"): serviceARI(6)},
				linked{serviceRef("PSVC7"): serviceARI(6), serviceRef("PSVC1"): serviceARI(9)},
				made{linked{serviceRef("PSVC7"): serviceARI(6), serviceRef("PSVC1"): serviceARI(9)}},
			} {
				p := planOf(t, Step{Choices: named(choice)}, []sourceService{active("PSVC1", pdName), active("PSVC2", "Other")}, tg, earlier)
				it := item(t, p, "services/PSVC1")
				if it.Action != review.Create {
					continue
				}
				created++
				var c creation
				if err := json.Unmarshal(it.Payload, &c); err != nil || c.Name == "" || taken[fold(c.Name)] {
					t.Errorf("PagerDuty name of %d characters with %v: a create under a name the site has, or under none: %s (%v)", len(pdName), choice, it.Payload, err)
				}
			}
		}
	}
	// The table must reach creates, or it shows nothing.
	if created < 10 {
		t.Errorf("only %d of the cases end in a create", created)
	}
}

// A service counts under the name its create would use, so two PagerDuty
// services of one name can be named apart, and a name given to one service
// is not also used for another.
func TestServicesAreComparedByTheNameTheirCreateUses(t *testing.T) {
	twins := []sourceService{active("PSVC1", "Twin"), active("PSVC2", "TWIN"), active("PSVC4", "Reports")}
	planned := func(c Choices, sources []sourceService, tg targets, l links) (map[string]string, map[string][]string) {
		t.Helper()
		p := planOf(t, Step{Choices: c}, sources, tg, l)
		what, said := map[string]string{}, map[string][]string{}
		for _, it := range p.Items {
			what[it.PagerDuty.ID] = string(it.Action) + " " + string(it.Payload)
			said[it.PagerDuty.ID] = raised(p, it.Key)
		}
		return what, said
	}
	create := func(name string, chosen bool) string {
		if chosen {
			return fmt.Sprintf(`create {"name":%q,"chosen":true}`, name)
		}
		return fmt.Sprintf(`create {"name":%q}`, name)
	}

	// Without a choice, neither of two services of one name is created, and
	// the task names the new way on with the service's own ID.
	p := planOf(t, Step{}, twins, site, linked{})
	for _, id := range []string{"PSVC1", "PSVC2"} {
		text := textOf(t, p, serviceKey(id), "name_not_unique")
		if !strings.Contains(text, "PagerDuty services PSVC1, PSVC2 have this name, whatever the case") ||
			!strings.Contains(text, "give this one a name of its own with --create-services "+id+"=NAME") {
			t.Errorf("%s, one of two services of one name: %s", id, text)
		}
	}

	for _, tc := range []struct {
		name    string
		choices map[string]string
		site    targets
		want    map[string]string
		said    map[string][]string
	}{
		{"both named apart", map[string]string{"PSVC1": "Twin A", "PSVC2": "Twin B"}, site,
			map[string]string{"PSVC1": create("Twin A", true), "PSVC2": create("Twin B", true), "PSVC4": create("Reports", false)}, nil},
		{"one named apart", map[string]string{"PSVC2": "Twin B"}, site,
			map[string]string{"PSVC1": create("Twin", false), "PSVC2": create("Twin B", true), "PSVC4": create("Reports", false)}, nil},
		// The one that keeps the name is then the one the site's service of
		// that name can stand for.
		{"one named apart, on a site that has the name", map[string]string{"PSVC2": "Twin B"}, has("twin"),
			map[string]string{"PSVC1": "map ", "PSVC2": create("Twin B", true), "PSVC4": create("Reports", false)},
			map[string][]string{"PSVC1": {"warning matched_by_name"}}},
		{"both given one name", map[string]string{"PSVC1": "Twin A", "PSVC2": "twin a"}, site,
			map[string]string{"PSVC1": "manual ", "PSVC2": "manual ", "PSVC4": create("Reports", false)},
			map[string][]string{"PSVC1": {"manual_task name_not_unique"}, "PSVC2": {"manual_task name_not_unique"}}},
		{"one given the name of a third", map[string]string{"PSVC1": "reports"}, site,
			map[string]string{"PSVC1": "manual ", "PSVC2": create("TWIN", false), "PSVC4": "manual "},
			map[string][]string{"PSVC1": {"manual_task name_not_unique"}, "PSVC4": {"manual_task name_not_unique"}}},
		// Listed without a name, a service counts under its PagerDuty name.
		{"both listed without a name", map[string]string{"PSVC1": "", "PSVC2": ""}, site,
			map[string]string{"PSVC1": "manual ", "PSVC2": "manual ", "PSVC4": create("Reports", false)},
			map[string][]string{"PSVC1": {"manual_task name_not_unique"}, "PSVC2": {"manual_task name_not_unique"}}},
	} {
		what, said := planned(named(tc.choices), twins, tc.site, linked{})
		if !reflect.DeepEqual(what, tc.want) {
			t.Errorf("%s: planned %v, want %v", tc.name, what, tc.want)
		}
		for id, got := range said {
			if !slices.Equal(got, tc.said[id]) {
				t.Errorf("%s: %s has %v, want %v", tc.name, id, got, tc.said[id])
			}
		}
	}

	// Where a given name is one of the names, the task says what the names
	// are, and tells the service that has the name from PagerDuty from the
	// one the operator gave it to.
	p = planOf(t, Step{Choices: named(map[string]string{"PSVC1": "reports"})}, twins, site, linked{})
	for id, way := range map[string]string{
		"PSVC1": "The plan creates no two services of one name. Give this one another name with --create-services PSVC1=NAME, or leave all but one of them out",
		"PSVC4": "The plan creates no two services of one name. Rename this one in PagerDuty, give it a name of its own with --create-services PSVC4=NAME, or leave all but one of them out",
	} {
		text := textOf(t, p, serviceKey(id), "name_not_unique")
		if !strings.Contains(text, "PagerDuty services PSVC1, PSVC4 have one name for the plan, whatever the case: the name a service has in PagerDuty, or the one --create-services gives it.") ||
			!strings.Contains(text, way) {
			t.Errorf("%s, beside a service that is given its name: %s", id, text)
		}
		if s := item(t, p, serviceKey(id)).Summary; !strings.HasSuffix(s, "is not migrated: the plan has one name for it and for another PagerDuty service.") {
			t.Errorf("%s, beside a service that is given its name: %s", id, s)
		}
	}

	// A name that is cut to fit gives way to a service that is given the cut
	// name, as it does to one that has it whole.
	whole := strings.Repeat("a", maxName)
	cut := []sourceService{active("PSVC1", whole+" and more"), active("PSVC2", "Search")}
	p = planOf(t, Step{Choices: named(map[string]string{"PSVC2": whole})}, cut, site, linked{})
	if got, want := keys(p), []string{"services/PSVC1 manual", "services/PSVC2 create"}; !slices.Equal(got, want) {
		t.Fatalf("beside a service that is given the cut name: planned %v, want %v", got, want)
	}
	if text := textOf(t, p, "services/PSVC1", "cut_name_not_unique"); !strings.Contains(text, "whole, cut to fit or given with --create-services, the names of PagerDuty services PSVC1, PSVC2 are the same") ||
		!strings.Contains(text, "give the service a name of its own with --create-services PSVC1=NAME") {
		t.Errorf("beside a service that is given the cut name: %s", text)
	}
	// With a name of its own, the long one is created whole under it.
	p = planOf(t, Step{Choices: named(map[string]string{"PSVC1": "Short", "PSVC2": whole})}, cut, site, linked{})
	if it := item(t, p, "services/PSVC1"); string(it.Payload) != `{"name":"Short","chosen":true}` || len(raised(p, it.Key)) != 0 {
		t.Errorf("a long name with a name of its own: %s with %v", it.Payload, raised(p, it.Key))
	}
}

// A name the operator gives is the name of a create and nothing else. A
// service that is not created gets nothing from it, and only a service the
// plan counts at all, one that is not left out, counts under it.
func TestAGivenNameDoesNothingForAServiceThatIsNotCreated(t *testing.T) {
	give := named(map[string]string{"PSVC1": "Reports"})
	one := func(change func(*sourceService)) []sourceService {
		svc := active("PSVC1", "Checkout API")
		change(&svc)
		return []sourceService{svc, active("PSVC4", "Reports")}
	}
	asIs := func(*sourceService) {}
	deferred := give
	deferred.Defer = map[string]bool{"PSVC1": true}
	for _, tc := range []struct {
		name    string
		step    Step
		sources []sourceService
		site    targets
		links   links
		// first is what the plan makes of the service that is given the
		// name, and other what it makes of the one that has the name.
		first, other string
	}{
		{"disabled", Step{Choices: give}, one(func(svc *sourceService) { svc.Status = "disabled" }), has(), linked{}, "skip", "create"},
		{"in maintenance", Step{Choices: give}, one(func(svc *sourceService) { svc.Status = "maintenance" }), has(), linked{}, "skip", "create"},
		{"left out", Step{Choices: deferred}, one(asIs), has(), linked{}, "skip", "create"},
		{"of a status this build does not know", Step{Choices: give}, one(func(svc *sourceService) { svc.Status = "paused" }), has(), linked{}, "manual", "create"},
		{"without a name", Step{Choices: give}, one(func(svc *sourceService) { svc.Name = "" }), has(), linked{}, "manual", "create"},
		{"of a name that is withheld", Step{Choices: give}, one(func(svc *sourceService) { svc.Name, svc.NameWithheld = "", true }), has(), linked{}, "manual", "create"},
		{"on a free site", Step{Choices: give, JSMPlan: "free"}, one(asIs), has(), linked{}, "manual", "manual"},
		// The service stays linked whatever the JSM service is named. The
		// name it is given still counts as its name among the plan's
		// services, as it did in the plan that created it.
		{"linked by an earlier run", Step{Choices: give}, one(asIs), has("Checkout (old)"), linked{serviceRef("PSVC1"): serviceARI(1)}, "map", "manual"},
	} {
		p := planOf(t, tc.step, tc.sources, tc.site, tc.links)
		first, other := item(t, p, "services/PSVC1"), item(t, p, "services/PSVC4")
		if string(first.Action) != tc.first || string(other.Action) != tc.other || len(first.Payload) != 0 {
			t.Errorf("a service that is %s: %s %s, and the one that has the name: %s, want %s and %s", tc.name, first.Action, first.Payload, other.Action, tc.first, tc.other)
		}
		for _, code := range raised(p, first.Key) {
			if strings.Contains(code, "name_not_unique") || strings.Contains(code, "create_name_in_use") {
				t.Errorf("a service that is %s: the plan says %s about a name it does not use", tc.name, code)
			}
		}
		if strings.Contains(first.Summary, "under the name") || strings.Contains(first.Summary, `"Reports"`) {
			t.Errorf("a service that is %s: %s", tc.name, first.Summary)
		}
	}
}

// The owner item of a service names the JSM service by the name it has: the
// one it is created under, and in a later plan the one the JSM read holds.
func TestTheOwnerItemNamesTheJSMServiceByTheNameItHas(t *testing.T) {
	sources := []sourceService{active("PSVC1", "Checkout API", payments)}
	p := planOf(t, Step{Choices: named(map[string]string{"PSVC1": "Checkout v2"})}, sources, has("checkout api"), teams)
	create, owner := item(t, p, "services/PSVC1"), item(t, p, "services/owner/PSVC1")
	if string(create.Payload) != `{"name":"Checkout v2","team":"team-1","chosen":true}` ||
		!strings.HasPrefix(create.Summary, `Create the JSM service "Checkout API" under the name "Checkout v2", as a Software Service of Tier 3, with team "Payments" (PT1) as its responders.`) {
		t.Errorf("the create: %s: %s", create.Payload, create.Summary)
	}
	if owner.Summary != `Make team "Payments" (PT1) the owner team of the JSM service "Checkout v2".` {
		t.Errorf("the owner of a service that is created under a given name: %s", owner.Summary)
	}

	// A later plan, made without the choice, finds the service by its link
	// and names it as the site does.
	earlier := made{linked{teamRef("PT1"): "team-1", serviceRef("PSVC1"): serviceARI(1)}}
	p = planOf(t, Step{}, sources, has("Checkout v2"), earlier)
	if got, want := keys(p), []string{"services/PSVC1 map", "services/owner/PSVC1 create"}; !slices.Equal(got, want) {
		t.Fatalf("the later plan: %v, want %v", got, want)
	}
	if s := item(t, p, "services/owner/PSVC1").Summary; !strings.HasPrefix(s, `Make team "Payments" (PT1) the owner team of the JSM service "Checkout v2", which an earlier run created`) {
		t.Errorf("the owner of a service a run created under a given name: %s", s)
	}
	if s := item(t, p, "services/PSVC1").Summary; !strings.HasPrefix(s, `"Checkout API" is already migrated`) {
		t.Errorf("the service in the later plan: %s", s)
	}
}

// A service is created under the name the operator gave it, beside the
// site's service of its PagerDuty name. Everything after the plan goes by
// the name it was created under or by its ID, and a later plan finds it by
// the link the run recorded, whatever its name and with or without the
// choice.
func TestAServiceIsCreatedUnderTheNameTheOperatorGaveIt(t *testing.T) {
	m := newMigration(t)
	m.site.services = []*siteEntry{{id: serviceARI(1), name: "Checkout API"}, {id: serviceARI(2), name: "search"}}
	m.pagerDuty(checkout, search)
	choices := named(map[string]string{"PSVC1": "Checkout v2", "PSVC2": "Search v2"})

	// Named to create without a name, neither is created: the site has both
	// names.
	m.f.step.Choices = named(map[string]string{"PSVC1": "", "PSVC2": ""})
	v := m.plan()
	if got := planned(v); !slices.Equal(got, []string{"services/PSVC1 manual", "services/PSVC2 manual"}) || v.Blockers != 2 || v.Calls != 0 {
		t.Fatalf("without names: planned %v with %d blockers and %d calls", got, v.Blockers, v.Calls)
	}

	m.f.step.Choices = choices
	v = m.plan()
	if got, want := planned(v), []string{"services/PSVC1 create", "services/owner/PSVC1 create", "services/PSVC2 create"}; !slices.Equal(got, want) || v.Blockers != 0 {
		t.Fatalf("planned %v with %d blockers, want %v", got, v.Blockers, want)
	}
	r := m.apply(v)
	for _, key := range []string{"services/PSVC1", "services/owner/PSVC1", "services/PSVC2"} {
		if e := entry(t, r, key); e.State != review.Done {
			t.Errorf("%s: %+v", key, e)
		}
	}
	var sent []string
	for _, raw := range m.site.inputs {
		var in struct{ Name string }
		if err := json.Unmarshal(raw, &in); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, in.Name)
	}
	if !slices.Equal(sent, []string{"Checkout v2", "Search v2"}) || len(m.site.services) != 4 {
		t.Fatalf("the creates were sent under %v, and the site has %v", sent, m.site.services)
	}
	if theirs := m.site.services[0]; *theirs != (siteEntry{serviceARI(1), "Checkout API", ""}) || m.site.services[2].owner != opsTeamARI(1) {
		t.Errorf("the site's own service, and the one the run made: %v", m.site.services)
	}

	// The link is to the service the run made, not to the one that has the
	// PagerDuty name.
	for name, c := range map[string]Choices{"with the choice": choices, "without it": {}, "with another name": named(map[string]string{"PSVC1": "Checkout v3"})} {
		m.f.step.Choices = c
		again := m.plan()
		if got := planned(again); !slices.Equal(got, []string{"services/PSVC1 map", "services/PSVC2 map"}) || again.Calls != 0 || again.Blockers != 0 || again.Warnings != 0 {
			t.Errorf("the next plan %s: %v with %d calls, %d blockers and %d warnings", name, got, again.Calls, again.Blockers, again.Warnings)
		}
		for _, it := range again.Plan.Items {
			if it.Key == "services/PSVC1" && (it.JSM == nil || it.JSM.ID != serviceARI(101)) {
				t.Errorf("the next plan %s links the service to %+v", name, it.JSM)
			}
		}
	}
	if len(m.site.inputs) != 2 {
		t.Errorf("%d creates were sent", len(m.site.inputs))
	}
}

// A service that is created under a given name and cannot get its owner is
// deleted again, as any service a run creates is: the rollback goes by the
// service's ID.
func TestAServiceCreatedUnderAGivenNameIsRolledBack(t *testing.T) {
	m := newMigration(t)
	m.site.services = []*siteEntry{{id: serviceARI(1), name: "Checkout API"}}
	m.pagerDuty(checkout)
	m.f.step.Choices = named(map[string]string{"PSVC1": "Checkout v2"})
	m.site.refuseOwner = "The team cannot own a service."

	r := m.apply(m.plan())
	if owner := entry(t, r, "services/owner/PSVC1"); owner.State != review.Failed || !slices.Contains(codes(owner), "information rolled_back") {
		t.Errorf("the owner: %+v", owner)
	}
	if len(m.site.services) != 1 || *m.site.services[0] != (siteEntry{serviceARI(1), "Checkout API", ""}) || m.site.deletes != 1 {
		t.Errorf("the site after the rollback: %v after %d deletes", m.site.services, m.site.deletes)
	}
}

// A create under a given name that lost its answer is looked up by the name
// the service was created under. A plan links no service the operator named
// to create by a name, so the entry does not promise that link: it says what
// a new plan does, and the new plan says the same.
func TestALostCreateUnderAGivenNameIsLookedUpByThatName(t *testing.T) {
	m := newMigration(t)
	m.site.services = []*siteEntry{{id: serviceARI(1), name: "Search"}}
	m.pagerDuty(search)
	m.f.step.Choices = named(map[string]string{"PSVC2": "Search v2"})
	v := m.plan()
	m.site.loseCreate = true

	create := entry(t, m.apply(v), "services/PSVC2")
	text := fmt.Sprint(create.Messages)
	if create.State != review.Unknown || create.JSM != nil {
		t.Fatalf("the create: %+v", create)
	}
	for _, want := range []string{
		// The service of the given name, and not the one of the PagerDuty
		// name, which the plan's read held.
		`(` + review.Quote(serviceARI(101)) + `) of this name`,
		"The service is in --create-services, and a plan links no such service by a name.",
		"If this run made it, delete it in JSM, and a new plan creates the service again.",
		"If someone else made it, leave it as it is: a new plan then asks for another name for the service.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the entry lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, review.Quote(serviceARI(1))) || strings.Contains(text, "offers to link") {
		t.Errorf("the entry names the service of the PagerDuty name, or promises a link:\n%s", text)
	}

	if _, err := m.engine.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.skipAfterTheWait("services/PSVC2")
	m.site.loseCreate = false
	// While the site has the service, the new plan asks for another name.
	next := m.plan()
	if got := planned(next); !slices.Equal(got, []string{"services/PSVC2 manual"}) || !slices.Contains(noted(next, "PSVC2"), "blocker create_name_in_use") {
		t.Errorf("the plan after the skip: %v with %v", got, noted(next, "PSVC2"))
	}
	// Once it is deleted, the new plan creates the service again.
	m.site.services = m.site.services[:1]
	if got := planned(m.plan()); !slices.Equal(got, []string{"services/PSVC2 create"}) {
		t.Errorf("the plan after the service is deleted: %v", got)
	}

	// A create that no choice asked for keeps the offer of the link.
	if text := unattributed([]string{serviceARI(101)}, false); !strings.Contains(text, "a new plan offers to link it by its name") || strings.Contains(text, createFlag) {
		t.Errorf("the note of a create without the choice: %s", text)
	}
	for _, chosen := range []bool{false, true} {
		text := unattributed([]string{serviceARI(101), serviceARI(102)}, chosen)
		if strings.Contains(text, "a plan links no such service by a name") != chosen || strings.Contains(text, "a new plan decides what to link") == chosen {
			t.Errorf("the note about two services, chosen %v: %s", chosen, text)
		}
	}
}

// The site can get a service of the create's name between the plan and the
// run. The site of these tests then refuses the create: that is the rule of
// Atlassian's guide, and no answer anyone saw from a real site. The run
// records the refusal with the site's reason and goes on, and the next plan
// gives the ways on.
func TestACreateTheSiteRefusesForItsNameIsRecordedAndPlannedAgain(t *testing.T) {
	m := newMigration(t)
	m.site.services = []*siteEntry{{id: serviceARI(1), name: "Search"}}
	m.pagerDuty(checkout, search)
	m.f.step.Choices = named(map[string]string{"PSVC2": "Search v2"})
	v := m.plan()
	if got, want := planned(v), []string{"services/PSVC1 create", "services/owner/PSVC1 create", "services/PSVC2 create"}; !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	theirs := []*siteEntry{{id: serviceARI(900), name: "Checkout API", owner: opsTeamARI(7)}, {id: serviceARI(901), name: "Search v2"}}
	m.site.services = append(m.site.services, theirs...)

	r := m.apply(v)
	for _, key := range []string{"services/PSVC1", "services/PSVC2"} {
		create := entry(t, r, key)
		if create.State != review.Failed || create.JSM != nil || !slices.Equal(codes(create), []string{"warning call_failed"}) ||
			!strings.Contains(fmt.Sprint(create.Messages), nameTaken) {
			t.Errorf("%s: %+v", key, create)
		}
	}
	if owner := entry(t, r, "services/owner/PSVC1"); owner.State != review.Declined {
		t.Errorf("the owner of the service that was not created: %+v", owner)
	}
	if r.State != review.Completed || len(m.site.services) != 3 || m.site.owners != 0 || m.site.deletes != 0 ||
		*theirs[0] != (siteEntry{serviceARI(900), "Checkout API", opsTeamARI(7)}) || *theirs[1] != (siteEntry{serviceARI(901), "Search v2", ""}) {
		t.Errorf("the run is %s, and the site has %v after %d owner calls and %d deletes", r.State, m.site.services, m.site.owners, m.site.deletes)
	}

	// The next plan reads the site again: it offers to link the service
	// that has no choice to the one of its name, and asks for another name
	// for the one that was given the name the site has by now.
	next := m.plan()
	if got := planned(next); !slices.Equal(got, []string{"services/PSVC1 map", "services/PSVC2 manual"}) {
		t.Fatalf("the next plan: %v", got)
	}
	if got := noted(next, "PSVC1"); !slices.Contains(got, "warning matched_by_name") {
		t.Errorf("the service without a choice: %v", got)
	}
	if text := textIn(next, "services/PSVC2", "create_name_in_use"); !strings.Contains(text, `The site already has a service named "Search v2"`) ||
		!strings.Contains(text, "Give the service another name with --create-services PSVC2=NAME") {
		t.Errorf("the service whose given name the site has by now: %s", text)
	}
}
