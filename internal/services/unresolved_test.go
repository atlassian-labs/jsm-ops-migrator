package services

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
)

// later moves the test clock on, for the wait the engine asks for before a
// create can be skipped.
func later(t *testing.T, d time.Duration) {
	t.Helper()
	old := clock
	clock = clock.Add(d)
	t.Cleanup(func() { clock = old })
}

// skipAfterTheWait resumes the run twice with the create's key: one second
// before the wait is over, which the engine refuses, and at its end.
func (m *migration) skipAfterTheWait(key string) review.Run {
	m.t.Helper()
	later(m.t, 10*time.Minute-time.Second)
	if _, err := m.engine.Resume(context.Background(), key); err == nil || !strings.Contains(err.Error(), "wait until") {
		m.t.Fatalf("a skip before the wait is over: %v", err)
	}
	later(m.t, time.Second)
	res, err := m.engine.Resume(context.Background(), key)
	if err != nil {
		m.t.Fatal(err)
	}
	if res.Info.State != review.Completed {
		m.t.Errorf("the run after the skip is %s", res.Info.State)
	}
	return res.Record
}

// A create that was lost while someone else made a service of the same name
// has an end that touches nothing: the lookup cannot attribute the service,
// the operator leaves the create to a new plan, and that plan offers to link
// the service the site has. The other service keeps its owner throughout,
// and the create is sent once.
func TestACreateTheLookupCannotAttributeIsLeftToANewPlan(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	v := m.plan()
	theirs := &siteEntry{id: serviceARI(900), name: "Checkout API", owner: opsTeamARI(7)}
	m.site.services = append(m.site.services, theirs)
	m.site.dropCreate = true
	m.site.refuseOwner = "No."
	untouched := func(when string) {
		t.Helper()
		if len(m.site.services) != 1 || *theirs != (siteEntry{serviceARI(900), "Checkout API", opsTeamARI(7)}) ||
			len(m.site.inputs) != 1 || m.site.owners != 0 || m.site.deletes != 0 {
			t.Errorf("%s: services %v, %d creates, %d owner calls, %d deletes", when, m.site.services, len(m.site.inputs), m.site.owners, m.site.deletes)
		}
	}

	m.apply(v)
	res, err := m.engine.Resume(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	create := entry(t, res.Record, "services/PSVC1")
	text := fmt.Sprint(create.Messages)
	if create.State != review.Unknown || !strings.Contains(text, serviceARI(900)) || !strings.Contains(text, "--skip-create") ||
		strings.Contains(text, "The lookup failed") {
		t.Errorf("the create after a resume: %+v", create)
	}
	untouched("after a resume")

	r := m.skipAfterTheWait("services/PSVC1")
	create = entry(t, r, "services/PSVC1")
	if create.State != review.Failed || create.JSM != nil || !slices.Contains(codes(create), "manual_task create_skipped_unattributed") {
		t.Errorf("the create after the skip: %+v", create)
	}
	if owner := entry(t, r, "services/owner/PSVC1"); owner.State != review.Declined {
		t.Errorf("the owner after the skip: %+v", owner)
	}
	untouched("after the skip")

	// A plan from the JSM read the run compared with would create the
	// service again, so the engine refuses it and asks for a new read.
	m.site.dropCreate = false
	if old := m.planOnlyPagerDuty(); old.Blockers == 0 || !slices.Contains(noted(old, "PSVC1"), "blocker jsm_read_older_than_skip") {
		t.Errorf("the plan from the old JSM read: %v, %d blockers, %v", planned(old), old.Blockers, noted(old, "PSVC1"))
	}
	next := m.plan()
	if got := planned(next); !slices.Equal(got, []string{"services/PSVC1 map"}) || next.Blockers != 0 ||
		!slices.Contains(noted(next, "PSVC1"), "warning matched_by_name") {
		t.Errorf("the plan after the skip: %v, %d blockers, %v", got, next.Blockers, noted(next, "PSVC1"))
	}
	untouched("after the next plan")
}

// A create whose answer says that it succeeded and names no service, or
// whose answer breaks off, is held without a receipt: a lookup never takes
// a service for the run's own on its name, so held as acknowledged such a
// create could never end. The operator can leave it to a new plan, whether
// or not the create made a service.
func TestACreateWithoutAUsableAnswerCanBeLeftToANewPlan(t *testing.T) {
	cut := func(m *migration) {
		m.f.site.Fail(http.MethodPost, jsmfake.GraphQLPath, jsmfake.Fault{Status: http.StatusOK, Raw: []byte(`{"data":{"createDevOpsService":{"succ`)})
	}
	for name, tc := range map[string]struct {
		arrange func(*migration)
		made    int
	}{
		"the answer does not name the service":               {func(m *migration) { m.site.unnamedCreate = true }, 1},
		"the answer breaks off, and the create made nothing": {cut, 0},
		"the answer breaks off, and the create made the service": {func(m *migration) {
			m.site.services = append(m.site.services, &siteEntry{id: serviceARI(101), name: "Checkout API"})
			cut(m)
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMigration(t)
			m.pagerDuty(checkout)
			v := m.plan()
			tc.arrange(m)

			r := m.apply(v)
			create := entry(t, r, "services/PSVC1")
			if create.State != review.Unknown || create.Status != 0 || create.JSM != nil {
				t.Errorf("the create: %+v", create)
			}
			if _, err := m.engine.Resume(context.Background()); err != nil {
				t.Fatal(err)
			}
			r = m.skipAfterTheWait("services/PSVC1")
			if create = entry(t, r, "services/PSVC1"); create.State != review.Failed || create.JSM != nil {
				t.Errorf("the create after the skip: %+v", create)
			}
			if len(m.site.services) != tc.made || m.site.owners != 0 || m.site.deletes != 0 {
				t.Errorf("the site after the skip: %v, %d owner calls, %d deletes", m.site.services, m.site.owners, m.site.deletes)
			}
		})
	}
}

// A JSM read from before the run that linked a service cannot hold what
// that run created. Planned from it, as plan --only pagerduty does after a
// run, the service is not created a second time: the plan asks for a new
// JSM read, and a plan from one links the service.
func TestAJSMReadOlderThanALinkIsNotPlannedFrom(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	r := m.apply(m.plan())
	if create := entry(t, r, "services/PSVC1"); create.State != review.Done {
		t.Fatalf("the create: %+v", create)
	}

	old := m.planOnlyPagerDuty()
	if got := planned(old); !slices.Equal(got, []string{"services/PSVC1 manual"}) || old.Calls != 0 || old.Blockers != 1 ||
		!slices.Contains(noted(old, "PSVC1"), "blocker jsm_read_older_than_link") {
		t.Errorf("the plan from the old JSM read: %v, %d calls, %d blockers, %v", got, old.Calls, old.Blockers, noted(old, "PSVC1"))
	}
	fresh := m.plan()
	if got := planned(fresh); !slices.Equal(got, []string{"services/PSVC1 map"}) || fresh.Calls != 0 || fresh.Blockers != 0 {
		t.Errorf("the plan from a new JSM read: %v, %d calls, %d blockers, %v", got, fresh.Calls, fresh.Blockers, noted(fresh, "PSVC1"))
	}
	if len(m.site.services) != 1 || len(m.site.inputs) != 1 {
		t.Errorf("the site: %v, %d creates", m.site.services, len(m.site.inputs))
	}
}

// An owner the site reports without naming its team is an owner to the plan
// as it is to the run. Read as none, the owner call of a service a run
// created would be planned at every plan and declined at every run.
func TestAnOwnerTheSiteDoesNotNameIsAnOwnerToThePlan(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.apply(m.plan())
	m.site.ownerUnnamed = true
	next := m.plan()
	if got := planned(next); !slices.Equal(got, []string{"services/PSVC1 map"}) || next.Calls != 0 {
		t.Errorf("the plan: %v, %d calls, %v", got, next.Calls, noted(next, "PSVC1"))
	}
}
