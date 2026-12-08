package schedules

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

type Step struct {
	PD  *pd.Client
	Ops *ops.Client
}

func (Step) Name() string     { return "schedules" }
func (Step) ReadVersion() int { return 2 }

// A nil owner list means the source omitted ownership. The v2 preview
// retains the proposed rotations and evidence needed for operator review.
type inventory struct {
	Model     string
	Name      string
	Zone      string
	Owners    []reference
	Policies  []reference
	Layers    []reference // PagerDuty precedence order, highest first.
	Rotations []reference
	Enabled   *bool
	Partial   bool
	Preview   *preview `json:",omitempty"`
}

func (s Step) Read(ctx context.Context, side review.Side, w *discover.Writer) error {
	if side == review.PagerDuty {
		return s.readPagerDuty(ctx, w)
	}
	return s.readJSM(ctx, w)
}

func (i inventory) store(w *discover.Writer, id string) error {
	for _, group := range [][]reference{i.Owners, i.Policies, i.Layers, i.Rotations} {
		for _, ref := range group {
			if !validID(ref.ID) {
				partial := inventory{Name: i.Name, Model: i.Model, Partial: true}
				return errors.Join(fmt.Errorf("schedule %s has a missing or invalid referenced ID", id), w.Put("schedule", id, partial))
			}
		}
	}
	byID := func(a, b reference) int { return cmp.Compare(a.ID, b.ID) }
	slices.SortFunc(i.Owners, byID)
	slices.SortFunc(i.Policies, byID)
	slices.SortFunc(i.Rotations, byID)
	return w.Put("schedule", id, i)
}

func (s Step) readJSM(ctx context.Context, w *discover.Writer) error {
	type schedule struct {
		ID        string      `json:"id"`
		Name      string      `json:"name"`
		Zone      string      `json:"timezone"`
		Team      string      `json:"teamId"`
		Enabled   *bool       `json:"enabled"`
		Rotations []reference `json:"rotations"`
	}
	list, err := ops.List[schedule](ctx, s.Ops, ops.ListRequest{Path: "/v1/schedules", Query: url.Values{"expand": {"rotation"}}})
	var problems readProblems
	if err != nil {
		if len(list) == 0 {
			return fmt.Errorf("listing JSM schedules: %w", err)
		}
		problems = append(problems, incomplete("listing JSM schedules", err))
	}
	for _, t := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !validID(t.ID) {
			problems = append(problems, errors.New("JSM schedule list contains an invalid ID"))
			continue
		}
		// An expanded empty array is authoritative. If the expansion was
		// omitted, use the dedicated endpoint before declaring the row complete.
		rotations := t.Rotations
		var rotationErr error
		if rotations == nil {
			rotations, rotationErr = ops.List[reference](ctx, s.Ops, ops.ListRequest{Path: "/v1/schedules/" + t.ID + "/rotations"})
		}
		item := inventory{
			Name: messages.Clean(t.Name), Zone: t.Zone, Enabled: t.Enabled,
			Rotations: rotations, Owners: []reference{}, Partial: rotationErr != nil,
		}
		if t.Team != "" {
			item.Owners = append(item.Owners, reference{ID: t.Team})
		}
		if rotationErr != nil {
			problems = append(problems, incomplete("reading rotations of JSM schedule "+t.ID, rotationErr))
		}
		if err := item.store(w, t.ID); err != nil {
			problems = append(problems, err)
		}
	}
	return problems.err()
}

func (s Step) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	plan := run.Planned{SchedulePreviews: []review.SchedulePreview{}}
	for _, snap := range []*discover.Snapshot{in.PagerDuty, in.JSM} {
		rows, err := snap.List(ctx, s.Name(), "schedule")
		if err != nil {
			return plan, err
		}
		for _, row := range rows {
			var schedule inventory
			if err := json.Unmarshal(row.Payload, &schedule); err != nil {
				return plan, err
			}
			item := review.Item{Action: review.Skip}
			ref := &review.Ref{Type: "schedule", ID: row.ID}
			if snap.Side() == review.PagerDuty {
				item.Key = "schedules/" + row.ID
				item.PagerDuty = ref
				item.Summary = "PagerDuty " + modelName(schedule.Model) + " schedule " + schedule.Name
			} else {
				item.Key = "schedules/existing/" + row.ID
				item.JSM = ref
				item.Summary = "Existing JSM schedule " + schedule.Name
			}
			item.Summary = strings.TrimSpace(item.Summary) + " (inventory only)"
			item.Details = schedule.details()
			if snap.Side() == review.PagerDuty && schedule.Model == "v2" {
				lines := []string{"Coverage unverified. Schedule details were unavailable."}
				if schedule.Preview != nil {
					lines = schedule.Preview.details(schedule.Zone)
				}
				plan.SchedulePreviews = append(plan.SchedulePreviews, review.SchedulePreview{ID: row.ID, Details: lines})
				item.Details = append(item.Details, "See "+review.SchedulePreviewFile+" in the artifacts directory for the latest coverage check.")
			}
			plan.Items = append(plan.Items, item)
		}
	}
	unavailable, err := in.PagerDuty.List(ctx, s.Name(), "unavailable")
	if err != nil {
		return plan, err
	}
	for _, row := range unavailable {
		var note string
		if err := json.Unmarshal(row.Payload, &note); err != nil {
			return plan, err
		}
		plan.Messages = append(plan.Messages, messages.Message{Class: messages.Information, Code: "schedules_" + row.ID + "_unavailable", Text: note})
	}
	return plan, nil
}

func (i inventory) details() []string {
	var lines []string
	if i.Zone != "" {
		lines = append(lines, "Time zone: "+i.Zone)
	}
	switch {
	case i.Owners == nil:
		lines = append(lines, "Owner teams were not returned.")
	case len(i.Owners) == 0:
		lines = append(lines, "No owner team.")
	default:
		lines = append(lines, "Owner teams: "+ids(i.Owners))
	}
	if len(i.Policies) > 0 {
		lines = append(lines, "PagerDuty escalation policies: "+ids(i.Policies))
	}
	if i.Enabled != nil {
		if *i.Enabled {
			lines = append(lines, "Enabled in JSM.")
		} else {
			lines = append(lines, "Disabled in JSM.")
		}
	}
	parts, label, empty := i.Rotations, "Rotations", "No rotations."
	if i.Model == "v2" {
		parts, label, empty = i.Layers, "Layers, highest precedence first", "No layers."
	}
	if i.Partial {
		lines = append(lines, "Schedule inventory is incomplete.")
	}
	if len(parts) > 0 {
		lines = append(lines, label+": "+ids(parts))
	} else if !i.Partial {
		lines = append(lines, empty)
	}
	return lines
}

func ids(refs []reference) string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.ID
	}
	return strings.Join(out, ", ")
}

// Inventory items only appear in the review. None can create a mapping.
var errInventoryOnly = errors.New("schedule discovery has no executable items")

func (Step) Apply(context.Context, review.Item, run.Results) (run.Outcome, error) {
	return run.Outcome{}, errInventoryOnly
}

func (Step) Lookup(context.Context, review.Item, run.Results, *discover.Snapshot) (run.Lookup, error) {
	return run.Lookup{}, errInventoryOnly
}
