package run

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
)

// Status is where a workspace stands, as state.db keeps it in clear.
type Status struct {
	// Plan is the latest plan version, or nil when there is none.
	Plan *PlanSummary
	// Run is the latest run, or nil when there is none.
	Run *RunInfo
	// Active is the run an apply or resume is making now, or nil.
	Active *ActiveRun
}

// PlanSummary is a plan version without its plan, which is sealed.
type PlanSummary struct {
	NeedsMappingApproval, LegacyMappingExport bool
	ContactPreview                            bool
	Version, Calls, Blockers, Warnings        int
	// UndecidedTeams is how many PagerDuty teams the plan leaves out until
	// the operator chooses an Atlassian team for each.
	UndecidedTeams int
	// Dir is the version's folder, relative to artifacts/.
	Dir string
	// jsmReaders is what the JSM read the plan was built from recorded of
	// the steps that made it.
	jsmReaders sql.NullString
	hash       string
}

// ReadOnlyContactPreview lets the menu recognize older contact plans without
// unlocking the workspace. A zero-call plan from the first contact writer
// may still record mappings. Its reviewed file distinguishes that case.
func (p PlanSummary) ReadOnlyContactPreview(ws *store.Workspace) (bool, error) {
	if p.ContactPreview || p.Calls != 0 || p.jsmReaders.String != "contacts@5" {
		return p.ContactPreview, nil
	}
	path := filepath.Join(ws.ArtifactsDir(), review.PlanDir(p.Version), review.PlanFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if review.Hash(data) != p.hash {
		return false, fmt.Errorf("%s differs from the saved plan", path)
	}
	plan, err := review.Decode(data)
	if err != nil {
		return false, err
	}
	return !review.HasContactActions(plan.Items), nil
}

// What stands between a plan and apply in its acceptance file, as the
// status tells it.
const (
	// AcceptanceMissing is a plan whose acceptance file is not there.
	AcceptanceMissing = "missing"
	// AcceptanceRefused is one whose file apply refuses whatever reasons
	// it is completed with.
	AcceptanceRefused = "refused"
)

// AcceptedWarnings counts the warnings of the plan that have a reason in
// the acceptance file of its folder, as the review shows them: a file
// apply would refuse whatever reasons it is completed with accepts none,
// so one for another plan, one with an entry for what is no warning of the
// plan and one with two entries for a warning count nothing. Like
// ReadOnlyContactPreview, it needs no key: the review files are not sealed,
// and it goes by plan.json only where that is the saved plan's. It is a
// count for the status. Apply checks the file whole.
func (p PlanSummary) AcceptedWarnings(ws *store.Workspace) int {
	accepted, _ := p.acceptance(ws)
	return accepted
}

// AcceptanceProblem says what apply would stop at in the plan's acceptance
// file before it asks anything: AcceptanceMissing, AcceptanceRefused, or
// nothing. Apply needs the file for a plan without a warning too, so a
// plan is ready only with one it takes. It says nothing where it cannot
// tell, as without the plan's own plan.json.
func (p PlanSummary) AcceptanceProblem(ws *store.Workspace) string {
	_, problem := p.acceptance(ws)
	return problem
}

func (p PlanSummary) acceptance(ws *store.Workspace) (accepted int, problem string) {
	dir := filepath.Join(ws.ArtifactsDir(), p.Dir)
	data, err := os.ReadFile(filepath.Join(dir, review.PlanFile))
	if err != nil || review.Hash(data) != p.hash {
		return 0, ""
	}
	plan, err := review.Decode(data)
	if err != nil {
		return 0, ""
	}
	file, err := os.ReadFile(filepath.Join(dir, review.AcceptanceTemplateFile))
	if errors.Is(err, os.ErrNotExist) {
		return 0, AcceptanceMissing
	}
	if err != nil {
		return 0, AcceptanceRefused
	}
	a, err := review.ParseAcceptance(file)
	if err != nil {
		return 0, AcceptanceRefused
	}
	reasons, err := a.Reasons(plan, p.hash)
	if err != nil {
		return 0, AcceptanceRefused
	}
	return len(reasons), ""
}

// ReadFormats names steps and the format each reads in, as a read records
// them, for UnusableRead.
func ReadFormats(steps []Step) string {
	return discover.Coverage((&Engine{Steps: steps}).readers())
}

// UnusableRead reports whether steps that read in the given formats cannot
// run the plan: it has calls, and other steps or read formats made the JSM
// read it was built from. Apply refuses such a plan, as CheckPlanRead does,
// and only a new plan gets past that.
func (p PlanSummary) UnusableRead(formats ...string) bool {
	return p.Calls != 0 && !slices.ContainsFunc(formats, func(f string) bool {
		return f != "" && discover.MadeBy(p.jsmReaders, f)
	})
}

// CheckReadFormats reports why no step that reads in one of the given
// formats can run v, as apply reports it once it has built its steps: v
// has calls, and other steps or read formats made the JSM read it was
// built from. Only a new plan gets past that. It needs neither a step nor
// a credential, as PlanSummary.UnusableRead needs none, and says nothing
// where no format is given.
func (e *Engine) CheckReadFormats(ctx context.Context, v *PlanVersion, formats ...string) error {
	formats = slices.DeleteFunc(slices.Clone(formats), func(f string) bool { return f == "" })
	if v.Calls == 0 || len(formats) == 0 {
		return nil
	}
	var made sql.NullString
	err := e.Store.DB().QueryRowContext(ctx, `SELECT readers FROM snapshot_reads WHERE id = ?`, v.JSMRead).Scan(&made)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if slices.ContainsFunc(formats, func(f string) bool { return discover.MadeBy(made, f) }) {
		return nil
	}
	return messages.ValidationFailed(fmt.Errorf("plan v%d uses a JSM snapshot from different steps or read formats; run plan again", v.Version))
}

// ReadStatus reads the latest plan version and run without the data key or
// the lock, so the menu and pause can show them while a run is being made,
// in a workspace whose key is behind a passphrase or the keychain. A run
// marked running that no command is making ended without marking itself,
// as in a crash, and is reported interrupted, as resume takes it.
func ReadStatus(ctx context.Context, ws *store.Workspace) (Status, error) {
	db, err := store.OpenReadOnly(ws)
	if errors.Is(err, store.ErrStateNotFound) {
		return Status{}, nil
	}
	if err != nil {
		return Status{}, err
	}
	defer func() { _ = db.Close() }()
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table'
		AND name IN ('plan_versions', 'runs')`).Scan(&tables); err != nil {
		return Status{}, fmt.Errorf("reading state.db: %w", err)
	}
	if tables < 2 {
		// A workspace no plan has used yet.
		return Status{}, nil
	}
	var s Status
	var p PlanSummary
	var dir string
	// The menu can open a workspace before a write command migrates it.
	var tracksPreviews bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('plan_versions') WHERE name = 'contact_preview')`).Scan(&tracksPreviews); err != nil {
		return Status{}, err
	}
	query := `SELECT version, calls, blockers, warnings, dir, hash, 0 FROM plan_versions ORDER BY version DESC LIMIT 1`
	if tracksPreviews {
		query = `SELECT version, calls, blockers, warnings, dir, hash, contact_preview FROM plan_versions
			ORDER BY last_selected DESC, version DESC LIMIT 1`
	}
	err = db.QueryRowContext(ctx, query).Scan(&p.Version, &p.Calls, &p.Blockers, &p.Warnings, &dir, &p.hash, &p.ContactPreview)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return Status{}, fmt.Errorf("reading state.db: %w", err)
	default:
		p.Dir = filepath.FromSlash(dir)
		// ReadStatus also runs before an older workspace has been migrated.
		var current bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('plan_versions') WHERE name = 'requires_mapping_review')`).Scan(&current); err != nil {
			return Status{}, err
		}
		// The same goes for the column a read records its steps in.
		var recorded bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('snapshot_reads') WHERE name = 'readers')`).Scan(&recorded); err != nil {
			return Status{}, err
		}
		if recorded {
			err := db.QueryRowContext(ctx, `SELECT r.readers FROM plan_versions p JOIN snapshot_reads r ON r.id = p.jsm_read
				WHERE p.version = ?`, p.Version).Scan(&p.jsmReaders)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return Status{}, fmt.Errorf("reading state.db: %w", err)
			}
		}
		if !tracksPreviews && p.Calls == 0 {
			switch p.jsmReaders.String {
			case "contacts@0", "contacts@1", "contacts@2", "contacts@3", "contacts@4":
				p.ContactPreview = true
			}
		}
		if current {
			err := db.QueryRowContext(ctx, `SELECT requires_mapping_review IS NULL AND a.plan_version IS NULL,
				COALESCE(requires_mapping_review, 0) AND a.plan_version IS NULL
				FROM plan_versions p LEFT JOIN mapping_approvals a ON a.plan_version = p.version WHERE p.version = ?`, p.Version).Scan(&p.LegacyMappingExport, &p.NeedsMappingApproval)
			if err != nil {
				return Status{}, err
			}
		} else {
			p.LegacyMappingExport = true
		}
		// And for the count of teams that wait for a choice.
		var counted bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('plan_versions') WHERE name = 'undecided_teams')`).Scan(&counted); err != nil {
			return Status{}, err
		}
		if counted {
			if err := db.QueryRowContext(ctx, `SELECT COALESCE(undecided_teams, 0) FROM plan_versions WHERE version = ?`, p.Version).Scan(&p.UndecidedTeams); err != nil {
				return Status{}, fmt.Errorf("reading state.db: %w", err)
			}
		}
		s.Plan = &p
	}
	// Runs apply increasing plan versions, even if the system clock moves back.
	if s.Run, err = queryRun(ctx, db, `1 = 1 ORDER BY plan_version DESC LIMIT 1`); err != nil {
		return Status{}, fmt.Errorf("reading state.db: %w", err)
	}
	if s.Run == nil || s.Run.State != review.Running {
		return s, nil
	}
	if s.Active, err = FindActive(ws); err != nil {
		return Status{}, err
	}
	if s.Active == nil || s.Active.RunID != s.Run.ID {
		s.Run.State = review.Interrupted
	}
	return s, nil
}
