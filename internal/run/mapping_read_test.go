package run_test

import (
	"context"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// A plan can be built from a JSM read that is older than a link: plan
// --only pagerduty takes the latest JSM read there is, and after a run that
// is one from before the run. The object the run made is not in it, and a
// step that took that for an object that is gone would make it a second
// time. So a link names the JSM read its run compares with, and a read up
// to that one is known to be too old to hold what the run made.
func TestALinkNamesTheJSMReadOfTheRunThatWroteIt(t *testing.T) {
	ctx := context.Background()
	w := newWorkspace(t)
	s := newStep("teams", &remote{objects: map[string]int{}})
	s.plan = teamsPlan("T1")
	e := w.engine(s)
	v := w.plan(e).Version
	// The same plan made again leaves a newer JSM read behind, and the run
	// compares with that one, not with the read its plan was built from.
	if again := w.plan(e); !again.Unchanged {
		t.Fatalf("the second plan is a new version: %+v", again.Version)
	}
	created := w.apply(e, v)
	if created.Record.State != review.Completed || created.Info.JSMRead <= v.JSMRead {
		t.Fatalf("the run is %s and compares with read %d; its plan was built from read %d", created.Record.State, created.Info.JSMRead, v.JSMRead)
	}

	var link run.Mapping
	links := 0
	s.plan = func(in run.PlanInput) (run.Planned, error) {
		links = in.Mappings.Len()
		for l := range in.Mappings.All() {
			link = l
		}
		return teamsPlan("T1")(in)
	}
	mapped := w.plan(e).Version
	if links != 1 || link.Item != "teams/T1" || link.NewerThanJSMRead != created.Info.JSMRead {
		t.Fatalf("the link a create wrote: %+v of %d, want the read of its run, %d", link, links, created.Info.JSMRead)
	}
	// The read of the plan that now maps the team was made after the run:
	// it has a higher ID, so it is not taken for one from before the link.
	if mapped.JSMRead <= link.NewerThanJSMRead {
		t.Fatalf("the plan after the run was built from read %d, and the link is newer than read %d", mapped.JSMRead, link.NewerThanJSMRead)
	}

	// A run that writes the link again, with a map, is the one it names
	// from then on. That a run once made the object is kept beside it.
	if mapped.Plan.Items[0].Action != review.Map {
		t.Fatalf("the next plan has %+v", mapped.Plan.Items)
	}
	again := w.apply(e, mapped)
	if again.Record.State != review.Completed || again.Info.JSMRead <= created.Info.JSMRead {
		t.Fatalf("the second run is %s and compares with read %d, the first with %d", again.Record.State, again.Info.JSMRead, created.Info.JSMRead)
	}
	w.plan(e)
	if links != 1 || link.NewerThanJSMRead != again.Info.JSMRead || !link.Called {
		t.Errorf("the link after a run that mapped it: %+v, want the read of that run, %d", link, again.Info.JSMRead)
	}

	// The store refuses to drop a run that a link names, and nothing drops
	// a run, so only a state.db changed from outside has a link without
	// its run. It is still a link, which keeps the next plan from making
	// the team again, and no read is known to be older than it.
	conn, err := w.st.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`PRAGMA foreign_keys = OFF`, `DELETE FROM runs`, `PRAGMA foreign_keys = ON`} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	last := w.plan(e).Version
	if links != 1 || link.JSM.ID != "jsm-teams/T1" || link.NewerThanJSMRead != 0 {
		t.Errorf("the link whose run is gone: %+v of %d, want it kept with read 0", link, links)
	}
	if last.Plan.Items[0].Action != review.Map {
		t.Errorf("the plan from a link whose run is gone: %+v", last.Plan.Items)
	}
}
