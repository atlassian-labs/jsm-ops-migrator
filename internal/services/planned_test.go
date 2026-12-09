package services

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// planOnlyPagerDuty plans as plan --only pagerduty does: PagerDuty is read
// again, and the JSM read is the latest one the workspace has.
func (m *migration) planOnlyPagerDuty() *run.PlanVersion {
	m.t.Helper()
	ctx := context.Background()
	m.engine.Steps = []run.Step{teamsStep{"PT1": "team-1", "PT2": "team-2"}, m.f.step}
	source, err := m.engine.Read(ctx, review.PagerDuty)
	if err != nil {
		m.t.Fatal(err)
	}
	target, err := m.engine.LatestRead(ctx, review.JSM)
	if err != nil || target == nil {
		m.t.Fatalf("no JSM read to build on: %v", err)
	}
	res, err := m.engine.Plan(ctx, source, target)
	if err != nil {
		m.t.Fatal(err)
	}
	return res.Version
}

// latestTargets are what the latest JSM read holds.
func (m *migration) latestTargets() targets {
	m.t.Helper()
	read, err := m.engine.LatestRead(context.Background(), review.JSM)
	if err != nil || read == nil || !read.Complete() {
		m.t.Fatalf("the latest JSM read: %v", err)
	}
	tg, err := readTargets(context.Background(), read)
	if err != nil {
		m.t.Fatal(err)
	}
	return tg
}

// said are the messages of v about item (the plan's own for ""), as
// "class code".
func said(v *run.PlanVersion, item string) []string {
	var out []string
	for _, msg := range v.Plan.Messages {
		if msg.Item == item {
			out = append(out, string(msg.Class)+" "+msg.Code)
		}
	}
	return out
}

// textIn is the text of the message code of v about item, or empty.
func textIn(v *run.PlanVersion, item, code string) string {
	for _, msg := range v.Plan.Messages {
		if msg.Item == item && msg.Code == code {
			return msg.Text
		}
	}
	return ""
}

// ownerless is a migration whose run created the service of checkout and
// left it without its owner: the site refused the owner, and then the delete
// that would have taken the service back.
func ownerless(t *testing.T) *migration {
	t.Helper()
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.refuseOwner, m.site.refuseDelete = "No.", "Services that have incidents are kept. "
	r := m.apply(m.plan())
	if create, owner := entry(t, r, "services/PSVC1"), entry(t, r, "services/owner/PSVC1"); create.State != review.Done || owner.State != review.Failed ||
		len(m.site.services) != 1 || m.site.services[0].owner != "" {
		t.Fatalf("the run that leaves the service without its owner: %+v, site %+v", r.Entries, m.site.services)
	}
	m.site.refuseOwner, m.site.refuseDelete = "", ""
	return m
}

// A service a run created that has no owner team is the step's to finish. The
// next plan sets the owner the owner rule gives, and where the rule gives
// none, or none that can own a service, it says so instead of planning a
// link and nothing else.
func TestAServiceARunLeftWithoutItsOwnerIsFinishedOrSaysWhatItWaitsFor(t *testing.T) {
	// PagerDuty lists a second team for the service since the run.
	twoTeams := map[string]any{"id": "PSVC1", "name": "Checkout API", "description": "Takes the payments.", "status": "active", "incident_urgency_rule": high,
		"teams": []any{map[string]string{"id": "PT2", "summary": "Platform"}, map[string]string{"id": "PT1", "summary": "Payments"}}}
	link, owner := "services/PSVC1 map", "services/owner/PSVC1 create"
	for _, tc := range []struct {
		name     string
		service  map[string]any
		owners   map[string]string
		planned  []string
		said     []string
		blockers int
	}{
		{"its one team", checkout, nil, []string{link, owner}, nil, 0},
		{"two teams and no choice", twoTeams, nil, []string{link}, []string{"manual_task owner_outstanding"}, 0},
		{"two teams and the choice of one that can own it", twoTeams, map[string]string{"PSVC1": "PT1"}, []string{link, owner}, nil, 0},
		{"two teams and the choice of one without Operations", twoTeams, map[string]string{"PSVC1": "PT2"}, []string{link}, []string{"manual_task owner_outstanding"}, 0},
		{"two teams and a choice that is neither", twoTeams, map[string]string{"PSVC1": "PT9"}, []string{link}, []string{"blocker owner_choice_invalid"}, 1},
	} {
		m := ownerless(t)
		m.pagerDuty(tc.service)
		m.f.step.Choices = Choices{Owners: tc.owners}
		v := m.plan()
		if got := planned(v); !slices.Equal(got, tc.planned) || !slices.Equal(said(v, "services/PSVC1"), tc.said) || v.Blockers != tc.blockers {
			t.Errorf("with %s: planned %v with %v and %d blockers, want %v with %v and %d",
				tc.name, got, said(v, "services/PSVC1"), v.Blockers, tc.planned, tc.said, tc.blockers)
			continue
		}
		if !slices.Contains(tc.planned, owner) {
			continue
		}
		// The owner item is marked as one for a service an earlier run
		// made, and its run sets the owner of that service.
		i := slices.IndexFunc(v.Plan.Items, func(it review.Item) bool { return it.Key == "services/owner/PSVC1" })
		if it := v.Plan.Items[i]; string(it.Payload) != fmt.Sprintf(`{"team":"team-1","opsgenie_team":%q}`, opsTeamARI(1)) ||
			!slices.Equal(it.DependsOn, []string{"services/PSVC1"}) || !strings.Contains(it.Summary, "has no owner team now") {
			t.Errorf("with %s: the owner item: %+v with %s", tc.name, it, it.Payload)
		}
		if e := entry(t, m.apply(v), "services/owner/PSVC1"); e.State != review.Done || e.JSM == nil || *e.JSM != (review.Ref{Type: refTeam, ID: "team-1"}) {
			t.Errorf("with %s: the owner: %+v", tc.name, e)
		}
		if len(m.site.services) != 1 || m.site.services[0].owner != opsTeamARI(1) || len(m.site.inputs) != 1 {
			t.Errorf("with %s: the site: %+v after %d creates", tc.name, m.site.services, len(m.site.inputs))
		}
	}
}

// A site on JSM Free has no services to read, so its read holds none. Once
// the site has services, a plan from that read would create the ones the
// site already has.
func TestAReadOfAFreeSiteIsNotPlannedFromOnceTheSiteHasServices(t *testing.T) {
	m := newMigration(t)
	ctx := context.Background()
	m.site.services = []*siteEntry{{id: serviceARI(1), name: "Search"}}
	m.pagerDuty(search)
	m.f.step.JSMPlan = "free"
	asked := len(m.f.site.Requests())
	v := m.plan()
	if got := planned(v); !slices.Equal(got, []string{"services/PSVC2 manual"}) || v.Blockers != 0 {
		t.Fatalf("on a free site: %v with %d blockers", got, v.Blockers)
	}
	// The site is asked nothing, and the read says that it holds no services.
	if tg := m.latestTargets(); len(m.f.site.Requests()) != asked || !tg.notRead || tg.whyNotRead != statedFree || len(tg.services) != 0 || len(tg.opsTeams) != 0 {
		t.Fatalf("the read of a free site: %+v after %d requests", tg, len(m.f.site.Requests())-asked)
	}
	// While the site stays free, the read is all there is to plan from.
	if v = m.planOnlyPagerDuty(); !slices.Equal(planned(v), []string{"services/PSVC2 manual"}) || v.Blockers != 0 {
		t.Errorf("on a site still stated as free: %v with %d blockers", planned(v), v.Blockers)
	}

	// The operator states another plan and reads PagerDuty only, as plan
	// --only does: the JSM read is the one from before.
	m.f.step.JSMPlan = "standard"
	v = m.planOnlyPagerDuty()
	if got := planned(v); !slices.Equal(got, []string{"services/PSVC2 manual"}) || v.Blockers != 1 || !slices.Contains(said(v, ""), "blocker services_not_read") {
		t.Fatalf("a plan from the read of a free site: %v with %d blockers and %v", got, v.Blockers, said(v, ""))
	}
	if text := textIn(v, "", "services_not_read"); !strings.Contains(text, "stated as JSM Free") || !strings.Contains(text, `stated as "standard" now`) ||
		!strings.Contains(text, "with --only jsm, or without --only") {
		t.Errorf("the blocker does not say what the read is and how to get another: %s", text)
	}
	// Such a plan is never applied, and the site was asked nothing for it.
	c := review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, AccountID: "account-1", At: clock, Via: review.ViaFile}
	if _, err := m.engine.Apply(ctx, v, c); err == nil || len(m.site.inputs) != 0 || len(m.f.site.Requests()) != asked {
		t.Errorf("apply of the plan: %v, after %d creates and %d requests", err, len(m.site.inputs), len(m.f.site.Requests())-asked)
	}

	// A plan that plans none of the services from the read is not held up.
	m.f.step.Choices = Choices{Defer: map[string]bool{"PSVC2": true}}
	if v = m.planOnlyPagerDuty(); !slices.Equal(planned(v), []string{"services/PSVC2 skip"}) || v.Blockers != 0 {
		t.Errorf("with the service left out: %v with %d blockers", planned(v), v.Blockers)
	}
	m.f.step.Choices = Choices{}

	// A new JSM read holds the site's services.
	if v = m.plan(); !slices.Equal(planned(v), []string{"services/PSVC2 map"}) || v.Blockers != 0 || len(m.site.inputs) != 0 {
		t.Errorf("after a new JSM read: %v with %d blockers and %d creates", planned(v), v.Blockers, len(m.site.inputs))
	}
}

// The read of a site that has no services yet is not such a read: it holds
// all the services there are, and a later plan builds on it.
func TestAReadOfASiteWithoutServicesIsPlannedFrom(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(search)
	v := m.plan()
	if tg := m.latestTargets(); tg.notRead || len(tg.services) != 0 || len(tg.opsTeams) != 1 {
		t.Fatalf("the read of a site without services: %+v", tg)
	}
	if got := planned(v); !slices.Equal(got, []string{"services/PSVC2 create"}) || v.Blockers != 0 {
		t.Fatalf("planned %v with %d blockers", got, v.Blockers)
	}
	m.pagerDuty(checkout, search)
	v = m.planOnlyPagerDuty()
	if got, want := planned(v), []string{"services/PSVC1 create", "services/owner/PSVC1 create", "services/PSVC2 create"}; !slices.Equal(got, want) || v.Blockers != 0 {
		t.Errorf("from the same read: %v with %d blockers, want %v", got, v.Blockers, want)
	}
	// Stated as free afterward, the site gets nothing from the same read.
	m.f.step.JSMPlan = "free"
	v = m.planOnlyPagerDuty()
	if got, want := planned(v), []string{"services/PSVC1 manual", "services/PSVC2 manual"}; !slices.Equal(got, want) || v.Blockers != 0 || v.Calls != 0 {
		t.Errorf("from the same read, as free: %v with %d blockers and %d calls, want %v", got, v.Blockers, v.Calls, want)
	}
}

// A site can answer for itself that its plan has no services, whatever the
// operator stated. The engine takes that read for complete, as there is
// nothing to read, and it holds no services either.
func TestAReadTheSiteAnswersAsNotInItsPlanIsNotPlannedFrom(t *testing.T) {
	refuse := func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("This is not available on the plan of the site.", 402, "PaymentRequired")}}
	}
	// The teams are read before the services, so an answer about them ends
	// the read before any service is listed.
	for _, field := range []string{"opsgenie", "devOpsServices"} {
		m := newMigration(t)
		m.site.services = []*siteEntry{{id: serviceARI(1), name: "Search"}}
		m.pagerDuty(search)
		m.f.site.GraphQL(field, refuse)
		v := m.plan()
		if tg := m.latestTargets(); !tg.notRead || tg.whyNotRead != notInPlan || len(tg.services) != 0 {
			t.Fatalf("%s is not in the plan: the read: %+v", field, tg)
		}
		if got := planned(v); !slices.Equal(got, []string{"services/PSVC2 manual"}) || v.Blockers != 1 || !slices.Contains(said(v, ""), "blocker services_not_read") {
			t.Fatalf("%s is not in the plan: planned %v with %d blockers and %v", field, got, v.Blockers, said(v, ""))
		}
		// Read again, the site answers the same, so the blocker names the
		// way out for a site that has no services.
		if text := textIn(v, "", "services_not_read"); !strings.Contains(text, "the site answered that its plan does not include what this step reads") ||
			!strings.Contains(text, "with --only jsm, or without --only") || !strings.Contains(text, "state its plan as free with --jsm-plan free") {
			t.Errorf("%s is not in the plan: the blocker: %s", field, text)
		}
		m.f.step.JSMPlan = "free"
		if v = m.plan(); !slices.Equal(planned(v), []string{"services/PSVC2 manual"}) || v.Blockers != 0 {
			t.Errorf("%s is not in the plan, and the plan is stated as free: %v with %d blockers", field, planned(v), v.Blockers)
		}
		// Once the site answers with its services, they are planned from.
		m.f.step.JSMPlan = "standard"
		m.f.serveState(m.site)
		if v = m.plan(); !slices.Equal(planned(v), []string{"services/PSVC2 map"}) || v.Blockers != 0 || len(m.site.inputs) != 0 {
			t.Errorf("%s is in the plan again: %v with %d blockers and %d creates", field, planned(v), v.Blockers, len(m.site.inputs))
		}
	}

	// A read that fails for any other reason is incomplete, which blocks the
	// plan by itself. It is not said to hold no services for the site's plan.
	m := newMigration(t)
	m.pagerDuty(search)
	m.f.site.GraphQL("devOpsServices", func(jsmfake.GraphQLRequest) jsmfake.GraphQLAnswer {
		return jsmfake.GraphQLAnswer{Errors: []any{jsmfake.GraphQLError("This request is not allowed.", 403, "Forbidden")}}
	})
	v := m.plan()
	read, err := m.engine.LatestRead(context.Background(), review.JSM)
	if err != nil || read == nil || read.Complete() {
		t.Fatalf("the read of services that may not be read: %v", err)
	}
	if tg, err := readTargets(context.Background(), read); err != nil || tg.notRead || v.Blockers != 1 || slices.Contains(said(v, ""), "blocker services_not_read") {
		t.Errorf("services that may not be read: the read %+v, %v; the plan has %d blockers and %v", tg, err, v.Blockers, said(v, ""))
	}
}
