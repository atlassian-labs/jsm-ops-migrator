package run

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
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
	Version, Calls, Blockers, Warnings        int
	// UndecidedTeams is how many PagerDuty teams the plan leaves out until
	// the operator chooses an Atlassian team for each.
	UndecidedTeams int
	// Dir is the version's folder, relative to artifacts/.
	Dir string
	// jsmReaders is what the JSM read the plan was built from recorded of
	// the steps that made it.
	jsmReaders sql.NullString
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
func (p PlanSummary) UnusableRead(formats string) bool {
	return p.Calls != 0 && !discover.MadeBy(p.jsmReaders, formats)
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
	err = db.QueryRowContext(ctx, `SELECT version, calls, blockers, warnings, dir FROM plan_versions
		ORDER BY version DESC LIMIT 1`).Scan(&p.Version, &p.Calls, &p.Blockers, &p.Warnings, &dir)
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
