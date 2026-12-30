package run

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
)

// sending is the journal state of a call that was about to be made, or was
// made and has no answer recorded yet.
const sending review.EntryState = "sending"

// resendAfter gives writes time to appear before an update is retried or
// an operator can skip a create. A JSM write can take a moment to show, and the
// call can still be in flight well after its row was written: one attempt
// waits up to 30 seconds for its answer, and turning on Operations is polled
// for 2 minutes. A lookup sooner than this can miss what the call made.
const resendAfter = 10 * time.Minute

// maxAttempts caps update attempts even when lookups keep missing the change.
const maxAttempts = 3

// journalRow is one row of the journal.
type journalRow struct {
	receipt   []byte
	seq       int
	key       string
	attempt   int
	state     review.EntryState
	started   time.Time
	finished  time.Time
	status    int
	requestID string
	jsm       *review.Ref
	msgs      []messages.Message
}

// createAcknowledged reports evidence already in the journal that a create
// succeeded. The engine's receipt messages also cover steps without a status.
func (row journalRow) createAcknowledged() bool {
	return (row.status >= 200 && row.status < 300) || slices.ContainsFunc(row.msgs, func(m messages.Message) bool {
		return m.Code == "object_unidentified" || m.Code == "object_unrecorded" || m.Code == "create_acknowledged"
	})
}

// An older journal can have lost a receipt when a lookup replaced its
// messages. Only an in-flight row or an explicit record of the missing
// receipt can be used for an operator skip.
func (row journalRow) canSkipCreate() bool {
	return !row.createAcknowledged() && (row.state == sending || slices.ContainsFunc(row.msgs, func(m messages.Message) bool {
		return m.Code == "create_without_receipt"
	}))
}

// Preserve evidence about a create when validation or a lookup replaces its
// messages. Earlier acknowledged outcomes take precedence over lookup misses.
func (row *journalRow) preserveCreateEvidence(acknowledged, canSkip bool) {
	if row.state != review.Unknown || row.createAcknowledged() {
		return
	}
	if acknowledged {
		row.msgs = append(row.msgs, messages.Message{Class: messages.Information, Code: "create_acknowledged",
			Text: "JSM previously acknowledged this create. Resume can finish the item once its object is identified."})
	} else if canSkip && !row.canSkipCreate() {
		row.msgs = append(row.msgs, messages.Message{Class: messages.Information, Code: "create_without_receipt",
			Text: "The journal has no successful response for this create attempt."})
	}
}

// settled reports whether a row is the end of its item's turn: an item whose
// call is sending or unknown is looked up when the run is resumed.
func settled(s review.EntryState) bool {
	return s == review.Done || s == review.Failed || s == review.Declined
}

// counted is how an item whose latest row has state s counts in the run's
// written and failed: written once it has a final state, failed when that
// state is not done.
func counted(s review.EntryState) (written, failed int) {
	switch s {
	case "", sending:
		return 0, 0
	case review.Done:
		return 1, 0
	}
	return 1, 1
}

// Progress is one item's turn in a run, as Engine.Progress is told it.
type Progress struct {
	// Step is the item's step. Taken is how many of the step's items have a
	// final state, this one included, and Total how many the plan has.
	// NotDone is how many of the step's items have a result other than
	// done. Like Taken it starts from what the journal of a resumed run
	// holds, and an item whose result changes counts as its latest one.
	Step                  string
	Taken, Total, NotDone int
	// Entry is the item as the run record shows it, its messages cleaned.
	Entry review.Entry
}

// journal is what a run's journal holds when it is resumed: each item's
// latest row, and the highest sequence number.
type journal struct {
	latest   map[string]journalRow
	attempts map[string]int
	seq      int
}

type executor struct {
	e       *Engine
	info    *RunInfo
	plan    review.Plan
	jsm     *discover.Snapshot
	results Results
	seq     int
	// latest is each item's latest row from before this command, for a run
	// that is resumed.
	latest map[string]journalRow
	// A hold lasts one pass. Keep its explanation out of the journal:
	// a journal row for an unsent create would trigger a lookup on resume.
	repeat map[string]bool
	held   map[string]string
	// skipCreates and skipVerifies are explicit operator decisions on resume.
	skipCreates, skipVerifies map[string]bool
	// taken and total count each step's items: taken those with a final
	// state.
	taken, total map[string]int
	// notDone counts each step's items whose latest result is not done.
	// flagged holds those items, so one that is looked up again counts
	// once, and no longer counts once it is done.
	notDone map[string]int
	flagged map[string]bool
}

func newExecutor(e *Engine, info *RunInfo, p review.Plan, jsm *discover.Snapshot, j journal) *executor {
	x := &executor{e: e, info: info, plan: p, jsm: jsm, results: Results{}, seq: j.seq, latest: j.latest,
		taken: map[string]int{}, total: map[string]int{}, notDone: map[string]int{}, flagged: map[string]bool{}}
	x.repeat, x.held = x.liveChecks()
	for _, it := range p.Items {
		x.total[it.Step()]++
		if row, ok := j.latest[it.Key]; ok {
			written, failed := counted(row.state)
			x.taken[it.Step()] += written
			x.flag(it, failed > 0)
		}
	}
	return x
}

// flag counts the item among those of its step that are not done, or takes
// it out of them.
func (x *executor) flag(it review.Item, notDone bool) {
	if x.flagged[it.Key] == notDone {
		return
	}
	x.flagged[it.Key] = notDone
	if notDone {
		x.notDone[it.Step()]++
	} else {
		x.notDone[it.Step()]--
	}
}

// Live verification is valid for one pass. Repeat it on resume only if an
// unsent write still needs it. Never replay a write or its lookup as a check.
type liveVerifier interface {
	RecheckOnResume(review.Item) bool
}

func (x *executor) liveChecks() (repeat map[string]bool, held map[string]string) {
	if len(x.latest) == 0 {
		return nil, nil
	}
	needed, lookup := make(map[string][]string), make(map[string]string)
	for _, it := range x.plan.Items {
		if it.Action != review.Create && !it.Action.ChangesExisting() {
			continue
		}
		row, seen := x.latest[it.Key]
		for _, dep := range it.DependsOn {
			if !seen {
				needed[dep] = append(needed[dep], it.Key)
			} else if it.Action == review.Create && !settled(row.state) {
				lookup[dep] = it.Key
			}
		}
	}
	repeat, held = make(map[string]bool), make(map[string]string)
	for _, it := range x.plan.Items {
		if len(needed[it.Key]) == 0 || it.Action != review.Verify || x.latest[it.Key].state != review.Done {
			continue
		}
		step, ok := x.e.step(it.Step()).(liveVerifier)
		if !ok || !step.RecheckOnResume(it) {
			continue
		}
		// A lookup must reconstruct the original request, even if a fresh
		// check would fail. Preserve its receipt and defer only new creates
		// sharing it until the next pass.
		if other := lookup[it.Key]; other != "" {
			reason := fmt.Sprintf("The lookup for %s needs the original result of %s. Once the lookup is resolved, resume again to repeat the check before sending this item.", review.Quote(other), review.Quote(it.Key))
			for _, key := range needed[it.Key] {
				held[key] = reason
			}
		} else {
			repeat[it.Key] = true
		}
	}
	return repeat, held
}

// run takes every item in order that has no final state yet, then marks the
// run and writes its record. An item whose call is sending or unknown, which
// only a resumed run has, is looked up first. Before each item it checks
// whether the operator asked the run to stop, and if so stops there, paused.
// An unresolved result defers its dependents. Other items can proceed in
// plan order. Cancellation and a too-recent update lookup miss stop the pass.
//
// The bookkeeping after a call uses a context that ctx ending does not
// cancel: a call that was answered is recorded whatever happens to the
// command.
func (x *executor) run(ctx context.Context) (review.Run, error) {
	db := context.WithoutCancel(ctx)
	state := x.info.State
	sinceRecord := 0
	for _, it := range x.plan.Items {
		row, seen := x.latest[it.Key]
		waiting := x.waitingForDependency(it) || x.held[it.Key] != ""
		if seen && settled(row.state) && !waiting && !x.repeat[it.Key] {
			x.results[it.Key] = row.result()
			continue
		}
		if ctx.Err() != nil {
			state = review.Interrupted
			break
		}
		if x.stopRequested() {
			state = review.Paused
			break
		}
		if waiting {
			// Older journals may already have a result for this item.
			// Keep that row and carry the unresolved dependency forward.
			x.results[it.Key] = Result{State: review.Pending}
			continue
		}
		var res Result
		var stop bool
		var err error
		if it.Action == review.Verify {
			res, err = x.verify(ctx, db, it, row, seen)
		} else if seen {
			res, stop, err = x.settle(ctx, db, it, row)
		} else {
			res, stop, err = x.take(ctx, db, it, nil)
		}
		if err != nil {
			return review.Run{}, err
		}
		x.results[it.Key] = res
		if stop {
			state = review.Interrupted
			break
		}
		if sinceRecord++; sinceRecord == recordEvery {
			sinceRecord = 0
			if _, err := x.writeRecord(db, *x.info); err != nil {
				return review.Run{}, err
			}
		}
	}
	final := *x.info
	switch {
	case state != review.Running:
		final.State = state
	case x.hasUnsettled():
		// A call whose outcome is unknown may have made its object. Until
		// resume looks it up, the run is unfinished, so no new plan or run
		// plans the object again and sends a second create.
		final.State = review.Interrupted
	default:
		final.State = review.Completed
		final.EndedAt = x.e.now()
	}
	// A pause request is answered once the run stops, however it stops: left
	// in place, it would stop the run again the moment it is resumed.
	if err := x.e.Workspace.RemoveFile(PauseRequestFile); err != nil {
		return review.Run{}, err
	}
	// The run stays running in state.db until its final record is on disk, so
	// a record that cannot be written leaves it unfinished, for resume.
	record, err := x.writeRecord(db, final)
	if err != nil {
		return review.Run{}, err
	}
	var ended any
	if !final.EndedAt.IsZero() {
		ended = formatTime(final.EndedAt)
	}
	if _, err := x.e.Store.DB().ExecContext(db, `UPDATE runs SET state = ?, ended_at = ? WHERE id = ?`,
		string(final.State), ended, final.ID); err != nil {
		return review.Run{}, err
	}
	*x.info = final
	return record, nil
}

// Verification can be repeated after interruption. Its journal row holds no
// usable mapping until the account is ready, so its dependents stay pending.
func (x *executor) verify(ctx, db context.Context, it review.Item, row journalRow, seen bool) (Result, error) {
	before := row.state
	if !seen {
		x.seq++
		row = journalRow{seq: x.seq, key: it.Key, started: x.e.now()}
	}
	var out Outcome
	var err error
	if x.skipVerifies[it.Key] {
		out.Declined = true
		note := "The operator skipped this readiness check. Review the object before planning again."
		if it.Step() == "users" {
			note = "The operator stopped waiting for this user. Review any granted site access before planning again."
		}
		out.Messages = []messages.Message{{Class: messages.ManualTask, Code: "verification_skipped", Text: note}}
	} else {
		out, err = x.e.step(it.Step()).Apply(ctx, it, x.deps(it))
	}
	row.finished, row.jsm, row.msgs = x.e.now(), nil, out.Messages
	switch {
	case errors.Is(err, httperr.ErrForbidden), errors.Is(err, httperr.ErrUnauthorized), errors.Is(err, httperr.ErrBadResponse), errors.Is(err, httperr.ErrInvalid):
		row.state = review.Failed
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "verification_failed", Text: fmt.Sprintf("Readiness check failed: %v. Correct the issue and review a fresh plan.", err)}}
	case err != nil:
		row.state = sending
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "verification_error", Text: fmt.Sprintf("Readiness check failed: %v. Resume to check again.", err)}}
	case out.Pending:
		row.state = sending
	case out.Expired:
		row.state, row.attempt = review.Done, 0
	case out.Declined:
		row.state = review.Declined
	case out.JSM != nil:
		row.state, row.jsm = review.Done, out.JSM
	default:
		return Result{}, errors.New("verification returned no object or pending status")
	}
	x.checkAnswer(it, &row)
	if err := x.finish(db, row, it, !seen, before); err != nil {
		return Result{}, err
	}
	result := Result{State: entryState(it.Action, row.state), JSM: doneObject(row)}
	if result.State == review.Done {
		result.LastCoverageEnd = out.LastCoverageEnd
	}
	return result, nil
}

const partialCallCode = "call_partial"

// Use the same evidence for dependencies during apply and after a resume.
func (row journalRow) result() Result {
	r := Result{State: row.state, JSM: doneObject(row)}
	if row.state == review.Failed {
		r.Partial = slices.ContainsFunc(row.msgs, func(m messages.Message) bool { return m.Code == partialCallCode })
	}
	return r
}

func doneObject(row journalRow) *review.Ref {
	if row.state == review.Done {
		return row.jsm
	}
	return nil
}

// stopRequested reports whether the operator asked the run to stop: the
// first Ctrl+C, or a pause request for this run. A request for another run
// is left from one that stopped before pause wrote it, and is not for this
// one. A request that cannot be read is taken as one for this run, because
// stopping only waits for resume.
func (x *executor) stopRequested() bool {
	select {
	case <-x.e.Interrupted:
		return true
	default:
	}
	req, err := readPauseRequest(x.e.Workspace)
	switch {
	case err != nil:
		return true
	case req == nil:
		return false
	}
	return req.RunID == x.info.ID
}

func (x *executor) hasUnsettled() bool {
	for _, r := range x.results {
		if !settled(r.State) {
			return true
		}
	}
	return false
}

func (x *executor) writeRecord(ctx context.Context, info RunInfo) (review.Run, error) {
	r, err := x.e.record(ctx, info, x.plan)
	if err != nil {
		return review.Run{}, err
	}
	for i := range r.Entries {
		entry := &r.Entries[i]
		if reason := x.held[entry.Key]; reason != "" && entry.State == review.Pending {
			entry.Messages = append(entry.Messages, messages.Message{Class: messages.Information, Code: "waiting_for_lookup",
				Item: entry.Key, Text: messages.CleanWith(x.e.Redactor, reason)})
		}
	}
	if _, err := review.WriteRun(x.e.Workspace, r); err != nil {
		return review.Run{}, err
	}
	return r, nil
}

func (x *executor) deps(it review.Item) Results {
	deps := make(Results, len(it.DependsOn))
	for _, d := range it.DependsOn {
		deps[d] = x.results[d]
	}
	return deps
}

// A step decides how to handle a dependency that failed or was declined.
// An unresolved dependency may still succeed, so leave the dependent pending.
func (x *executor) waitingForDependency(it review.Item) bool {
	for _, key := range it.DependsOn {
		if !settled(x.results[key].State) {
			return true
		}
	}
	return false
}

// crashPoint is a point in an item's turn where a crash leaves a different
// state behind: before the sending row commits, after it but before the
// call, after the call but before its answer commits, and after that.
type crashPoint int

const (
	beforeSending crashPoint = iota
	afterSending
	afterCall
	afterDone
)

// errCrashed is what a run returns when a test stops it as a crash would.
var errCrashed = errors.New("the run crashed")

func (x *executor) crashed(p crashPoint, key string) error {
	if x.e.crash != nil && x.e.crash(p, key) {
		return errCrashed
	}
	return nil
}

// take takes one item. An item that makes no call is recorded as done at
// once: a map links its PagerDuty object to the JSM object it names. An item
// that makes a call is recorded as sending before the call, and with its
// answer after. inFlight reports that ctx ended while the call was being
// made, so its row stays sending: the call may have reached JSM, and resume
// looks it up before anything else.
//
// again is set when resume sends an update again as the next attempt: a
// lookup found that it did not take effect, or JSM has no call to read it.
func (x *executor) take(ctx, db context.Context, it review.Item, again *resend) (res Result, inFlight bool, err error) {
	deps := x.deps(it)
	x.seq++
	row := journalRow{seq: x.seq, key: it.Key, state: review.Done, started: x.e.now(), jsm: it.JSM}
	if !it.Action.Calls() || x.skipCreates[it.Key] {
		switch {
		case x.skipCreates[it.Key]:
			// Attempted creates go through settle. This invitation has no journal row yet.
			row.state, row.jsm = review.Declined, nil
			row.msgs = []messages.Message{{Class: messages.Information, Code: "invitation_skipped",
				Text: "The operator skipped this approved invitation before it was sent."}}
		case it.Action == review.Skip && it.ApprovalFor != "":
			row.msgs = []messages.Message{{Class: messages.Information, Code: "user_excluded", Text: it.Summary}}
		case it.UserMapping != nil && (it.Action == review.Skip || it.Action == review.Manual):
			row.msgs = []messages.Message{{Class: messages.Information, Code: "user_review", Text: it.Summary}}
		}
		row.finished = row.started
		if err := x.finish(db, row, it, true, ""); err != nil {
			return Result{}, false, err
		}
		return Result{State: row.state, JSM: row.jsm}, false, nil
	}

	row.attempt, row.state = 1, sending
	if again != nil {
		row.attempt = again.prev.attempt + 1
	}
	if err := x.crashed(beforeSending, it.Key); err != nil {
		return Result{}, false, err
	}
	if err := x.send(db, row, it, again); err != nil {
		return Result{}, false, err
	}
	if err := x.crashed(afterSending, it.Key); err != nil {
		return Result{}, false, err
	}
	step := x.e.step(it.Step())
	out, callErr := step.Apply(ctx, it, deps)
	if err := x.crashed(afterCall, it.Key); err != nil {
		return Result{}, false, err
	}
	row.finished, row.status, row.requestID, row.msgs = x.e.now(), out.Status, out.RequestID, out.Messages
	if it.Action == review.Create {
		// An unreadable write response can carry a receipt even without an Outcome.
		// A failed prerequisite read can also carry a 2xx status.
		var response *httperr.Error
		if errors.As(callErr, &response) && errors.Is(response, httperr.ErrUnknownOutcome) && response.Status >= 200 && response.Status < 300 {
			row.status = response.Status
			if row.requestID == "" {
				row.requestID = response.RequestID
			}
		}
	}
	if callErr != nil && ctx.Err() != nil && (it.Action != review.Create || !row.createAcknowledged()) {
		return Result{State: review.Unknown}, true, nil
	}
	acknowledged := false
	switch {
	case callErr == nil && (out.Pending || out.UpdateMismatch) && it.Action.ChangesExisting():
		// An observed destination is evidence for this attempt only. Only
		// a done row can create a mapping or supply a dependency result.
		row.state, row.jsm = review.Failed, nil
		if out.Pending {
			row.state = review.Unknown
		}
		if out.UpdateObserved {
			row.jsm = it.JSM
		}
	case callErr == nil && out.Expired && it.Action == review.Create:
		row.state, row.jsm, row.attempt = review.Done, nil, 0
	case callErr == nil && out.Declined:
		row.state, row.jsm, row.attempt = review.Declined, nil, 0
		if len(row.msgs) == 0 {
			row.msgs = []messages.Message{{Class: messages.Warning, Code: "declined",
				Text: "The step made no call, because of the result of an item it depends on."}}
		}
	case callErr == nil:
		acknowledged = it.Action == review.Create
		row.state = review.Done
		switch {
		case out.JSM != nil:
			row.jsm = out.JSM
			row.receipt = out.Receipt
		case it.Action == review.Create && it.PagerDuty != nil:
			x.unnamed(ctx, step, it, deps, &row)
		}
	default:
		acknowledged = x.failed(ctx, step, it, deps, callErr, &row) && it.Action == review.Create
	}
	if again != nil {
		row.msgs = append([]messages.Message{sentAgain(it, again.unread)}, row.msgs...)
	}
	x.checkAnswer(it, &row)
	row.preserveCreateEvidence(acknowledged, it.Action == review.Create)
	if err := x.finish(db, row, it, false, sending); err != nil {
		return Result{}, false, err
	}
	if err := x.crashed(afterDone, it.Key); err != nil {
		return Result{}, false, err
	}
	return row.result(), false, nil
}

// resend is the attempt an update is sent again after. unread says that no
// lookup can tell whether that attempt took effect.
type resend struct {
	prev   journalRow
	unread bool
}

func sentAgain(it review.Item, unread bool) messages.Message {
	if unread {
		// Not "did not take effect": nobody knows, and the message must not claim it.
		return messages.Message{Class: messages.Information, Code: "sent_again_unread", Item: it.Key,
			Text: fmt.Sprintf("It is not known whether an earlier %s call took effect, because JSM has no call that reads it. "+
				"Sending it twice changes nothing, so it was sent again.", it.Action)}
	}
	return messages.Message{Class: messages.Information, Code: "sent_again", Item: it.Key,
		Text: fmt.Sprintf("A lookup found that an earlier %s call did not take effect, so it was sent again.", it.Action)}
}

// send commits the sending row of a call before the call is made. When the
// call is sent again, the earlier attempt is marked failed in the same
// transaction, so the item never has two rows that may still take effect.
// The item then counts as its new row does, which is not yet written.
func (x *executor) send(ctx context.Context, row journalRow, it review.Item, again *resend) error {
	var sealed []byte
	if again != nil {
		data, err := json.Marshal([]messages.Message{sentAgain(it, again.unread)})
		if err != nil {
			return err
		}
		if sealed, err = x.e.Store.Cipher().Seal(journalRef(x.info.ID, again.prev.seq), data); err != nil {
			return err
		}
	}
	var written, failed int
	err := x.e.Store.WithTx(ctx, func(tx *sql.Tx) error {
		if again != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE journal SET state = ?, finished_at = ?, messages = ? WHERE run_id = ? AND seq = ?`,
				string(review.Failed), formatTime(row.started), sealed, x.info.ID, again.prev.seq); err != nil {
				return err
			}
			written, failed = x.delta(again.prev.state, sending)
			if _, err := tx.ExecContext(ctx, `UPDATE runs SET written = written + ?, failed = failed + ? WHERE id = ?`,
				written, failed, x.info.ID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO journal(run_id, seq, item_key, attempt, state, started_at)
			VALUES (?, ?, ?, ?, ?, ?)`, x.info.ID, row.seq, row.key, row.attempt, string(row.state), formatTime(row.started))
		return err
	})
	if err != nil {
		return err
	}
	x.addCounts(it, written, failed)
	return nil
}

// settle looks up a call whose result has not been settled. A create may
// have succeeded even after repeated lookup misses, so it requires a match
// or an explicit operator skip. Only updates are eligible for a resend.
//
// The age is measured from the attempt's started_at, which is written before
// the call and never changed, and the count is the journal's attempt number,
// which rises with each attempt in the transaction that writes it, so no
// number of resumes gets an update sent sooner or more often. A lookup
// miss before an update is old enough stops the pass. An update whose effect
// JSM cannot read (LookupUnreadable) is held to the same age and count.
func (x *executor) settle(ctx, db context.Context, it review.Item, row journalRow) (Result, bool, error) {
	deps := x.deps(it)
	found, err := x.e.step(it.Step()).Lookup(ctx, it, deps, x.jsm)
	if err != nil && ctx.Err() != nil {
		return Result{State: review.Unknown}, true, nil
	}
	now := x.e.now()
	notFound := err == nil && found.Outcome == LookupNotFound
	foundObject := err == nil && found.Outcome == LookupFound
	// Unknown for everything below but the operator's skip of a create: it
	// is neither a match, which would link someone else's object, nor a
	// miss, which would let an update be sent again.
	unattributed := err == nil && found.Outcome == LookupUnattributed
	// Sent again like a miss, but every message keeps saying that nobody
	// knows whether the call took effect.
	unreadable := err == nil && found.Outcome == LookupUnreadable && it.Action == review.Update
	acknowledged := it.Action == review.Create && (foundObject || row.createAcknowledged())
	canSkip := it.Action == review.Create && row.canSkipCreate()
	skipRequested := canSkip && x.skipCreates[it.Key]
	believed := row.started.Add(resendAfter)
	if it.Action == review.Update && (notFound || unreadable) && !now.Before(believed) && row.attempt < maxAttempts {
		return x.take(ctx, db, it, &resend{prev: row, unread: unreadable})
	}
	before := row.state
	previous := row.msgs
	row.finished = now
	stop := false
	switch {
	case err == nil && row.expired(it, found):
		// The create's effect has ended even if the response was lost.
	case foundObject && found.JSM != nil:
		row.state, row.jsm = review.Done, found.JSM
		row.msgs = []messages.Message{{Class: messages.Information, Code: "outcome_found",
			Text: fmt.Sprintf("A lookup when the run was resumed identified the JSM object for the %s call.", it.Action)}}
		if found.Note != "" && it.Action.ChangesExisting() {
			row.msgs = append(row.msgs, messages.Message{Class: messages.Information, Code: string(it.Action) + "_verified", Text: found.Note})
		}
	case err == nil && found.Outcome == LookupMismatch && it.Action.ChangesExisting():
		row.state, row.jsm = review.Failed, nil
		if found.UpdateObserved {
			row.jsm = it.JSM
		}
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: string(it.Action) + "_mismatch", Text: found.Note}}
	case err == nil && (found.Outcome == LookupNotApplied || found.Outcome == LookupUnconfirmed) && it.Action.ChangesExisting():
		row.state = review.Failed
		code, note := string(it.Action)+"_not_applied", found.Note
		if found.Outcome == LookupUnconfirmed {
			code = string(it.Action) + "_unconfirmed"
			// A later outage cannot disprove a previous observation of
			// this exact destination. A definitive negative read can.
			if found.UpdateObserved {
				row.jsm = it.JSM
			}
		} else {
			row.jsm = nil
		}
		if now.Before(believed) {
			row.state, stop = review.Unknown, true
			code = "lookup_too_soon"
			note += " Resume after " + messageTime(believed) + " to check again. The " + string(it.Action) + " will not be sent again."
		} else if row.jsm != nil && found.ObservedNote != "" {
			note = found.ObservedNote
		}
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: code, Text: note}}
	case notFound && skipRequested:
		row.state, row.jsm = review.Failed, nil
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "create_skipped",
			Text: "The operator verified no object was made in JSM and skipped this create. A new plan can account for the skipped item."}}
	case unattributed && skipRequested:
		// The skip passed the checks of a skip after a miss: the create has
		// no receipt and is old enough. It gets its own code, because nobody
		// verified that no object was made: the site has objects like it.
		row.state, row.jsm = review.Failed, nil
		text := "The operator skipped this create. A lookup found objects in JSM that match it and could not tell whether " +
			"the create made one of them, so no object was linked and the create was not sent again."
		if found.Note != "" {
			text += " " + found.Note
		}
		// The latest JSM read is one from before the run, and it is the one
		// a plan that reads only PagerDuty is built from. Plan blocks the
		// create in such a plan, and the entry says so ahead of it.
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "create_skipped_unattributed",
			Text: text + " Plan again so that JSM is read again, without --only or with --only jsm: only a plan built from a new " +
				"JSM read accounts for the objects the site has. Until then, a plan that reuses an earlier JSM read has a " +
				"blocker for this create."}}
	case notFound && it.Action == review.Create:
		row.state, row.jsm = review.Unknown, nil
		text := "The lookup did not find the JSM object. The create may have succeeded, so resume will only look it up. Check JSM using the recorded request ID if available, then resume again."
		if canSkip {
			text += fmt.Sprintf(" If you verify that no object was made, pass item key %s to 'jsm-ops-migrator resume --skip-create' after %s.",
				review.Quote(it.Key), messageTime(believed))
		}
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "create_unresolved", Text: text}}
	case notFound && now.Before(believed):
		row.state, row.jsm, stop = review.Unknown, nil, true
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "lookup_too_soon",
			Text: fmt.Sprintf("A lookup when the run was resumed found nothing, but the %s call was sent at %s, and a lookup this soon "+
				"after a call can miss what it made, so the run stopped here. Resume it after %s: the call is looked up again then, "+
				"and sent again only if it still did not take effect.", it.Action, messageTime(row.started), messageTime(believed))}}
	case notFound:
		row.state, row.jsm = review.Failed, nil
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "not_sent_again",
			Text: fmt.Sprintf("A lookup when the run was resumed found that the %s call did not take effect, but it was tried %d times "+
				"already, so it is not sent again: a lookup that keeps finding nothing can be wrong. Check in JSM whether it took "+
				"effect before you plan again.", it.Action, row.attempt)}}
	case unreadable && row.attempt < maxAttempts:
		// Too soon to send again. Out of attempts, waiting would teach nothing.
		row.state, row.jsm, stop = review.Unknown, nil, true
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "resend_too_soon",
			Text: fmt.Sprintf("It is not known whether the %s call sent at %s took effect, and JSM has no call that reads it. "+
				"The call may still be in flight, so the run stopped here. Resume it after %s: the call is sent again then, "+
				"which changes nothing if it took effect.", it.Action, messageTime(row.started), messageTime(believed))}}
	case unreadable:
		row.state, row.jsm = review.Failed, nil
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "not_sent_again_unread",
			Text: fmt.Sprintf("It is still not known whether the %s call took effect: JSM has no call that reads it, and it was "+
				"tried %d times without an answer, so it is not sent again. Check it in JSM before you plan again.", it.Action, row.attempt)}}
	default:
		row.state, row.jsm = review.Unknown, nil
		text := fmt.Sprintf("It is still not known whether the %s call took effect: the lookup when the run was resumed "+
			"could not tell. Check it in JSM; the next resume looks it up again.", it.Action)
		if err != nil {
			text += fmt.Sprintf(" The lookup failed: %v.", err)
		} else if found.Note != "" {
			// The lookup worked, and this is the step's reason for what it
			// could not tell.
			text += " " + found.Note
		}
		if unattributed && canSkip {
			// The offer says what was found itself, because a step can leave
			// the Note out. The skip is decided by its own lookup, and one
			// that then misses is recorded as the operator's word that
			// nothing was made, so the operator is told before giving it.
			text += fmt.Sprintf(" The lookup found objects in JSM that match this create and cannot tell whether the create made one "+
				"of them. To end the item without a link and leave those objects to a new plan, pass item key %s to "+
				"'jsm-ops-migrator resume --skip-create' after %s. The skip looks the create up again. If it then finds no matching "+
				"object, it is recorded as the skip of a create that you verified made no object, so verify that in JSM first.",
				review.Quote(it.Key), messageTime(believed))
		}
		if skipRequested {
			text += " Skipping requires a lookup that finds no matching object, or one that finds matching objects and cannot " +
				"tell whether the create made one of them."
		}
		row.msgs = []messages.Message{{Class: messages.ManualTask, Code: "outcome_unknown", Text: text}}
	}
	if it.Action.ChangesExisting() && err == nil && (found.Outcome == LookupMismatch || found.Outcome == LookupNotApplied ||
		found.Outcome == LookupUnconfirmed || foundObject && found.Note != "") {
		// Retain the original check and HTTP evidence, replacing obsolete
		// resume instructions instead of accumulating them on every lookup.
		evidence := slices.DeleteFunc(slices.Clone(previous), func(m messages.Message) bool {
			return m.Class == messages.ManualTask
		})
		row.msgs = append(evidence, row.msgs...)
	}
	x.checkAnswer(it, &row)
	row.preserveCreateEvidence(acknowledged, canSkip)
	if err := x.finish(db, row, it, false, before); err != nil {
		return Result{}, false, err
	}
	return row.result(), stop, nil
}

// messageTime is t as a message names it: in UTC, to the second.
func messageTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Keep the original attempt and receipt. Expiry settles the remaining work,
// never the historical question of whether an object was created.
func (row *journalRow) expired(it review.Item, found Lookup) bool {
	if it.Action != review.Create || found.Outcome != LookupExpired || found.Note == "" {
		return false
	}
	row.state, row.jsm = review.Done, nil
	row.msgs = []messages.Message{{Class: messages.Information, Code: "create_expired", Text: found.Note}}
	return true
}

// unnamed reconciles a successful create whose response had no object ID.
// Completing it without a mapping would let the next plan create it again.
func (x *executor) unnamed(ctx context.Context, step Step, it review.Item, deps Results, row *journalRow) {
	found, err := step.Lookup(ctx, it, deps, x.jsm)
	if err == nil && row.expired(it, found) {
		return
	}
	if err == nil && found.Outcome == LookupFound && found.JSM != nil {
		row.jsm = found.JSM
		row.msgs = append(row.msgs, messages.Message{Class: messages.Information, Code: "object_found",
			Text: "The create call gave no JSM object, but a lookup found the one it made."})
		return
	}
	row.state, row.jsm = review.Unknown, nil
	text := "The create succeeded without a JSM object ID. Check JSM and resume to look up the object."
	if err != nil {
		text += fmt.Sprintf(" The lookup failed: %v.", err)
	} else if found.Note != "" {
		text += " " + found.Note
	}
	row.msgs = append(row.msgs, messages.Message{Class: messages.ManualTask, Code: "object_unidentified", Text: text})
}

// failed records a call that returned an error. An unknown outcome gets one
// immediate lookup, since a write can take time to show. If no object is
// identified the item stays unknown for resume. The return value reports a
// positive lookup, even when it did not return a recordable object.
func (x *executor) failed(ctx context.Context, step Step, it review.Item, deps Results, callErr error, row *journalRow) bool {
	class := messages.Classify(callErr, messages.Write)
	if class != messages.ManualTask && (it.Action != review.Create || !row.createAcknowledged()) {
		row.state, row.jsm = review.Failed, nil
		code := "call_failed"
		if errors.Is(callErr, httperr.ErrPartial) {
			code = partialCallCode
		}
		row.msgs = append(row.msgs, messages.Message{Class: class, Code: code,
			Text: fmt.Sprintf("The %s call failed: %v", it.Action, callErr)})
		return false
	}
	found, lookErr := step.Lookup(ctx, it, deps, x.jsm)
	if lookErr == nil && row.expired(it, found) {
		return false
	}
	acknowledged := lookErr == nil && found.Outcome == LookupFound
	if acknowledged && found.JSM != nil {
		row.state, row.jsm = review.Done, found.JSM
		row.msgs = append(row.msgs, messages.Message{Class: messages.Information, Code: "outcome_found",
			Text: fmt.Sprintf("JSM did not answer the %s call (%v), but a lookup found that it took effect.", it.Action, callErr)})
		return true
	}
	row.state, row.jsm = review.Unknown, nil
	if lookErr == nil && found.Outcome == LookupUnreadable && it.Action == review.Update {
		text := fmt.Sprintf("It is not known whether the update call took effect: %v. JSM has no call that reads it.", callErr)
		if row.attempt < maxAttempts {
			text += fmt.Sprintf(" Sending it twice changes nothing, so resume sends it again once the call is %d minutes old.",
				int(resendAfter/time.Minute))
		} else {
			text += fmt.Sprintf(" It was tried %d times, so resume does not send it again. Check it in JSM.", row.attempt)
		}
		row.msgs = append(row.msgs, messages.Message{Class: messages.ManualTask, Code: "outcome_unknown", Text: text})
		return false
	}
	text := fmt.Sprintf("It is not known whether the %s call took effect: %v. Check it in JSM. Resume looks it up again.", it.Action, callErr)
	if it.Action == review.Update && found.Outcome != LookupNotApplied && found.Outcome != LookupUnconfirmed && found.Outcome != LookupMismatch {
		text += fmt.Sprintf(" Resume may retry the update if a lookup at least %d minutes later finds it did not take effect.",
			int(resendAfter/time.Minute))
	}
	if lookErr != nil {
		text += fmt.Sprintf(" The lookup failed too: %v.", lookErr)
	} else if found.Note != "" {
		text += " " + found.Note
	}
	row.msgs = append(row.msgs, messages.Message{Class: messages.ManualTask, Code: "outcome_unknown", Text: text})
	return acknowledged
}

// checkAnswer checks what the step answered as the run record will check
// it, because an answer the record cannot hold would make every later
// rewrite of the record fail. Messages it cannot hold are replaced by one
// that says so. A JSM object it cannot hold is not recorded, so the call is
// unknown: it was made, but what it made is not known, and resume looks it
// up instead of sending it again.
func (x *executor) checkAnswer(it review.Item, row *journalRow) {
	// A request ID comes from the API's answer, so it is kept as the run
	// record shows it.
	row.requestID = messages.Clean(row.requestID)
	for i := range row.msgs {
		row.msgs[i].Item = it.Key
	}
	entry := review.Entry{Key: it.Key, Action: it.Action, State: entryState(it.Action, row.state), PagerDuty: it.PagerDuty, Messages: row.msgs}
	if err := (review.Run{ID: x.info.ID, State: review.Running, Entries: []review.Entry{entry}}).Check(); err != nil {
		row.msgs = []messages.Message{{Class: messages.Warning, Code: "answer_unrecorded", Item: it.Key,
			Text: fmt.Sprintf("The step's messages about this call cannot be recorded: %v", err)}}
	}
	if row.jsm == nil {
		return
	}
	entry.JSM, entry.Messages = row.jsm, nil
	if err := (review.Run{ID: x.info.ID, State: review.Running, Entries: []review.Entry{entry}}).Check(); err != nil {
		row.state, row.jsm = review.Unknown, nil
		row.msgs = append(row.msgs, messages.Message{Class: messages.ManualTask, Code: "object_unrecorded", Item: it.Key,
			Text: fmt.Sprintf("The %s call was made, but the JSM object the step gave cannot be recorded: %v. resume looks it up; "+
				"until then, check it in JSM.", it.Action, err)})
	}
}

// finish writes the item's final row, its mapping and the run's counts in
// one transaction, so the mapping never runs ahead of the journal and the
// counts the menu reads always match it. before is the state the item's
// latest row had, so an item counts once however many rows it has.
func (x *executor) finish(ctx context.Context, row journalRow, it review.Item, insert bool, before review.EntryState) error {
	var sealed []byte
	if len(row.msgs) > 0 {
		// Texts are kept as the run record shows them: a call's error can
		// quote what the API was sent, and a phone number is never stored,
		// sealed or not.
		for i := range row.msgs {
			row.msgs[i].Item = it.Key
			row.msgs[i] = row.msgs[i].Redacted()
		}
		data, err := json.Marshal(row.msgs)
		if err != nil {
			return err
		}
		if sealed, err = x.e.Store.Cipher().Seal(journalRef(x.info.ID, row.seq), data); err != nil {
			return err
		}
	}
	var receipt []byte
	if row.state == review.Done && len(row.receipt) > 0 {
		var err error
		receipt, err = x.e.Store.Cipher().Seal(receiptRef(x.info.ID, row.seq), row.receipt)
		if err != nil {
			return err
		}
	}
	var jsmType, jsmID any
	if row.jsm != nil {
		jsmType, jsmID = row.jsm.Type, row.jsm.ID
	}
	var status any
	if row.status != 0 {
		status = row.status
	}
	var requestID any
	if row.requestID != "" {
		requestID = row.requestID
	}
	written, failed := x.delta(before, row.state)
	err := x.e.Store.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		if insert {
			_, err = tx.ExecContext(ctx, `INSERT INTO journal(run_id, seq, item_key, attempt, state, started_at, finished_at,
				status, request_id, jsm_type, jsm_id, messages) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				x.info.ID, row.seq, row.key, row.attempt, string(row.state), formatTime(row.started), formatTime(row.finished),
				status, requestID, jsmType, jsmID, sealed)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE journal SET attempt = ?, state = ?, finished_at = ?, status = ?, request_id = ?,
				jsm_type = ?, jsm_id = ?, messages = ?, receipt = ? WHERE run_id = ? AND seq = ?`,
				row.attempt, string(row.state), formatTime(row.finished), status, requestID, jsmType, jsmID, sealed, receipt, x.info.ID, row.seq)
		}
		if err != nil {
			return err
		}
		if row.state == review.Done && it.PagerDuty != nil && row.jsm != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mappings(pagerduty_type, pagerduty_id, jsm_type, jsm_id, run_id,
				item_key, mapped_at) VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(pagerduty_type, pagerduty_id, jsm_type) DO UPDATE SET jsm_id = excluded.jsm_id,
				run_id = excluded.run_id, item_key = excluded.item_key, mapped_at = excluded.mapped_at`,
				it.PagerDuty.Type, it.PagerDuty.ID, row.jsm.Type, row.jsm.ID, x.info.ID, it.Key, formatTime(row.finished)); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE runs SET written = written + ?, failed = failed + ? WHERE id = ?`,
			written, failed, x.info.ID)
		return err
	})
	if err != nil {
		return err
	}
	x.addCounts(it, written, failed)
	x.report(it, row)
	return nil
}

// delta is how the run's counts change when an item's latest row goes from
// state before to state after.
func (x *executor) delta(before, after review.EntryState) (written, failed int) {
	w0, f0 := counted(before)
	w1, f1 := counted(after)
	return w1 - w0, f1 - f0
}

// addCounts applies a committed change of the counts to the run in memory.
func (x *executor) addCounts(it review.Item, written, failed int) {
	x.info.Written += written
	x.info.Failed += failed
	x.taken[it.Step()] += written
}

func (x *executor) report(it review.Item, row journalRow) {
	if x.e.Progress == nil {
		return
	}
	step, state := it.Step(), entryState(it.Action, row.state)
	x.flag(it, state != review.Done)
	x.e.Progress(Progress{Step: step, Taken: x.taken[step], Total: x.total[step], NotDone: x.notDone[step], Entry: review.Entry{
		Key: it.Key, Action: it.Action, State: state, Attempts: row.attempt, Status: row.status,
		RequestID: row.requestID, PagerDuty: it.PagerDuty, JSM: row.jsm, At: row.finished, Messages: row.msgs,
	}})
}

func journalRef(run string, seq int) store.FieldRef {
	return store.FieldRef{Table: "journal", Item: run + "/" + strconv.Itoa(seq), Column: "messages"}
}

func receiptRef(run string, seq int) store.FieldRef {
	return store.FieldRef{Table: "journal", Item: run + "/" + strconv.Itoa(seq), Column: "receipt"}
}
