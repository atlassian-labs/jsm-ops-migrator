package run

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
)

// PlanVersion is a plan version as state.db keeps it.
type PlanVersion struct {
	Version int
	// Hash is the hash of the version's plan.json, which apply checks the
	// file against before it runs it.
	Hash                string
	ContentHash         string
	LegacyMappingExport bool
	ContactPreview      bool
	ContactPlan         bool
	CreatedAt           time.Time
	// PagerDutyRead and JSMRead are the reads the plan was built from.
	PagerDutyRead, JSMRead    int64
	Calls, Blockers, Warnings int
	// Dir is the version's folder, relative to artifacts/.
	Dir string
	// Plan is the plan, read from state.db's sealed copy of plan.json.
	Plan review.Plan
	// MadeWith is what the version was made with, or nil for one made
	// before plans recorded it.
	MadeWith *PlanSettings
}

// PlanSettings are what a plan is made with: the settings an operator
// gives plan as flags, in config.yaml or in the environment. They are kept
// with the version, so that a new plan asked for from its review repeats
// it, and does not take what the workspace happens to be set to that day.
type PlanSettings struct {
	// UserProvisioning says who grants JSM access: "", "non-scim" or
	// "scim".
	UserProvisioning string `json:"user_provisioning"`
	// IncludeStakeholders are the PagerDuty IDs of the stakeholders that
	// were planned access for, separated by commas.
	IncludeStakeholders string `json:"include_stakeholders"`
	// AccountRoles says what the plan does about account roles: "" or
	// "report", or "assign".
	AccountRoles string `json:"account_roles,omitempty"`
	// Only is the one side that was read again, "pagerduty" or "jsm", and
	// empty where both were.
	Only string `json:"only"`
	// Kind is the plan that was made, as the flag of plan that asks for it
	// is named: empty for the migration, and "contacts",
	// "notification-rules" or "activate-notification-rules".
	Kind string `json:"kind"`
	// Services are the operator's choices about services, or nil for a
	// version that recorded none: one made before plans recorded them, and
	// a contact plan, which has no step that reads them. The two are not
	// the same to a new plan asked for from the review: choices recorded
	// as empty are repeated as empty, and choices that were not recorded
	// are taken from the workspace as any plan takes them.
	Services *ServiceChoices `json:"services,omitempty"`
	// A repeated migration plan must preserve review-only mode too, even
	// when the workspace has since opted into staging.
	Schedules *ScheduleChoices `json:"schedules,omitempty"`
	// Escalations are the operator's choices about escalations, or nil for
	// a version that recorded none. A repeated plan sends the policies
	// that PagerDuty lists no team for to the same team, also when only a
	// flag of the plan on screen named it.
	Escalations *EscalationChoices `json:"escalations,omitempty"`
}

type EscalationChoices struct {
	OwnerTeam string `json:"owner_team"`
}

type ScheduleChoices struct {
	Mode   string `json:"mode"`
	Owners string `json:"owners"`
	Widen  string `json:"widen,omitempty"`
}

// ServiceChoices are the four settings that hold the operator's choices
// about services, each as the plan was given it. How a setting reads is
// the services step's to say, so the record puts none in another form: a
// plan that repeats it must read the same choices.
type ServiceChoices struct {
	Owners  string `json:"owners"`
	Exclude string `json:"exclude"`
	Defer   string `json:"defer"`
	Create  string `json:"create"`
}

// PlanResult is what Plan made.
type PlanResult struct {
	Version *PlanVersion
	// Unchanged means the plan does the same as the latest version, so no
	// new version was written and Version is the latest one.
	Unchanged bool
}

// ErrStepFault means a step planned something the engine cannot take: an
// item outside its own keys, a message about an item it did not plan, or a
// plan that fails review's checks. plan stops with it, because it is a fault
// in the step, not in the data.
var ErrStepFault = errors.New("a step planned something apply cannot run")

// Plan builds a plan from both reads with every step, orders it, and writes
// it as a new version with its review files, unless it does the same as the
// latest version. The reads' problems come first among its messages, so an
// incomplete read always carries its blocker. A create that an earlier run
// left beside objects its lookup could not attribute is blocked in a plan
// built from a JSM read from before that run.
func (e *Engine) Plan(ctx context.Context, pagerDuty, jsm *discover.Snapshot) (PlanResult, error) {
	if err := e.checkSteps(); err != nil {
		return PlanResult{}, err
	}
	if r, err := e.Unfinished(ctx); err != nil {
		return PlanResult{}, err
	} else if r != nil {
		return PlanResult{}, e.UnfinishedError(r)
	}
	mappings, err := e.mappings(ctx)
	if err != nil {
		return PlanResult{}, err
	}
	in := PlanInput{PagerDuty: pagerDuty, JSM: jsm, Mappings: mappings, Earlier: make(map[string]review.Item), ChooseDefault: e.ChooseDefault}
	var items []review.Item
	var previews []review.SchedulePreview
	msgs := append(pagerDuty.Problems(), jsm.Problems()...)
	for _, s := range e.Steps {
		planned, err := s.Plan(ctx, in)
		if err != nil {
			return PlanResult{}, fmt.Errorf("planning %s: %w", s.Name(), err)
		}
		if err := ownItems(s.Name(), planned); err != nil {
			return PlanResult{}, err
		}
		items = append(items, planned.Items...)
		for _, it := range planned.Items {
			in.Earlier[it.Key] = it
		}
		if planned.SchedulePreviews != nil {
			previews = planned.SchedulePreviews
		}
		msgs = append(msgs, planned.Messages...)
	}
	ordered, err := order(items)
	if err != nil {
		return PlanResult{}, err
	}
	// The skip of a create beside objects its lookup could not attribute
	// leaves the create to a plan that sees those objects. A JSM read from
	// before the run of that skip does not hold them, and the skip saved no
	// link that a step could go by. Sent from such a read, the create would
	// make its object a second time, or beside someone else's, so it is
	// blocked until JSM is read again.
	left, err := e.leftBesideObjects(ctx, jsm.ID())
	if err != nil {
		return PlanResult{}, err
	}
	for _, it := range ordered {
		if it.Action == review.Create && left[it.Key] {
			msgs = append(msgs, messages.Message{Class: messages.Blocker, Code: "jsm_read_older_than_skip", Item: it.Key,
				Text: "An earlier run ended this create by the operator's skip, beside objects in JSM that match it and that its " +
					"lookup could not attribute. The JSM read this plan is built from is from before that run, so it does not " +
					"hold those objects. Run plan again without --only, or with --only jsm, so that JSM is read again."})
		}
	}

	latest, err := e.LatestOfKind(ctx, e.ContactPlan)
	if err != nil {
		return PlanResult{}, err
	}
	next, err := e.nextVersion(ctx)
	if err != nil {
		return PlanResult{}, err
	}
	p := review.Plan{
		ContactPreview: e.ContactPlan && !review.HasContactActions(ordered),
		Version:        next,
		CreatedAt:      e.now(),
		Reads:          []review.Read{pagerDuty.Read(), jsm.Read()},
		Items:          ordered,
		Messages:       msgs,
	}
	if err := p.Check(); err != nil {
		return PlanResult{}, fmt.Errorf("%w: %w", ErrStepFault, err)
	}
	// Refresh evidence even when the approved plan can be reused. WriteArtifact
	// atomically replaces the report outside the immutable version directory.
	if previews != nil {
		if err := e.Workspace.WriteArtifact(review.SchedulePreviewFile, review.RenderSchedulePreviews(pagerDuty.Read(), previews)); err != nil {
			return PlanResult{}, err
		}
	}
	content, err := review.ContentHash(p)
	if err != nil {
		return PlanResult{}, err
	}
	if same, err := e.unchanged(ctx, latest, content, next); err != nil {
		return PlanResult{}, err
	} else if same {
		if err := e.selectVersion(ctx, latest.Version); err != nil {
			return PlanResult{}, err
		}
		// The version stays, and what it was last made with is this plan's:
		// the same plan came of it.
		if e.Settings != nil {
			made, err := e.sealedSettings(latest.Version)
			if err != nil {
				return PlanResult{}, err
			}
			if _, err := e.Store.DB().ExecContext(ctx, `UPDATE plan_versions SET made_with = ? WHERE version = ?`, made, latest.Version); err != nil {
				return PlanResult{}, err
			}
			settings := *e.Settings
			latest.MadeWith = &settings
		}
		// A version made before the count of undecided teams was kept gets
		// it now: it is the same plan, so the count is this one's.
		if _, err := e.Store.DB().ExecContext(ctx, `UPDATE plan_versions SET undecided_teams = ? WHERE version = ? AND undecided_teams IS NULL`,
			p.UndecidedTeams(), latest.Version); err != nil {
			return PlanResult{}, err
		}
		return PlanResult{Version: latest, Unchanged: true}, nil
	}

	var prev *review.Plan
	if latest != nil {
		prev = &latest.Plan
	}
	hash, err := review.WritePlanVersion(e.Workspace, p, prev)
	if err != nil {
		return PlanResult{}, err
	}
	data, err := review.Encode(p)
	if err != nil {
		return PlanResult{}, err
	}
	if review.Hash(data) != hash {
		return PlanResult{}, fmt.Errorf("plan v%d: plan.json changed while it was written", p.Version)
	}
	sealed, err := e.Store.Cipher().Seal(planRef(p.Version), data)
	if err != nil {
		return PlanResult{}, err
	}
	made, err := e.sealedSettings(p.Version)
	if err != nil {
		return PlanResult{}, err
	}
	sum := review.Summarize(p)
	v := &PlanVersion{
		Version: p.Version, Hash: hash, ContentHash: content, CreatedAt: p.CreatedAt,
		PagerDutyRead: pagerDuty.ID(), JSMRead: jsm.ID(),
		Calls: sum.Calls, Blockers: sum.Messages.Blockers, Warnings: sum.Messages.Warnings,
		Dir: review.PlanDir(p.Version), Plan: p,
	}
	_, err = e.Store.DB().ExecContext(ctx, `INSERT INTO plan_versions(version, hash, content_hash, created_at,
		pagerduty_read, jsm_read, calls, blockers, warnings, dir, plan, requires_mapping_review, contact_preview, contact_plan, made_with, undecided_teams, last_selected) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (SELECT COALESCE(max(last_selected), 0) + 1 FROM plan_versions))`,
		v.Version, v.Hash, v.ContentHash, formatTime(v.CreatedAt), v.PagerDutyRead, v.JSMRead,
		v.Calls, v.Blockers, v.Warnings, filepath.ToSlash(v.Dir), sealed, p.HasUserMappings(), p.ContactPreview, e.ContactPlan, made, p.UndecidedTeams())
	if err != nil {
		return PlanResult{}, err
	}
	// Read back as apply will, so the version returned is the one kept.
	if v, err = e.Version(ctx, v.Version); err != nil {
		return PlanResult{}, err
	}
	return PlanResult{Version: v}, nil
}

// unchanged reports whether p can stay the latest version instead of
// becoming a new one: it does the same, and the latest version can still be
// applied, or needs no applying. A version that already has a run is never
// run again, so a plan that still makes calls after it, such as every call
// of a run that failed for a permission fixed since, is a new version. So is
// any plan while a folder newer than the latest version is on disk: apply
// refuses until a version is newer than it. So is one whose folder lacks a
// review file: the operator reviews them, apply points at the acceptance
// template, and a version's folder is never written into again.
func (e *Engine) unchanged(ctx context.Context, latest *PlanVersion, content string, next int) (bool, error) {
	if latest == nil || latest.LegacyMappingExport || latest.ContentHash != content || latest.ContactPreview != latest.Plan.ContactPreview {
		return false, nil
	}
	if next > latest.Version+1 {
		orphan, err := e.unrecordedFolderAfter(ctx, latest.Version)
		if err != nil || orphan > latest.Version {
			return false, err
		}
	}
	dir := filepath.Join(e.Workspace.ArtifactsDir(), latest.Dir)
	data, err := os.ReadFile(filepath.Join(dir, review.PlanFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if review.Hash(data) != latest.Hash {
		return false, nil
	}
	for _, f := range latest.Plan.ReviewFiles() {
		if _, err := os.Stat(filepath.Join(dir, f)); errors.Is(err, os.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	if latest.Calls == 0 {
		return true, nil
	}
	// A fresh plan with identical items must replace an incompatible baseline.
	original, err := discover.Open(ctx, e.Store, latest.JSMRead)
	if err != nil {
		return false, err
	}
	if !original.MatchesReaders(e.readers()) {
		return false, nil
	}
	r, err := e.RunOf(ctx, latest.Version)
	return r == nil, err
}

// ownItems refuses items outside the step's own keys and messages about
// items the step did not plan: two steps planning the same key would make
// one item's results reach the other's dependents.
func ownItems(step string, planned Planned) error {
	own := make(map[string]bool, len(planned.Items))
	for _, it := range planned.Items {
		if !strings.HasPrefix(it.Key, step+"/") {
			return fmt.Errorf("%w: %s planned item %s, whose key is not %s/<id>", ErrStepFault, step, review.Quote(it.Key), step)
		}
		own[it.Key] = true
	}
	for _, m := range planned.Messages {
		if m.Item != "" && !own[m.Item] {
			return fmt.Errorf("%w: %s raised message %s about an item it did not plan", ErrStepFault, step, review.Quote(m.ID()))
		}
	}
	return nil
}

var versionDirRe = regexp.MustCompile(`^v(\d+)$`)

// nextVersion is one more than the highest version state.db or artifacts/
// knows. A folder state.db does not know is from a plan that crashed after
// writing it; its number is never used again, because the operator may have
// read its files.
func (e *Engine) nextVersion(ctx context.Context) (int, error) {
	var highest sql.NullInt64
	if err := e.Store.DB().QueryRowContext(ctx, `SELECT max(version) FROM plan_versions`).Scan(&highest); err != nil {
		return 0, err
	}
	onDisk, err := e.highestFolder(nil)
	if err != nil {
		return 0, err
	}
	return max(int(highest.Int64), onDisk) + 1, nil
}

// highestFolder returns the highest folder number, ignoring recorded versions
// when checking for a plan that crashed before its database insert.
func (e *Engine) highestFolder(recorded map[int]bool) (int, error) {
	entries, err := os.ReadDir(filepath.Join(e.Workspace.ArtifactsDir(), "plans"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	n := 0
	for _, d := range entries {
		if m := versionDirRe.FindStringSubmatch(d.Name()); m != nil && d.IsDir() {
			if v, err := strconv.Atoi(m[1]); err == nil && !recorded[v] {
				n = max(n, v)
			}
		}
	}
	return n, nil
}

// A newer recorded preview is harmless. An unrecorded folder could contain
// another identity review, even when a later preview was saved successfully.
func (e *Engine) unrecordedFolderAfter(ctx context.Context, version int) (int, error) {
	rows, err := e.Store.DB().QueryContext(ctx, `SELECT version FROM plan_versions WHERE version > ?`, version)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	recorded := map[int]bool{}
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return 0, err
		}
		recorded[n] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return e.highestFolder(recorded)
}

func planRef(version int) store.FieldRef {
	return store.FieldRef{Table: "plan_versions", Item: "v" + strconv.Itoa(version), Column: "plan"}
}

func settingsRef(version int) store.FieldRef {
	return store.FieldRef{Table: "plan_versions", Item: "v" + strconv.Itoa(version), Column: "made_with"}
}

// sealedSettings is what this invocation plans with, sealed for the
// version it is recorded with, or nil where the engine was given none.
func (e *Engine) sealedSettings(version int) ([]byte, error) {
	if e.Settings == nil {
		return nil, nil
	}
	data, err := json.Marshal(e.Settings)
	if err != nil {
		return nil, err
	}
	return e.Store.Cipher().Seal(settingsRef(version), data)
}

// Latest returns the plan most recently presented to the operator.
func (e *Engine) Latest(ctx context.Context) (*PlanVersion, error) {
	return e.findVersion(ctx, `SELECT version FROM plan_versions ORDER BY last_selected DESC, version DESC LIMIT 1`)
}

// LatestOfKind returns the newest version in the identity or contact history.
// Both actionable contact plans and read-only previews belong to the latter.
func (e *Engine) LatestOfKind(ctx context.Context, contacts bool) (*PlanVersion, error) {
	return e.findVersion(ctx, `SELECT version FROM plan_versions WHERE contact_plan = ? ORDER BY version DESC LIMIT 1`, contacts)
}

// Before returns the version v's diff compares it with: the latest one
// made before it in its own history, the identity's or the contacts'. It
// is nil for the first. Both histories share one count of versions, so it
// is not always the version one lower.
func (e *Engine) Before(ctx context.Context, v *PlanVersion) (*PlanVersion, error) {
	return e.findVersion(ctx, `SELECT version FROM plan_versions WHERE contact_plan = ? AND version < ?
		ORDER BY version DESC LIMIT 1`, v.ContactPlan, v.Version)
}

func (e *Engine) findVersion(ctx context.Context, query string, args ...any) (*PlanVersion, error) {
	var version int
	err := e.Store.DB().QueryRowContext(ctx, query, args...).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return e.Version(ctx, version)
}

func (e *Engine) selectVersion(ctx context.Context, version int) error {
	_, err := e.Store.DB().ExecContext(ctx, `UPDATE plan_versions SET last_selected =
		(SELECT max(last_selected) + 1 FROM plan_versions) WHERE version = ?`, version)
	return err
}

// ErrNoVersion means the workspace has no plan version of that number.
var ErrNoVersion = errors.New("the workspace has no such plan version")

// Version returns a plan version, with its plan read from state.db's sealed
// copy.
func (e *Engine) Version(ctx context.Context, version int) (*PlanVersion, error) {
	v := &PlanVersion{Version: version}
	var created, dir string
	var pd, jsm sql.NullInt64
	var sealed, made []byte
	err := e.Store.DB().QueryRowContext(ctx, `SELECT hash, content_hash, created_at, pagerduty_read, jsm_read,
		calls, blockers, warnings, dir, plan, requires_mapping_review IS NULL, contact_preview, contact_plan, made_with FROM plan_versions WHERE version = ?`, version).
		Scan(&v.Hash, &v.ContentHash, &created, &pd, &jsm, &v.Calls, &v.Blockers, &v.Warnings, &dir, &sealed, &v.LegacyMappingExport, &v.ContactPreview, &v.ContactPlan, &made)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("plan v%d: %w", version, ErrNoVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("plan v%d: %w", version, err)
	}
	v.PagerDutyRead, v.JSMRead, v.Dir = pd.Int64, jsm.Int64, filepath.FromSlash(dir)
	if v.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	data, err := e.Store.Cipher().Open(planRef(version), sealed)
	if err != nil {
		return nil, err
	}
	if review.Hash(data) != v.Hash {
		return nil, fmt.Errorf("plan v%d: state.db's copy of plan.json does not match its hash", version)
	}
	if v.Plan, err = review.Decode(data); err != nil {
		return nil, fmt.Errorf("plan v%d: %w", version, err)
	}
	if len(made) > 0 {
		data, err := e.Store.Cipher().Open(settingsRef(version), made)
		if err != nil {
			return nil, err
		}
		v.MadeWith = &PlanSettings{}
		if err := json.Unmarshal(data, v.MadeWith); err != nil {
			return nil, fmt.Errorf("plan v%d: what it was made with: %w", version, err)
		}
	}
	// Earlier contact builds did not persist a preview flag. Calls alone
	// cannot distinguish a read-only preview from a map-only plan.
	if v.ContactPlan && !v.ContactPreview && v.Calls == 0 && !review.HasContactActions(v.Plan.Items) {
		v.ContactPreview = true
	}
	return v, nil
}

// Blocked is the error for a plan version with blockers: exit code 3. It
// names the two places that show them: the review, for an operator at a
// terminal, and the version's risk queue, for everyone else. The review is
// named with the version: by itself it opens the plan shown last, which
// after plan --contacts is another.
func (e *Engine) Blocked(v *PlanVersion) error {
	them := "them"
	if v.Blockers == 1 {
		them = "it"
	}
	return messages.Blocked(fmt.Errorf("plan v%d has %s to fix first; '%s' shows %s, and so does %s",
		v.Version, messages.Quantity(v.Blockers, messages.Blocker), e.command(fmt.Sprintf("review --version %d", v.Version)), them,
		filepath.Join(store.ArtifactsDir, v.Dir, review.RiskQueueFile)))
}

// TeamSubjects are the PagerDuty teams plan version v was made for, as the
// step that plans them shows them for review, from the reads v was built
// from and the links as they are now. It returns none when no step takes
// choices for teams. A plan with blockers is shown too: a choice for a team
// may be what clears them.
func (e *Engine) TeamSubjects(ctx context.Context, v *PlanVersion) ([]review.TeamSubject, error) {
	if err := e.checkSteps(); err != nil {
		return nil, err
	}
	// The reads of a plan that ran are older than what the run wrote, so
	// the teams it created would be missing from the choices.
	if r, err := e.Unfinished(ctx); err != nil {
		return nil, err
	} else if r != nil {
		return nil, e.UnfinishedError(r)
	}
	if r, err := e.RunOf(ctx, v.Version); err != nil {
		return nil, err
	} else if r != nil {
		return nil, fmt.Errorf("%w: plan v%d was applied in an earlier run; run '%s' to read what changed since, then choose", ErrApplied, v.Version, e.command("plan"))
	}
	var in PlanInput
	for side, id := range map[review.Side]int64{review.PagerDuty: v.PagerDutyRead, review.JSM: v.JSMRead} {
		read, err := discover.Open(ctx, e.Store, id)
		if err != nil || !read.MatchesReaders(e.readers()) {
			// A plan of another build, or one whose read is gone: its
			// teams are not the ones a new plan would decide about.
			return nil, messages.ValidationFailed(fmt.Errorf("plan v%d has no %s read this build can show; run '%s' again", v.Version, side, e.command("plan")))
		}
		if side == review.PagerDuty {
			in.PagerDuty = read
		} else {
			in.JSM = read
		}
	}
	var err error
	if in.Mappings, err = e.mappings(ctx); err != nil {
		return nil, err
	}
	for _, s := range e.Steps {
		if r, ok := s.(TeamReviewer); ok {
			return r.TeamSubjects(ctx, in)
		}
	}
	return nil, nil
}

func (e *Engine) mappings(ctx context.Context) (Mappings, error) {
	// A journal row counts an attempt only for an item that makes a call, and
	// names the object the call ended with. The rows of every run are asked,
	// not only of the one that made the link last: a later run links the
	// object again with a map, which makes no call, and what a run made
	// stays what a run made.
	//
	// The read is that of the run the link names, which wrote it last. The
	// run is joined from the left: a link is what keeps the next plan from
	// making its object again, so one whose run the table does not have is
	// still a link, with no read known.
	rows, err := e.Store.DB().QueryContext(ctx,
		`SELECT m.pagerduty_type, m.pagerduty_id, m.jsm_type, m.jsm_id, m.run_id, m.item_key, c.item_key IS NOT NULL,
			COALESCE(r.jsm_read, 0)
		FROM mappings m LEFT JOIN (
			SELECT DISTINCT item_key, jsm_type, jsm_id FROM journal WHERE state = ? AND attempt > 0
		) c ON c.item_key = m.item_key AND c.jsm_type = m.jsm_type AND c.jsm_id = m.jsm_id
		LEFT JOIN runs r ON r.id = m.run_id`, string(review.Done))
	if err != nil {
		return Mappings{}, err
	}
	defer func() { _ = rows.Close() }()
	m := Mappings{byPD: map[mappingKey]Mapping{}}
	for rows.Next() {
		var l Mapping
		if err := rows.Scan(&l.PagerDuty.Type, &l.PagerDuty.ID, &l.JSM.Type, &l.JSM.ID, &l.RunID, &l.Item, &l.Called, &l.NewerThanJSMRead); err != nil {
			return Mappings{}, err
		}
		m.byPD[mappingKey{l.PagerDuty.Type, l.PagerDuty.ID, l.JSM.Type}] = l
	}
	if err := rows.Err(); err != nil {
		return Mappings{}, err
	}
	// A mapping only describes successes. A newer attempt can supersede
	// one without producing a link, including after a partial update.
	attempts, err := e.Store.DB().QueryContext(ctx, `SELECT j.item_key, j.run_id, r.plan_version, r.jsm_read, r.last_read_at_start,
			j.state, COALESCE(j.jsm_type, ''), COALESCE(j.jsm_id, ''), j.seq, j.receipt
		FROM journal j JOIN runs r ON r.id = j.run_id
		WHERE j.attempt > 0 ORDER BY r.plan_version, j.seq`)
	if err != nil {
		return Mappings{}, err
	}
	defer func() { _ = attempts.Close() }()
	m.attempts = make(map[string]Attempt)
	for attempts.Next() {
		var a Attempt
		var seq int
		var sealed []byte
		if err := attempts.Scan(&a.Item, &a.RunID, &a.PlanVersion, &a.JSMRead, &a.LastReadAtStart, &a.State, &a.JSM.Type, &a.JSM.ID, &seq, &sealed); err != nil {
			return Mappings{}, err
		}
		if sealed != nil {
			a.Receipt, err = e.Store.Cipher().Open(receiptRef(a.RunID, seq), sealed)
			if err != nil {
				return Mappings{}, err
			}
		}
		m.attempts[a.Item] = a
	}
	return m, attempts.Err()
}

// leftBesideObjects are the keys of the creates that ended by the operator's
// skip beside objects a lookup could not attribute, in every run that the
// JSM read with ID jsmRead is from before: a run that compared with that
// read or with a newer one (RunInfo.JSMRead). As for
// Mapping.NewerThanJSMRead, the comparison holds in this direction only.
// Only the journal of a run in which an item failed is opened, and a plan
// from a new JSM read finds no such run.
func (e *Engine) leftBesideObjects(ctx context.Context, jsmRead int64) (map[string]bool, error) {
	ids, err := e.Store.DB().QueryContext(ctx, `SELECT id FROM runs WHERE jsm_read >= ? AND EXISTS (
		SELECT 1 FROM journal j WHERE j.run_id = runs.id AND j.state = ?)`, jsmRead, string(review.Failed))
	if err != nil {
		return nil, err
	}
	var runs []string
	for ids.Next() {
		var id string
		if err := ids.Scan(&id); err != nil {
			_ = ids.Close()
			return nil, err
		}
		runs = append(runs, id)
	}
	if err := errors.Join(ids.Err(), ids.Close()); err != nil {
		return nil, err
	}
	left := map[string]bool{}
	for _, id := range runs {
		j, err := e.readJournal(ctx, id)
		if err != nil {
			return nil, err
		}
		for key, last := range j.latest {
			if slices.ContainsFunc(last.msgs, func(m messages.Message) bool { return m.Code == "create_skipped_unattributed" }) {
				left[key] = true
			}
		}
	}
	return left, nil
}
