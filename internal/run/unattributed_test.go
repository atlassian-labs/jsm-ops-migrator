package run_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// sameName is what a step's lookup says when the site has objects like the
// one its create makes, and nothing ties one of them to the create.
const sameName = "JSM has a team of this name that the plan's read did not hold, and only the name ties it to this create. " +
	"If this run made it, delete it in JSM before you plan again."

// unattributed is what such a lookup answers.
var unattributed = run.Lookup{Outcome: run.LookupUnattributed, Note: sameName}

// brokenLookups is a step whose lookups can fail: the lookup of an item in
// fail returns the error, beside whatever the step's lookup answers.
type brokenLookups struct {
	run.Step
	fail map[string]error
}

func (s *brokenLookups) Lookup(ctx context.Context, it review.Item, deps run.Results, jsm *discover.Snapshot) (run.Lookup, error) {
	found, err := s.Step.Lookup(ctx, it, deps, jsm)
	if err == nil {
		err = s.fail[it.Key]
	}
	return found, err
}

// skipOffer is what the entry of a create says when its lookup cannot
// attribute and the operator may skip it once the create is old enough.
func skipOffer(key string, from time.Time) string {
	return fmt.Sprintf("The lookup found objects in JSM that match this create and cannot tell whether the create made one of them. "+
		"To end the item without a link and leave those objects to a new plan, pass item key %q to "+
		"'jsm-ops-migrator resume --skip-create' after %s. The skip looks the create up again. If it then finds no matching object, "+
		"it is recorded as the skip of a create that you verified made no object, so verify that in JSM first.", key, asMessageTime(from))
}

// skipRefused is what the entry says when the operator asked for the skip
// and the lookup of that resume did not allow it.
const skipRefused = "Skipping requires a lookup that finds no matching object, or one that finds matching objects and cannot " +
	"tell whether the create made one of them."

// entryOf is the record's entry for key, with its codes and texts joined.
func entryOf(t *testing.T, r review.Run, key string) (en review.Entry, codes, text string) {
	t.Helper()
	for _, e := range r.Entries {
		if e.Key != key {
			continue
		}
		for _, m := range e.Messages {
			codes += string(m.Class) + " " + m.Code + "; "
			text += m.Text + " "
		}
		return e, codes, text
	}
	t.Fatalf("the record has no entry for %s", key)
	return en, codes, text
}

// links is how many links state.db holds for PagerDuty team id.
func (w *workspace) links(id string) int {
	w.t.Helper()
	var n int
	if err := w.st.DB().QueryRow(`SELECT count(*) FROM mappings WHERE pagerduty_id = ?`, id).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// The site has an object like the one a create makes, and nothing says
// whether the create made it: someone else can have made one of that name.
// Taken for the create's, their object would be linked and changed. Taken
// for a miss, the record would say that the operator verified that nothing
// was made. So the create stays unknown, with the step's reason, until the
// operator skips it, under the checks of every skip, and the skip is
// recorded as what it is.
func TestACreateTheLookupCannotAttributeEndsByTheOperatorsSkip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := newStep("teams", r)
	teams.plan = teamsPlan("T1", "T2")
	const key, other = "teams/T1", "teams/T2"
	teams.errs[key] = httperr.ErrUnknownOutcome
	teams.found[key] = unattributed
	e := w.engine(teams)
	res := w.apply(e, w.plan(e).Version)

	// The lookup worked, so its reason is not reported as a failure.
	en, codes, text := entryOf(t, res.Record, key)
	if res.Info.State != review.Interrupted || en.State != review.Unknown || en.JSM != nil ||
		codes != "manual_task outcome_unknown; information create_without_receipt; " {
		t.Fatalf("apply: run %s, entry %+v", res.Info.State, en)
	}
	if !strings.Contains(text, "Resume looks it up again. "+sameName) || strings.Contains(text, "The lookup failed") {
		t.Errorf("apply does not give the lookup's reason as the step's: %s", text)
	}

	// Resume keeps it unknown, and says that the skip is open and from when.
	skippable := asMessageTime(now.Add(run.ResendAfter))
	offer := skipOffer(key, now.Add(run.ResendAfter))
	for range 2 {
		w.reopen()
		e = w.engine(teams)
		res = w.resume(e)
		en, codes, text = entryOf(t, res.Record, key)
		if res.Info.State != review.Interrupted || en.State != review.Unknown || en.JSM != nil ||
			codes != "manual_task outcome_unknown; information create_without_receipt; " {
			t.Fatalf("resume without the skip: run %s, entry %+v", res.Info.State, en)
		}
		if !strings.Contains(text, "the next resume looks it up again. "+sameName+" "+offer) || strings.Contains(text, "The lookup failed") {
			t.Errorf("resume without the skip does not give the reason and the offer: %s", text)
		}
	}

	// A lookup this soon can miss what the create made, whatever it found.
	w.wait(run.ResendAfter - time.Second)
	if _, err := e.Resume(ctx, key); messagesExit(err) != messages.ExitValidationFailed ||
		!strings.Contains(err.Error(), "wait until "+skippable+" before skipping create") {
		t.Fatalf("the skip before the create had time to appear: %v", err)
	}
	if en, _, _ := entryOf(t, w.resume(e).Record, key); en.State != review.Unknown {
		t.Fatalf("after the refused skip the entry is %+v", en)
	}

	w.wait(time.Second)
	res, err := e.Resume(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	en, codes, text = entryOf(t, res.Record, key)
	if res.Info.State != review.Completed || res.Info.Failed != 1 || en.State != review.Failed || en.JSM != nil || en.Attempts != 1 ||
		codes != "manual_task create_skipped_unattributed; " {
		t.Fatalf("the skip: run %s with %d failed, entry %+v", res.Info.State, res.Info.Failed, en)
	}
	// Nobody verified that nothing was made, and the record does not say so.
	// The objects are left to a plan that reads JSM again: the latest JSM
	// read is from before the run, and a plan from it is blocked.
	if !strings.Contains(text, sameName+" Plan again so that JSM is read again, without --only or with --only jsm: only a plan built "+
		"from a new JSM read accounts for the objects the site has. Until then, a plan that reuses an earlier JSM read has a blocker "+
		"for this create.") ||
		strings.Contains(text, "verified") || strings.Contains(text, "The lookup failed") {
		t.Errorf("the skipped entry: %s", text)
	}
	if n := w.links("T1"); n != 0 {
		t.Errorf("the skipped create left %d links", n)
	}
	once(t, r, key, other)

	// Without a link the next plan, from a new JSM read, decides about the
	// team anew.
	w.reopen()
	e = w.engine(teams)
	if next := w.plan(e).Version; next.Calls != 1 || next.Blockers != 0 || next.Plan.Items[0].Key != key || next.Plan.Items[0].Action != review.Create {
		t.Fatalf("the next plan: %d blockers, %+v", next.Blockers, next.Plan.Items)
	}
}

// asMessageTime is t as the engine's messages name a time.
func asMessageTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// A create with a receipt was made, so its object exists and is to be
// found: the skip stays refused, and the entry does not offer it. The
// lookup's reason is still the step's, also where the create answered
// without naming its object.
func TestAnAcknowledgedCreateTheLookupCannotAttributeIsNeverSkipped(t *testing.T) {
	t.Parallel()
	const key = "teams/T1"
	for name, tc := range map[string]struct {
		callErr error
		// applied and resumed are the entry's codes after each command. The
		// receipt is the code of the first, or the status the journal kept.
		applied, resumed string
	}{
		"the create named no object": {nil, "manual_task object_unidentified; ",
			"manual_task outcome_unknown; information create_acknowledged; "},
		"the answer was a 201 that could not be read": {fmt.Errorf("team response: %w", &httperr.Error{
			Method: "POST", Family: "jsm-ops", Path: "/v1/teams", Status: 201,
			Kind: httperr.ErrUnknownOutcome, Cause: errors.New("could not decode the response"),
		}), "manual_task outcome_unknown; ", "manual_task outcome_unknown; "},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			w := newWorkspace(t)
			r := &remote{objects: map[string]int{}}
			teams := &answerStep{fakeStep: newStep("teams", r), objects: map[string]*review.Ref{key: nil}, omitStatus: true}
			teams.plan = teamsPlan("T1")
			teams.found[key] = unattributed
			if tc.callErr != nil {
				teams.errs[key] = tc.callErr
			}
			e := w.engine(teams)
			res := w.apply(e, w.plan(e).Version)
			en, codes, text := entryOf(t, res.Record, key)
			if res.Info.State != review.Interrupted || en.State != review.Unknown || codes != tc.applied {
				t.Fatalf("apply: run %s, entry %+v", res.Info.State, en)
			}
			if !strings.Contains(text, sameName) || strings.Contains(text, "The lookup failed") {
				t.Errorf("apply does not give the lookup's reason as the step's: %s", text)
			}

			w.reopen()
			w.wait(run.ResendAfter)
			e = w.engine(teams)
			res = w.resume(e)
			en, codes, text = entryOf(t, res.Record, key)
			if res.Info.State != review.Interrupted || en.State != review.Unknown || codes != tc.resumed {
				t.Fatalf("resume: run %s, entry %+v", res.Info.State, en)
			}
			if !strings.Contains(text, sameName) || strings.Contains(text, "--skip-create") {
				t.Errorf("resume offers a skip that is refused, or gives no reason: %s", text)
			}
			if _, err := e.Resume(ctx, key); messagesExit(err) != messages.ExitValidationFailed ||
				!strings.Contains(err.Error(), "JSM acknowledged create") {
				t.Fatalf("skipping an acknowledged create: %v", err)
			}
			if n := w.links("T1"); n != 0 {
				t.Errorf("%d links were saved", n)
			}
			once(t, r, key)

			// It ends as before: by a lookup that can name its object.
			teams.found[key] = run.Lookup{Outcome: run.LookupFound, JSM: pdRef("jsm-team")}
			allDone(t, w.resume(e))
			once(t, r, key)
		})
	}
}

// The skip is for a create, which is never sent again. An update that
// matches what the lookup cannot attribute is unknown and nothing else: not
// a miss, after which it would be sent again, and not for the operator to
// skip.
func TestAnUpdateTheLookupCannotAttributeStaysUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := newStep("teams", r)
	teams.plan = teamUpdates("T1")
	const key = "teams/T1"
	teams.errs[key] = httperr.ErrUnknownOutcome
	teams.found[key] = unattributed
	e := w.engine(teams)
	res := w.apply(e, w.plan(e).Version)
	if en, _, text := entryOf(t, res.Record, key); res.Info.State != review.Interrupted || en.State != review.Unknown ||
		!strings.Contains(text, sameName) || strings.Contains(text, "The lookup failed") {
		t.Fatalf("apply: run %s, entry %+v", res.Info.State, en)
	}
	for range run.MaxAttempts + 1 {
		w.reopen()
		w.wait(run.ResendAfter)
		e = w.engine(teams)
		res = w.resume(e)
		en, codes, text := entryOf(t, res.Record, key)
		if res.Info.State != review.Interrupted || en.State != review.Unknown || en.Attempts != 1 || codes != "manual_task outcome_unknown; " {
			t.Fatalf("resume: run %s, entry %+v", res.Info.State, en)
		}
		if !strings.Contains(text, sameName) || strings.Contains(text, "--skip-create") || strings.Contains(text, "The lookup failed") {
			t.Errorf("resume: %s", text)
		}
		once(t, r, key)
	}
	if _, err := e.Resume(ctx, key); messagesExit(err) != messages.ExitValidationFailed ||
		!strings.Contains(err.Error(), "unresolved create") {
		t.Fatalf("skipping an update: %v", err)
	}
	once(t, r, key)
	teams.found[key] = run.Lookup{Outcome: run.LookupFound, JSM: pdRef("jsm-T1")}
	allDone(t, w.resume(e))
	once(t, r, key)
}

// Only a lookup that worked and found such objects opens the skip. One that
// failed says nothing about the site, whatever it returns beside its error,
// and one that cannot tell for another reason names nothing to leave to a
// new plan. Both leave the item unknown as they did, and a failure is still
// reported as one. The entry says what the skip requires as it now is: told
// to make the matching objects go away, an operator would change objects
// that may be someone else's.
func TestOnlyALookupThatFoundWhatItCannotAttributeOpensTheSkip(t *testing.T) {
	t.Parallel()
	const key = "teams/T1"
	const why = "The team list was cut short, so it does not say."
	for name, tc := range map[string]struct {
		found      run.Lookup
		lookErr    error
		atApply    string
		atResume   string
		notPrinted string
	}{
		"the lookup failed": {unattributed, errors.New("the team list could not be read"),
			"The lookup failed too: the team list could not be read.", "The lookup failed: the team list could not be read.", sameName},
		"the lookup could not tell": {run.Lookup{Note: why}, nil, why, why, "The lookup failed"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			w := newWorkspace(t)
			r := &remote{objects: map[string]int{}}
			inner := newStep("teams", r)
			inner.plan = teamsPlan("T1")
			inner.errs[key] = httperr.ErrUnknownOutcome
			inner.found[key] = tc.found
			teams := &brokenLookups{Step: inner, fail: map[string]error{}}
			if tc.lookErr != nil {
				teams.fail[key] = tc.lookErr
			}
			e := w.engine(teams)
			res := w.apply(e, w.plan(e).Version)
			if en, _, text := entryOf(t, res.Record, key); res.Info.State != review.Interrupted || en.State != review.Unknown ||
				!strings.Contains(text, tc.atApply) || strings.Contains(text, tc.notPrinted) {
				t.Fatalf("apply: run %s, entry %+v", res.Info.State, en)
			}

			w.reopen()
			w.wait(run.ResendAfter)
			e = w.engine(teams)
			res, err := e.Resume(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			en, codes, text := entryOf(t, res.Record, key)
			if res.Info.State != review.Interrupted || en.State != review.Unknown ||
				codes != "manual_task outcome_unknown; information create_without_receipt; " {
				t.Fatalf("the skip: run %s, entry %+v", res.Info.State, en)
			}
			if !strings.Contains(text, tc.atResume+" "+skipRefused) ||
				strings.Contains(text, tc.notPrinted) || strings.Contains(text, "pass item key") {
				t.Errorf("the refused skip: %s", text)
			}
			once(t, r, key)

			// The same request goes through once the lookup can say that
			// the site has objects like the create's.
			delete(teams.fail, key)
			inner.found[key] = unattributed
			res, err = e.Resume(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			if en, codes, _ := entryOf(t, res.Record, key); res.Info.State != review.Completed || en.State != review.Failed ||
				codes != "manual_task create_skipped_unattributed; " {
				t.Fatalf("the skip after a lookup that worked: run %s, entry %+v", res.Info.State, en)
			}
			if n := w.links("T1"); n != 0 {
				t.Errorf("%d links were saved", n)
			}
			once(t, r, key)
		})
	}
}

// A step can leave the reason out, and the entry still has to say what the
// skip is about: that objects match, and that they are left to a new plan.
func TestTheOfferSaysWhatTheLookupFoundWithoutTheStepsReason(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := newStep("teams", r)
	teams.plan = teamsPlan("T1")
	const key = "teams/T1"
	teams.errs[key] = httperr.ErrUnknownOutcome
	teams.found[key] = run.Lookup{Outcome: run.LookupUnattributed}
	e := w.engine(teams)
	w.apply(e, w.plan(e).Version)
	w.reopen()
	e = w.engine(teams)
	if _, _, text := entryOf(t, w.resume(e).Record, key); !strings.Contains(text, "the next resume looks it up again. "+skipOffer(key, now.Add(run.ResendAfter))) {
		t.Errorf("resume without the skip: %s", text)
	}
	w.wait(run.ResendAfter)
	res, err := e.Resume(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if en, codes, text := entryOf(t, res.Record, key); res.Info.State != review.Completed || en.State != review.Failed ||
		codes != "manual_task create_skipped_unattributed; " || !strings.Contains(text, "was not sent again. Plan again so that JSM is read again") {
		t.Fatalf("the skip: run %s, entry %+v", res.Info.State, en)
	}
	once(t, r, key)
}

// The skip is decided by the lookup of the resume that is given the key,
// not by the one that offered it. When the objects that matched are gone by
// then, renamed or deleted, the lookup misses, and the item ends as every
// skip after a miss does: on the operator's word that nothing was made. The
// offer says so, because nothing else asks the operator to check.
func TestASkipOfferedForObjectsThatAreGoneIsASkipAfterAMiss(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	teams := newStep("teams", r)
	teams.plan = teamsPlan("T1")
	const key = "teams/T1"
	teams.errs[key] = httperr.ErrUnknownOutcome
	teams.found[key] = unattributed
	e := w.engine(teams)
	w.apply(e, w.plan(e).Version)
	if _, _, text := entryOf(t, w.resume(e).Record, key); !strings.Contains(text, "If it then finds no matching object, it is recorded as "+
		"the skip of a create that you verified made no object, so verify that in JSM first.") {
		t.Fatalf("the offer does not say what a miss at the skip is recorded as: %s", text)
	}
	w.wait(run.ResendAfter)
	teams.found[key] = run.Lookup{Outcome: run.LookupNotFound}
	res, err := e.Resume(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if en, codes, text := entryOf(t, res.Record, key); res.Info.State != review.Completed || en.State != review.Failed ||
		codes != "manual_task create_skipped; " || !strings.Contains(text, "The operator verified no object was made in JSM") {
		t.Fatalf("the skip after the objects were gone: run %s, entry %+v", res.Info.State, en)
	}
	once(t, r, key)
}

// The journal of an older build can have lost the receipt of a create, so
// the skip of a create without that history is refused. Its entry must not
// offer what resume then refuses.
func TestTheSkipIsNotOfferedForACreateWithoutReceiptHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	const key = "teams/T1"
	teams := &answerStep{fakeStep: newStep("teams", r), omitStatus: true}
	teams.plan = teamsPlan("T1")
	teams.errs[key] = httperr.ErrUnknownOutcome
	teams.found[key] = unattributed
	e := w.engine(teams)
	res := w.apply(e, w.plan(e).Version)
	if res.Info.State != review.Interrupted {
		t.Fatalf("apply: %s", res.Info.State)
	}
	// As the earlier build left it: the messages that say whether the
	// create had a receipt are gone.
	if _, err := w.st.DB().ExecContext(ctx, `UPDATE journal SET messages = NULL WHERE run_id = ?`, res.Info.ID); err != nil {
		t.Fatal(err)
	}
	w.reopen()
	w.wait(run.ResendAfter)
	e = w.engine(teams)
	en, codes, text := entryOf(t, w.resume(e).Record, key)
	if en.State != review.Unknown || codes != "manual_task outcome_unknown; " || !strings.Contains(text, sameName) || strings.Contains(text, "--skip-create") {
		t.Errorf("the entry of a create without receipt history: %s%s", codes, text)
	}
	if _, err := e.Resume(ctx, key); messagesExit(err) != messages.ExitValidationFailed || !strings.Contains(err.Error(), "lacks the receipt history") {
		t.Fatalf("skipping without receipt history: %v", err)
	}
	once(t, r, key)
}

// A lookup that cannot attribute names no object of the call, whatever it
// returns beside its outcome: linked, an object that may be someone else's
// would be changed by the items that depend on the create. That holds in
// the three places a lookup is read: after a call that failed, when the run
// is resumed, and after a create that answered without naming its object.
func TestAnObjectBesideALookupThatCannotAttributeIsNeverLinked(t *testing.T) {
	t.Parallel()
	const key = "teams/T1"
	theirs := run.Lookup{Outcome: run.LookupUnattributed, Note: sameName, JSM: pdRef("jsm-someone-elses")}
	for name, tc := range map[string]struct {
		callErr error
		applied string
	}{
		"the call failed":            {httperr.ErrUnknownOutcome, "manual_task outcome_unknown; information create_without_receipt; "},
		"the create named no object": {nil, "manual_task object_unidentified; "},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			w := newWorkspace(t)
			r := &remote{objects: map[string]int{}}
			teams := &answerStep{fakeStep: newStep("teams", r), objects: map[string]*review.Ref{key: nil}, omitStatus: true}
			teams.plan = teamsPlan("T1")
			teams.found[key] = theirs
			if tc.callErr != nil {
				teams.errs[key] = tc.callErr
			}
			e := w.engine(teams)
			res := w.apply(e, w.plan(e).Version)
			if en, codes, _ := entryOf(t, res.Record, key); res.Info.State != review.Interrupted || en.State != review.Unknown || en.JSM != nil || codes != tc.applied {
				t.Fatalf("apply: run %s, entry %+v", res.Info.State, en)
			}
			w.reopen()
			w.wait(run.ResendAfter)
			e = w.engine(teams)
			res = w.resume(e)
			if en, _, _ := entryOf(t, res.Record, key); res.Info.State != review.Interrupted || en.State != review.Unknown || en.JSM != nil {
				t.Fatalf("resume: run %s, entry %+v", res.Info.State, en)
			}
			if tc.callErr != nil {
				// Without a receipt the skip ends the item, still without
				// the object.
				res, err := e.Resume(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				if en, codes, _ := entryOf(t, res.Record, key); res.Info.State != review.Completed || en.State != review.Failed || en.JSM != nil ||
					codes != "manual_task create_skipped_unattributed; " {
					t.Fatalf("the skip: run %s, entry %+v", res.Info.State, en)
				}
			}
			if n := w.links("T1"); n != 0 {
				t.Errorf("%d links were saved", n)
			}
			once(t, r, key)
		})
	}
}

// A lookup that failed is reported as one after a create that named no
// object too, without the reason it returned beside its error.
func TestALookupThatFailedAfterACreateThatNamedNoObjectIsReportedAsFailed(t *testing.T) {
	t.Parallel()
	const key = "teams/T1"
	w := newWorkspace(t)
	r := &remote{objects: map[string]int{}}
	inner := &answerStep{fakeStep: newStep("teams", r), objects: map[string]*review.Ref{key: nil}, omitStatus: true}
	inner.plan = teamsPlan("T1")
	inner.found[key] = unattributed
	e := w.engine(&brokenLookups{Step: inner, fail: map[string]error{key: errors.New("the team list could not be read")}})
	res := w.apply(e, w.plan(e).Version)
	en, codes, text := entryOf(t, res.Record, key)
	if res.Info.State != review.Interrupted || en.State != review.Unknown || codes != "manual_task object_unidentified; " {
		t.Fatalf("apply: run %s, entry %+v", res.Info.State, en)
	}
	if !strings.Contains(text, "resume to look up the object. The lookup failed: the team list could not be read.") || strings.Contains(text, sameName) {
		t.Errorf("the failed lookup is not reported as one: %s", text)
	}
}

// A crash can leave a create in flight: its call may have reached JSM, and
// the journal has no answer. It has no receipt, so the skip is open to it
// as to a create whose call failed, under the same wait from the attempt,
// whether or not a resume looked it up before. The item that depends on it
// is declined, not left waiting.
func TestACreateInFlightTheLookupCannotAttributeEndsByTheOperatorsSkip(t *testing.T) {
	t.Parallel()
	const key, member = "teams/T1", "teams/T1-members"
	// The journal says that the call is being sent from just before the
	// call until its answer is recorded.
	for crash, p := range map[string]run.CrashPoint{"before the call": run.CrashPoints[1], "after the call": run.CrashPoints[2]} {
		for _, lookedUp := range []bool{true, false} {
			t.Run(fmt.Sprintf("a crash %s, looked up before the skip: %t", crash, lookedUp), func(t *testing.T) {
				ctx := context.Background()
				w := newWorkspace(t)
				r := &remote{objects: map[string]int{}}
				teams := newStep("teams", r)
				teams.plan = func(in run.PlanInput) (run.Planned, error) {
					planned, err := teamsPlan("T1")(in)
					planned.Items = append(planned.Items, review.Item{Key: member, Action: review.Update, Summary: "Add the members of T1",
						JSM: pdRef("jsm-T1"), DependsOn: []string{key}})
					return planned, err
				}
				teams.found[key] = unattributed
				e := w.engine(teams)
				e.CrashAt(func(at run.CrashPoint, k string) bool { return at == p && k == key })
				v := w.plan(e).Version
				if _, err := e.Apply(ctx, v, confirmation(v)); !errors.Is(err, run.ErrCrashed) {
					t.Fatalf("Apply = %v, want the crash", err)
				}
				sent := r.objects[key]

				w.reopen()
				e = w.engine(teams)
				if lookedUp {
					res := w.resume(e)
					en, codes, text := entryOf(t, res.Record, key)
					if res.Info.State != review.Interrupted || en.State != review.Unknown ||
						codes != "manual_task outcome_unknown; information create_without_receipt; " {
						t.Fatalf("resume: run %s, entry %+v", res.Info.State, en)
					}
					if !strings.Contains(text, sameName+" "+skipOffer(key, now.Add(run.ResendAfter))) {
						t.Errorf("resume does not give the reason and the offer: %s", text)
					}
				}
				w.wait(run.ResendAfter - time.Second)
				if _, err := e.Resume(ctx, key); messagesExit(err) != messages.ExitValidationFailed || !strings.Contains(err.Error(), "before skipping create") {
					t.Fatalf("the skip before the create had time to appear: %v", err)
				}
				w.wait(time.Second)
				res, err := e.Resume(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]review.EntryState{key: review.Failed, member: review.Declined}
				if _, codes, _ := entryOf(t, res.Record, key); res.Info.State != review.Completed || !maps(states(res.Record), want) ||
					codes != "manual_task create_skipped_unattributed; " {
					t.Fatalf("the skip: run %s, states %v, codes %s", res.Info.State, states(res.Record), codes)
				}
				if n := w.links("T1"); n != 0 {
					t.Errorf("%d links were saved", n)
				}
				// Nothing was sent after the crash: neither the create again,
				// nor the call that needs the team.
				if r.objects[key] != sent || r.objects[member] != 0 {
					t.Errorf("the remote got %v, and the create was sent %d times before the crash", r.objects, sent)
				}
			})
		}
	}
}
