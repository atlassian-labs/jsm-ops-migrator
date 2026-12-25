package run

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
)

var (
	// ErrApplied means the plan version already has a run. A version is run
	// once: running it again would make its calls a second time. A new plan
	// maps what the run made and plans only what is left.
	ErrApplied = errors.New("the plan version was already applied")
	// ErrUnknownStep means the plan has a call for a step this
	// jsm-ops-migrator does not have, so nothing could make it.
	ErrUnknownStep = errors.New("the plan has calls for a step this jsm-ops-migrator does not have")
)

// recordEvery is how many items a run takes between two rewrites of the run
// record. Rewriting it after each one would cost time that grows with the
// run, and a run can have tens of thousands of items; the journal has every
// result anyway, and the record is rebuilt from it.
const recordEvery = 100

// CheckApply reports why v cannot be applied, before anyone is asked to
// confirm it: a run that is unfinished, a run of v, a blocker, a version
// that is not the latest, a plan.json that is not the one plan wrote, or a
// call of a step this build does not have.
func (e *Engine) CheckApply(ctx context.Context, v *PlanVersion) error {
	if err := e.CheckPlan(ctx, v); err != nil {
		return err
	}
	return e.CheckPlanSteps(ctx, v)
}

// CheckPlan validates the workspace files and journal before prompting or building write clients.
func (e *Engine) CheckPlan(ctx context.Context, v *PlanVersion) error {
	if r, err := e.Unfinished(ctx); err != nil {
		return err
	} else if r != nil {
		return e.UnfinishedError(r)
	}
	if v.ContactPreview || v.Plan.ContactPreview {
		return messages.ValidationFailed(fmt.Errorf("plan v%d is a read-only contact preview, which apply never runs; '%s' shows it, and so does %s",
			v.Version, e.command(fmt.Sprintf("review --version %d", v.Version)), filepath.Join(e.Workspace.ArtifactsDir(), v.Dir, review.PlanMarkdownFile)))
	}
	if r, err := e.RunOf(ctx, v.Version); err != nil {
		return err
	} else if r != nil {
		return fmt.Errorf("%w: plan v%d was applied in an earlier run; run plan to plan what changed since", ErrApplied, v.Version)
	}
	latest, err := e.LatestOfKind(ctx, v.ContactPlan)
	if err != nil {
		return err
	}
	if latest == nil || latest.Version != v.Version {
		return messages.ValidationFailed(fmt.Errorf("plan v%d is not the latest plan version", v.Version))
	}
	// A plan that crashed after writing its folder left files the operator
	// may have reviewed instead of v's; the next plan gets past them.
	if onDisk, err := e.unrecordedFolderAfter(ctx, v.Version); err != nil {
		return err
	} else if onDisk > v.Version {
		return messages.ValidationFailed(fmt.Errorf("%s was written by a plan that did not finish, so plan v%d may not be what you reviewed; run plan again",
			filepath.Join(store.ArtifactsDir, review.PlanDir(onDisk)), v.Version))
	}
	if v.Blockers > 0 {
		return e.Blocked(v)
	}
	return e.checkPlanFile(v, "run plan again")
}

// checkPlanFile refuses a version whose plan.json is missing or is not the
// one plan wrote: the operator reviewed the file, and the run makes the calls
// of state.db's copy.
func (e *Engine) checkPlanFile(v *PlanVersion, then string) error {
	path := filepath.Join(v.Dir, review.PlanFile)
	data, err := os.ReadFile(filepath.Join(e.Workspace.ArtifactsDir(), path))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return messages.ValidationFailed(fmt.Errorf("%s is missing; %s", path, then))
	case err != nil:
		return err
	case review.Hash(data) != v.Hash:
		return messages.ValidationFailed(fmt.Errorf("%s was changed after plan wrote it; %s", path, then))
	}
	return nil
}

// CheckPlanSteps checks the build can execute every call in the plan and
// read the snapshot needed to reconcile its outcomes.
func (e *Engine) CheckPlanSteps(ctx context.Context, v *PlanVersion) error {
	_, err := e.checkedPlanRead(ctx, v)
	return err
}

// CheckPlanRead reports why this build cannot run v whatever is decided
// about its users: a call of a step it does not have, or a JSM snapshot
// that other steps or read formats made. Only a new plan gets past either,
// and a new plan needs a review of its own, so the mapping review checks
// this before it opens.
func (e *Engine) CheckPlanRead(ctx context.Context, v *PlanVersion) error {
	_, err := e.planRead(ctx, v)
	return err
}

// checkedPlanRead is planRead for a plan whose user mappings are reviewed.
// The review comes second: asked for first, it would be made for a plan
// that has to be made again, and then again for the new one.
func (e *Engine) checkedPlanRead(ctx context.Context, v *PlanVersion) (*discover.Snapshot, error) {
	original, err := e.planRead(ctx, v)
	if err != nil {
		return nil, err
	}
	if err := e.checkMappingApproval(ctx, v); err != nil {
		return nil, err
	}
	return original, nil
}

// planRead returns the JSM snapshot v was built from, which the run's
// lookups compare with, once this build's steps can run v's calls on it.
func (e *Engine) planRead(ctx context.Context, v *PlanVersion) (*discover.Snapshot, error) {
	if err := e.checkSteps(); err != nil {
		return nil, err
	}
	if err := e.checkKnownSteps(v, "run plan again", nil); err != nil {
		return nil, err
	}
	original, err := discover.Open(ctx, e.Store, v.JSMRead)
	if err != nil || v.Calls == 0 {
		return original, err
	}
	if !original.MatchesReaders(e.readers()) {
		return nil, messages.ValidationFailed(fmt.Errorf("plan v%d uses a JSM snapshot from different steps or read formats; run plan again", v.Version))
	}
	return original, nil
}

// checkKnownSteps refuses a plan with a call of a step this build does not
// have, and one with a call that its step refuses under the settings of
// this command (CheckItemConfig). hasResult names the items of a run that
// is resumed for which the step is not called again, so that the settings
// have no say about them; it is nil where no journal names them, for a plan
// that has no run and for a run whose journal cannot be read, and the step
// is then asked about every call.
func (e *Engine) checkKnownSteps(v *PlanVersion, then string, hasResult func(key string) bool) error {
	for _, it := range v.Plan.Items {
		if !it.Action.Calls() {
			continue
		}
		step := e.step(it.Step())
		if step == nil {
			return fmt.Errorf("%w: %s; %s", ErrUnknownStep, review.Quote(it.Step()), then)
		}
		if hasResult != nil && hasResult(it.Key) {
			continue
		}
		if checker, ok := step.(interface{ CheckItemConfig(review.Item) error }); ok {
			if err := checker.CheckItemConfig(it); err != nil {
				return messages.ValidationFailed(fmt.Errorf("plan v%d: %w", v.Version, err))
			}
		}
	}
	return nil
}

// CheckAccounts compares the live identities with the reads in the signed-off plan.
func (e *Engine) CheckAccounts(v *PlanVersion) error {
	for _, side := range []review.Side{review.PagerDuty, review.JSM} {
		if err := e.CheckAccount(v, side); err != nil {
			return err
		}
	}
	return nil
}

// CheckAccount verifies the specific side used by a command against the sealed plan.
func (e *Engine) CheckAccount(v *PlanVersion, side review.Side) error {
	i := slices.IndexFunc(v.Plan.Reads, func(r review.Read) bool { return r.Side == side })
	if i < 0 || !v.Plan.Reads[i].Valid(side) {
		return messages.ValidationFailed(fmt.Errorf("plan v%d has no verified %s account; run plan again", v.Version, side.Label()))
	}
	if e.Accounts[side] != v.Plan.Reads[i].MigrationAccount {
		return messages.ValidationFailed(fmt.Errorf("the %s account or organization differs from plan v%d; use the original accounts or a separate --workspace", side.Label(), v.Version))
	}
	return nil
}

// RunResult is what Apply or Resume did.
type RunResult struct {
	Info RunInfo
	// Record is the run record, rebuilt from the journal, which has every
	// result, so it says what the run did even when Apply fails once the run
	// exists. It is the zero Run when the journal could not be read either.
	Record review.Run
	// RecordWritten means Record's files are on disk. When it is false, the
	// files there, if any, are older than Record.
	RecordWritten bool
}

// Apply confirms v with c and runs it: every item in the plan's order, each
// through the journal. The confirmation is recorded before the first call,
// in state.db and as the version's confirmation.md.
//
// A failed call never stops the run: it is recorded, and the items after it
// are taken as planned, each step deciding from the results of the items it
// depends on. So a run whose items did not all end done is a result, not an
// error. Apply returns an error only when the run cannot go on: state.db or
// the record cannot be written. Once the run exists, its result includes
// the journaled outcomes even on error.
//
// The run stops before its next item when Interrupted is closed or pause
// asks it to, and is marked paused. When ctx ends, it stops after the call
// in flight and is marked interrupted.
func (e *Engine) Apply(ctx context.Context, v *PlanVersion, c review.Confirmation) (RunResult, error) {
	if err := e.CheckPlan(ctx, v); err != nil {
		return RunResult{}, err
	}
	original, err := e.checkedPlanRead(ctx, v)
	if err != nil {
		return RunResult{}, err
	}
	if err := e.CheckAccounts(v); err != nil {
		return RunResult{}, err
	}
	if err := c.Check(v.Plan, v.Hash); err != nil {
		return RunResult{}, messages.ValidationFailed(err)
	}
	// What the operator typed is cleaned once, and the same confirmation is
	// sealed and written, so neither keeps what the other leaves out.
	c = e.cleaned(c)
	jsm, err := e.lookupRead(ctx, v, original)
	if err != nil {
		return RunResult{}, err
	}
	p, err := e.approvedPlan(ctx, v, true)
	if err != nil {
		return RunResult{}, err
	}
	now := e.now()
	info := RunInfo{
		ID: newRunID(now), PlanVersion: v.Version, State: review.Running, StartedAt: now,
		Total: len(v.Plan.Items), JSMRead: jsm.ID(),
	}
	info.Record = filepath.Join(review.RunDir(info.ID), review.RunMarkdownFile)
	if err := e.confirm(ctx, info, c); err != nil {
		return RunResult{}, err
	}
	// From here on the run exists: a failure leaves it unfinished, for
	// resume, which rebuilds what is missing from state.db. What the run did
	// so far is in its journal, so a failure still reports it.
	if err := review.WriteConfirmation(e.Workspace, c, v.Plan); err != nil {
		return e.stoppedRun(ctx, info, v.Plan, err)
	}
	// A fresh run has a new ID and cannot have a request until it is
	// advertised, so one here is left over. Resume keeps the run's ID and
	// leaves the request alone: Announce removed the one left over before
	// resume's checks, so one there now was asked during them.
	if err := e.Workspace.RemoveFile(PauseRequestFile); err != nil {
		return e.stoppedRun(ctx, info, v.Plan, err)
	}
	return e.execute(ctx, newExecutor(e, &info, p, jsm, journal{}))
}

// execute runs x with the root files a running apply keeps: active-run.json,
// which tells pause a run is going, written first, and removed once the run
// stops. A crash leaves it, and the next apply or resume writes it again.
func (e *Engine) execute(ctx context.Context, x *executor) (RunResult, error) {
	info := x.info
	if err := writeActive(e.Workspace, ActiveRun{RunID: info.ID, PlanVersion: info.PlanVersion, StartedAt: info.StartedAt}); err != nil {
		return e.stoppedRun(ctx, *info, x.plan, err)
	}
	record, err := x.run(ctx)
	if err != nil {
		return e.stoppedRun(ctx, *info, x.plan, err)
	}
	res := RunResult{Info: *info, Record: record, RecordWritten: true}
	if err := e.Workspace.RemoveFile(ActiveRunFile); err != nil {
		return res, err
	}
	return res, nil
}

// stoppedRun reports the journaled outcomes when the run cannot continue.
func (e *Engine) stoppedRun(ctx context.Context, info RunInfo, p review.Plan, cause error) (RunResult, error) {
	record, err := e.record(context.WithoutCancel(ctx), info, p)
	if err != nil {
		return RunResult{Info: info}, errors.Join(cause, fmt.Errorf("reading run journal: %w", err))
	}
	return RunResult{Info: info, Record: record}, cause
}

// lookupRead prefers a newer complete read of the same formats over the
// checked plan read to avoid attributing intervening objects to the run.
func (e *Engine) lookupRead(ctx context.Context, v *PlanVersion, original *discover.Snapshot) (*discover.Snapshot, error) {
	if v.Calls == 0 {
		return original, nil
	}
	latest, err := discover.LatestComplete(ctx, e.Store, review.JSM, e.readers())
	if err != nil {
		return nil, err
	}
	if latest != nil && latest.ID() >= v.JSMRead {
		return latest, nil
	}
	return original, nil
}

// cleaned is c with each reason as every report writes it, also without the
// invocation's credentials, so a phone number or a token in a reason is never
// stored, sealed or not, nor written to confirmation.md.
func (e *Engine) cleaned(c review.Confirmation) review.Confirmation {
	c.Accepted = slices.Clone(c.Accepted)
	for i := range c.Accepted {
		c.Accepted[i].Reason = messages.CleanWith(e.Redactor, c.Accepted[i].Reason)
	}
	return c
}

// confirm records the confirmation and the run it starts in one
// transaction, so a run never exists without the confirmation it ran under.
func (e *Engine) confirm(ctx context.Context, info RunInfo, c review.Confirmation) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	sealed, err := e.Store.Cipher().Seal(confirmationRef(c.PlanVersion), data)
	if err != nil {
		return err
	}
	return e.Store.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO confirmations(plan_version, confirmed_at, account_id, via, record)
			VALUES (?, ?, ?, ?, ?)`, c.PlanVersion, formatTime(c.At), c.AccountID, c.Via, sealed); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO runs(id, plan_version, state, started_at, total, record, jsm_read, last_read_at_start)
			VALUES (?, ?, ?, ?, ?, ?, ?, (SELECT MAX(id) FROM snapshot_reads))`, info.ID, info.PlanVersion, string(info.State), formatTime(info.StartedAt),
			info.Total, filepath.ToSlash(info.Record), info.JSMRead)
		return err
	})
}

// confirmation reads the confirmation of a version from state.db.
func (e *Engine) confirmation(ctx context.Context, version int) (review.Confirmation, error) {
	var sealed []byte
	if err := e.Store.DB().QueryRowContext(ctx, `SELECT record FROM confirmations WHERE plan_version = ?`,
		version).Scan(&sealed); err != nil {
		return review.Confirmation{}, fmt.Errorf("the confirmation of plan v%d: %w", version, err)
	}
	data, err := e.Store.Cipher().Open(confirmationRef(version), sealed)
	if err != nil {
		return review.Confirmation{}, err
	}
	var c review.Confirmation
	if err := json.Unmarshal(data, &c); err != nil {
		return review.Confirmation{}, fmt.Errorf("the confirmation of plan v%d: %w", version, err)
	}
	return c, nil
}

func confirmationRef(version int) store.FieldRef {
	return store.FieldRef{Table: "confirmations", Item: "v" + strconv.Itoa(version), Column: "record"}
}
