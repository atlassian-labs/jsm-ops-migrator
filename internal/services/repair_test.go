package services

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// unfinished is a migration whose run created the service of checkout and
// left it without its owner: the owner call was lost before it took effect,
// and the operator skipped it on resume once the site showed no owner.
func unfinished(t *testing.T) *migration {
	t.Helper()
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.dropOwner = true
	if owner := entry(t, m.apply(m.plan()), "services/owner/PSVC1"); owner.State != review.Unknown {
		t.Fatalf("the owner after the run: %+v", owner)
	}
	m.site.dropOwner = false
	// A create can be skipped only once it is old enough for a lookup to be
	// believed.
	m.engine.Now = func() time.Time { return clock.Add(time.Hour) }
	res, err := m.engine.Resume(context.Background(), "services/owner/PSVC1")
	if err != nil {
		t.Fatal(err)
	}
	if owner := entry(t, res.Record, "services/owner/PSVC1"); owner.State != review.Failed || !slices.Equal(codes(owner), []string{"manual_task create_skipped"}) {
		t.Fatalf("the owner after the skip: %+v", owner)
	}
	if len(m.site.services) != 1 || m.site.services[0].owner != "" {
		t.Fatalf("the site: %+v", m.site.services)
	}
	return m
}

func TestAnOwnerLeftUnfinishedIsSetByTheNextPlan(t *testing.T) {
	m := unfinished(t)
	v := m.plan()
	if got, want := planned(v), []string{"services/PSVC1 map", "services/owner/PSVC1 create"}; !slices.Equal(got, want) || v.Calls != 1 || v.Blockers != 0 {
		t.Fatalf("the next plan: %v with %d calls and %d blockers, want %v", got, v.Calls, v.Blockers, want)
	}
	sent := m.site.owners
	r := m.apply(v)
	owner := entry(t, r, "services/owner/PSVC1")
	if owner.State != review.Done || owner.JSM == nil || *owner.JSM != (review.Ref{Type: refTeam, ID: "team-1"}) || owner.Status != 200 || len(owner.Messages) != 0 {
		t.Errorf("the owner: %+v", owner)
	}
	if len(m.site.services) != 1 || m.site.services[0].owner != opsTeamARI(1) || len(m.site.inputs) != 1 || m.site.owners != sent+1 {
		t.Errorf("the site: %+v after %d creates and %d owner calls", m.site.services, len(m.site.inputs), m.site.owners-sent)
	}
	// The plan after that has no call to make, and nothing to say about the
	// service.
	again := m.plan()
	if got := planned(again); !slices.Equal(got, []string{"services/PSVC1 map"}) || again.Calls != 0 || len(noted(again, "PSVC1")) != 0 {
		t.Errorf("the plan after that: %v with %d calls, and it says %v about the service", got, again.Calls, noted(again, "PSVC1"))
	}
}

func TestAServiceAnEarlierRunCreatedIsNotRolledBack(t *testing.T) {
	m := unfinished(t)
	m.site.refuseOwner = "The Opsgenie team must exist on the same site as the service."
	r := m.apply(m.plan())
	owner := entry(t, r, "services/owner/PSVC1")
	if owner.State != review.Failed || owner.JSM != nil || !slices.Equal(codes(owner), []string{"manual_task owner_not_made", "warning call_failed"}) {
		t.Errorf("the owner: %+v", owner)
	}
	if text := fmt.Sprint(owner.Messages); !strings.Contains(text, serviceARI(101)) || !strings.Contains(text, "must exist on the same site") {
		t.Errorf("the task does not name the service and the reason: %s", text)
	}
	// No delete reached the site, so the service is there as it was.
	if m.site.deletes != 0 || len(m.site.services) != 1 || m.site.services[0].id != serviceARI(101) || m.site.services[0].owner != "" {
		t.Fatalf("the service was not left as it is: %+v after %d deletes", m.site.services, m.site.deletes)
	}
	// The run that only linked the service does not make it someone else's.
	m.site.refuseOwner = ""
	if got, want := planned(m.plan()), []string{"services/PSVC1 map", "services/owner/PSVC1 create"}; !slices.Equal(got, want) {
		t.Errorf("the plan after a refused owner: %v, want %v", got, want)
	}
}

// The owner call of a service an earlier run created may have been sent
// before, and the plan's read can be older than what happened to the service
// since. So the run looks at the service first, and sends the call only to a
// service that still has no owner.
func TestAnEarlierRunsServiceIsLookedAtBeforeItsOwnerIsSet(t *testing.T) {
	for _, c := range []struct {
		name string
		// since is what happens to the service between the plan and the run.
		since func(m *migration)
		// stopped ends the run for good while the service is read, as the
		// operator's second Ctrl+C does.
		stopped bool
		state   review.EntryState
		codes   []string
		// says is what the entry's messages hold, and never what they do not.
		says, never string
		// after is the plan after the run with what it says about the
		// service, for the cases in which that plan reads what the run saw.
		after, notes []string
	}{
		{
			name:  "its team owns it by now",
			since: func(m *migration) { m.site.services[0].owner = opsTeamARI(1) },
			state: review.Done, codes: []string{"information owner_present"}, says: "nothing was sent",
			after: []string{"services/PSVC1 map"},
		},
		{
			name:  "another team owns it by now",
			since: func(m *migration) { m.site.services[0].owner = opsTeamARI(7) },
			state: review.Declined, codes: []string{"manual_task owner_taken"}, says: "Another team owns JSM service " + review.Quote(serviceARI(101)),
			after: []string{"services/PSVC1 map"}, notes: []string{"information owner_differs"},
		},
		{
			// The owner is the planned team, and the site does not say so:
			// the run cannot tell, and neither sends the call nor says that
			// the team is another one.
			name: "a team the site does not name owns it by now",
			since: func(m *migration) {
				m.site.services[0].owner, m.site.ownerUnnamed = opsTeamARI(1), true
			},
			state: review.Declined, codes: []string{"manual_task owner_taken"}, says: "does not name", never: "Another team",
		},
		{
			// The plan after this run creates the service again. Made while
			// the site has a service of the name, it would link that one, so
			// the run's text promises no create.
			name:  "the site no longer has it",
			since: func(m *migration) { m.site.services = nil },
			state: review.Declined, codes: []string{"information service_gone"}, says: "no longer has the JSM service", never: "creates",
			after: []string{"services/PSVC1 create", "services/owner/PSVC1 create"}, notes: []string{"information linked_service_gone"},
		},
		{
			name:  "it cannot be read",
			since: func(m *migration) { m.site.failRead = true },
			state: review.Failed, codes: []string{"warning call_failed"}, says: "reading the service before its owner is set",
			after: []string{"services/PSVC1 map", "services/owner/PSVC1 create"},
		},
		{
			// The failure keeps the class of its cause: a credential that the
			// site refuses is a blocker, where a read that failed once is a
			// warning.
			name:  "the credential may not read it",
			since: func(m *migration) { m.site.forbidRead = true },
			state: review.Failed, codes: []string{"blocker call_failed"}, says: "reading the service before its owner is set",
			after: []string{"services/PSVC1 map", "services/owner/PSVC1 create"},
		},
		{
			// The read fails because the run was stopped. Nothing was sent, so
			// the item is not held as a call that may have taken effect, and
			// the run is not left unfinished for it.
			name:    "the run is stopped while it is read",
			since:   func(m *migration) { m.site.failRead = true },
			stopped: true,
			state:   review.Declined, codes: []string{"information owner_not_sent"}, says: "was stopped while the JSM service was read",
			after: []string{"services/PSVC1 map", "services/owner/PSVC1 create"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := unfinished(t)
			v := m.plan()
			if got, want := planned(v), []string{"services/PSVC1 map", "services/owner/PSVC1 create"}; !slices.Equal(got, want) {
				t.Fatalf("the plan: %v, want %v", got, want)
			}
			c.since(m)
			sent, before := m.site.owners, fmt.Sprintf("%+v", m.site.services)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			if c.stopped {
				m.site.onRead = stop
			}

			owner := entry(t, m.applyIn(ctx, v), "services/owner/PSVC1")
			if owner.State != c.state || !slices.Equal(codes(owner), c.codes) || owner.Status != 0 {
				t.Errorf("the owner: %+v, want it %s with %v", owner, c.state, c.codes)
			}
			// Only an owner that is in place links the service to its team.
			if c.state != review.Done && owner.JSM != nil {
				t.Errorf("the owner's team: %+v, want none", owner.JSM)
			}
			if c.state == review.Done && (owner.JSM == nil || *owner.JSM != (review.Ref{Type: refTeam, ID: "team-1"})) {
				t.Errorf("the owner's team: %+v, want team-1", owner.JSM)
			}
			if text := fmt.Sprint(owner.Messages); !strings.Contains(text, c.says) || (c.never != "" && strings.Contains(text, c.never)) {
				t.Errorf("the owner's messages: %s", text)
			}
			if got := fmt.Sprintf("%+v", m.site.services); m.site.owners != sent || m.site.deletes != 0 || len(m.site.inputs) != 1 || got != before {
				t.Errorf("the run sent %d owner calls, %d deletes and %d creates, and the site's services are %s, were %s",
					m.site.owners-sent, m.site.deletes, len(m.site.inputs)-1, got, before)
			}
			if c.after == nil {
				return
			}
			again := m.plan()
			if got, notes := planned(again), noted(again, "PSVC1"); !slices.Equal(got, c.after) || !slices.Equal(notes, c.notes) {
				t.Errorf("the plan after the run: %v, and it says %v about the service; want %v and %v", got, notes, c.after, c.notes)
			}
		})
	}
}

// A plan made from an older JSM read, as plan --only pagerduty makes it,
// plans the owner call of a service that has got its owner since. The run
// finds the owner in place, and sends nothing.
func TestAnOwnerPlannedFromAnOlderReadIsFoundInPlace(t *testing.T) {
	m := unfinished(t)
	if owner := entry(t, m.apply(m.plan()), "services/owner/PSVC1"); owner.State != review.Done || m.site.services[0].owner != opsTeamARI(1) {
		t.Fatalf("the owner: %+v; the site: %+v", owner, m.site.services)
	}
	sent := m.site.owners

	ctx := context.Background()
	source, err := m.engine.Read(ctx, review.PagerDuty)
	if err != nil {
		t.Fatal(err)
	}
	older, err := m.engine.LatestRead(ctx, review.JSM)
	if err != nil || older == nil {
		t.Fatalf("no JSM read to reuse: %v", err)
	}
	res, err := m.engine.Plan(ctx, source, older)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := planned(res.Version), []string{"services/PSVC1 map", "services/owner/PSVC1 create"}; !slices.Equal(got, want) {
		t.Fatalf("the plan from the older read: %v, want %v", got, want)
	}
	owner := entry(t, m.apply(res.Version), "services/owner/PSVC1")
	if owner.State != review.Done || owner.JSM == nil || *owner.JSM != (review.Ref{Type: refTeam, ID: "team-1"}) ||
		!slices.Equal(codes(owner), []string{"information owner_present"}) {
		t.Errorf("the owner: %+v", owner)
	}
	if m.site.owners != sent || m.site.deletes != 0 || m.site.services[0].owner != opsTeamARI(1) {
		t.Errorf("the run sent %d owner calls and %d deletes; the site: %+v", m.site.owners-sent, m.site.deletes, m.site.services)
	}
}

// An owner call that was lost while another team came to own the service
// did not take effect, and the lookup says so: the operator can skip the
// item, and the run ends with the service as that team has it.
func TestAnOwnerCallLostToAServiceAnotherTeamOwnsCanBeSkipped(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.ownAtCreate, m.site.dropOwner = opsTeamARI(7), true
	if owner := entry(t, m.apply(m.plan()), "services/owner/PSVC1"); owner.State != review.Unknown {
		t.Fatalf("the owner after the run: %+v", owner)
	}
	m.engine.Now = func() time.Time { return clock.Add(time.Hour) }
	res, err := m.engine.Resume(context.Background(), "services/owner/PSVC1")
	if err != nil {
		t.Fatal(err)
	}
	if owner := entry(t, res.Record, "services/owner/PSVC1"); owner.State != review.Failed || !slices.Equal(codes(owner), []string{"manual_task create_skipped"}) ||
		res.Record.State != review.Completed {
		t.Fatalf("the owner after the skip: %+v; the run is %s", owner, res.Record.State)
	}
	if len(m.site.services) != 1 || m.site.services[0].owner != opsTeamARI(7) || m.site.deletes != 0 || len(m.site.inputs) != 1 {
		t.Errorf("the site: %+v after %d deletes and %d creates", m.site.services, m.site.deletes, len(m.site.inputs))
	}
	// The next plan leaves the service with the owner it has, and says so.
	v := m.plan()
	if got, notes := planned(v), noted(v, "PSVC1"); !slices.Equal(got, []string{"services/PSVC1 map"}) || !slices.Equal(notes, []string{"information owner_differs"}) {
		t.Errorf("the next plan: %v, and it says %v about the service", got, notes)
	}
}

// An owner call that took effect before its answer was lost cannot be told
// from someone else's choice while the site says that the service has an
// owner and does not name the team. The lookup cannot tell, the operator
// reads why, and nothing is done to the service. Once the site names the
// team, a resume finds what the call did.
func TestALostOwnerCallWaitsWithAReasonWhileTheSiteDoesNotNameTheOwner(t *testing.T) {
	m := newMigration(t)
	m.pagerDuty(checkout)
	m.site.loseOwner, m.site.ownerUnnamed = true, true
	waits := func(when string, owner review.Entry) {
		t.Helper()
		if owner.State != review.Unknown || owner.JSM != nil || !slices.Contains(codes(owner), "manual_task outcome_unknown") {
			t.Errorf("the owner %s: %+v", when, owner)
		}
		if text := fmt.Sprint(owner.Messages); !strings.Contains(text, "JSM service "+review.Quote(serviceARI(101))+" has an owner team and does not name it") {
			t.Errorf("the owner's task %s does not say why the lookup cannot tell: %s", when, text)
		}
		if len(m.site.services) != 1 || m.site.services[0].owner != opsTeamARI(1) || m.site.owners != 1 || m.site.deletes != 0 {
			t.Errorf("the site %s: %+v after %d owner calls and %d deletes", when, m.site.services, m.site.owners, m.site.deletes)
		}
	}
	waits("after the run", entry(t, m.apply(m.plan()), "services/owner/PSVC1"))

	// A skip needs a lookup that finds no owner, so the item waits on.
	m.engine.Now = func() time.Time { return clock.Add(time.Hour) }
	res, err := m.engine.Resume(context.Background(), "services/owner/PSVC1")
	if err != nil {
		t.Fatal(err)
	}
	waits("after a resume that would skip it", entry(t, res.Record, "services/owner/PSVC1"))

	m.site.ownerUnnamed = false
	if res, err = m.engine.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	owner := entry(t, res.Record, "services/owner/PSVC1")
	if owner.State != review.Done || owner.JSM == nil || *owner.JSM != (review.Ref{Type: refTeam, ID: "team-1"}) ||
		!slices.Equal(codes(owner), []string{"information outcome_found"}) || res.Record.State != review.Completed {
		t.Errorf("the owner once the site names its team: %+v; the run is %s", owner, res.Record.State)
	}
	if m.site.owners != 1 || m.site.deletes != 0 {
		t.Errorf("the site received %d owner calls and %d deletes", m.site.owners, m.site.deletes)
	}
}

// The plan sets the owner of a linked service only where a run's create made
// the service, which the engine tells from a create that ended with it. So a
// lookup must never end a create with a service it found by its name: that
// service may be someone else's, and would get this owner.
func TestALookupNeverEndsACreateWithAServiceItFoundByItsName(t *testing.T) {
	for name, form := range map[string]func(m *migration){
		"the answer was lost after the create took effect": func(m *migration) { m.site.loseCreate = true },
		"the create was lost and someone made a service of the name": func(m *migration) {
			m.site.dropCreate = true
			m.site.services = append(m.site.services, &siteEntry{id: serviceARI(900), name: "Checkout API"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMigration(t)
			m.pagerDuty(checkout)
			v := m.plan()
			form(m)
			// The site has one service of the name that the plan's read did
			// not hold, each time the engine looks the create up: at once,
			// and at every resume.
			at := clock
			m.engine.Now = func() time.Time { return at }
			r := m.apply(v)
			for i, when := range []string{"after the run", "after a resume", "after a later resume"} {
				if i > 0 {
					at = at.Add(time.Hour)
					res, err := m.engine.Resume(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					r = res.Record
				}
				if create := entry(t, r, "services/PSVC1"); create.State != review.Unknown || create.JSM != nil {
					t.Errorf("the create %s: %+v", when, create)
				}
				if owner := entry(t, r, "services/owner/PSVC1"); owner.State != review.Pending {
					t.Errorf("the owner %s: %+v", when, owner)
				}
				if len(m.site.services) != 1 || m.site.services[0].owner != "" || m.site.owners != 0 || m.site.deletes != 0 || len(m.site.inputs) != 1 {
					t.Errorf("the site %s: %+v after %d owner calls, %d deletes and %d creates",
						when, m.site.services, m.site.owners, m.site.deletes, len(m.site.inputs))
				}
			}
		})
	}
}
