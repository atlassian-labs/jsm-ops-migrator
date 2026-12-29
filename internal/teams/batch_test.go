package teams

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
)

// Map both users so the real team step can act on the batch result the
// engine supplies, including when it rebuilds that result from the journal.
func (u userList) Plan(context.Context, run.PlanInput) (run.Planned, error) {
	var p run.Planned
	for _, id := range u {
		p.Items = append(p.Items, review.Item{
			Key: userKey(id), Action: review.Map, Summary: "Link the user",
			PagerDuty: &review.Ref{Type: userKind, ID: id},
			JSM:       &review.Ref{Type: userKind, ID: "acc-" + id},
		})
	}
	return p, nil
}

func (userList) Apply(context.Context, review.Item, run.Results) (run.Outcome, error) {
	return run.Outcome{}, errors.New("a user mapping makes no call")
}

func (userList) Lookup(context.Context, review.Item, run.Results, *discover.Snapshot) (run.Lookup, error) {
	return run.Lookup{}, errors.New("a user mapping needs no lookup")
}

func (w *world) applyTeams(pause <-chan struct{}) review.Run {
	t := w.t
	t.Helper()
	ctx := t.Context()
	ws, err := store.OpenWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, ws, testkit.NewMemoryKeyProvider(), store.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	e := run.Engine{
		Store: st, Workspace: ws, Steps: []run.Step{w.users, w.step}, Interrupted: pause,
		Accounts: map[review.Side]review.MigrationAccount{
			review.PagerDuty: {ID: "example.pagerduty.com"},
			review.JSM:       {ID: "cloud-1", OrgID: "org-1"},
		},
	}
	pd, err := e.Read(ctx, review.PagerDuty)
	if err != nil {
		t.Fatal(err)
	}
	target, err := e.Read(ctx, review.JSM)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := e.Plan(ctx, pd, target)
	if err != nil {
		t.Fatal(err)
	}
	v := plan.Version
	c := review.Confirmation{PlanVersion: v.Version, PlanHash: v.Hash, Via: review.ViaFile, AccountID: operator, At: time.Now()}
	for _, m := range v.Plan.Messages {
		if m.Class == messages.Warning {
			c.Accepted = append(c.Accepted, review.Accepted{ID: m.ID(), Reason: "expected"})
		}
	}
	res, err := e.Apply(ctx, v, c)
	if err != nil {
		t.Fatal(err)
	}
	if pause != nil {
		if res.Record.State != review.Paused {
			t.Fatalf("expected to pause before Operations: %+v", res.Record)
		}
		e.Interrupted = nil
		res, err = e.Resume(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}
	if res.Record.State != review.Completed {
		t.Fatalf("unfinished run: %+v", res.Record)
	}
	return res.Record
}

// A 200 with errors fails the batch. The manager might still have been
// accepted and need another read, even when the run paused after the add.
func TestMemberBatchResults(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		partial, pause bool
	}{
		{"permission denied", http.StatusForbidden, false, false},
		{"all refused", http.StatusOK, false, true},
		{"manager added", http.StatusOK, true, false},
		{"manager added before pause", http.StatusOK, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.pdTeams([]map[string]any{{"id": "T1", "name": "Platform"}}, map[string][]string{"T1": {"P1:manager", "P2"}})
			w.site.Answer(http.MethodPost, w.site.TeamsPath("/teams"), http.StatusCreated, map[string]string{"teamId": "uuid-1"})
			path := w.site.TeamsPath("/teams/uuid-1/members")
			w.site.List(http.MethodPost, path, "results", memberRows(operator))
			var pause chan struct{}
			if tc.pause {
				pause = make(chan struct{})
			}
			w.site.AnswerWith(http.MethodPost, path+"/add", func(url.Values) (int, any) {
				if pause != nil {
					close(pause)
				}
				// A second read would make the manager visible even after refusal.
				// Only the partial case should reach it.
				w.site.Fail(http.MethodPost, path, memberPage(operator))
				w.site.List(http.MethodPost, path, "results", memberRows(operator, "acc-P1"))
				refused := map[string]string{"code": "NOPE"}
				if tc.partial {
					return tc.status, map[string]any{"members": memberRows("acc-P1"), "errors": []any{refused}}
				}
				return tc.status, map[string]any{"members": []any{}, "errors": []any{refused, refused}}
			})
			enable := w.site.OpsPath("/v1/teams/uuid-1/enable-ops")
			w.site.Answer(http.MethodPost, enable, http.StatusAccepted, map[string]string{"requestId": "req-1"})
			w.site.Answer(http.MethodGet, w.site.OpsPath("/v1/teams/uuid-1/requests/req-1"), http.StatusOK, map[string]string{"status": "successful"})
			record := w.applyTeams(pause)
			var adds, reads, enables int
			for _, r := range w.site.Requests() {
				switch r.Path {
				case path + "/add":
					adds++
				case path:
					if adds > 0 {
						reads++
					}
				case enable:
					enables++
					if string(r.Body) != `{"adminAccountIds":["acc-P1"]}` {
						t.Errorf("admins: %s", r.Body)
					}
				}
			}
			wantReads, wantEnables, state := 1, 0, review.Declined
			if tc.partial {
				wantReads, wantEnables, state = 2, 1, review.Done
			}
			if adds != 1 || reads != wantReads || enables != wantEnables {
				t.Errorf("adds=%d post-add reads=%d enables=%d", adds, reads, enables)
			}
			if len(record.Entries) != 5 {
				t.Fatalf("unexpected entries: %+v", record.Entries)
			}
			batch, ops := record.Entries[3], record.Entries[4]
			if batch.State != review.Failed || batch.JSM != nil || ops.State != state {
				t.Errorf("unexpected batch or Operations result: %+v, %+v", batch, ops)
			}
			code := "call_failed"
			if tc.partial {
				code = "call_partial"
			}
			if len(batch.Messages) != 1 || batch.Messages[0].Code != code {
				t.Errorf("want %s, got %+v", code, batch.Messages)
			}
		})
	}
}
