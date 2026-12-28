package schedules

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

type Step struct {
	PD    *pd.Client
	Ops   *ops.Client
	Stage bool
	// Cutover is set by an explicit verify or activate plan. Apply uses the reviewed item.
	Cutover string
	// Auto resolves the next action per schedule: stage what is missing, then
	// compare a fully staged schedule. It never enables one.
	Auto bool
	// Without verified users nothing can be staged, so Auto only previews.
	UsersVerified bool
	// Enable holds the schedules chosen for this plan. Auto enables a fully
	// staged one of them after its live check, and no other.
	Enable  map[string]bool
	Widen   map[string]bool
	Owners  map[string]string
	JSMPlan string
	// PolicyTargets reads only the current snapshot. The escalation step owns
	// the interpretation of policy levels and assignment strategies.
	PolicyTargets func(context.Context, run.PlanInput) (map[string]bool, error)
	policyTargets map[string]bool
	now           func() time.Time
}

func (Step) Name() string     { return "schedules" }
func (Step) ReadVersion() int { return 24 }

func (s Step) advances() bool { return s.Auto && s.UsersVerified }

// A review plan only reads. Every other mode proposes writes or live checks.
func (s Step) writes() bool { return s.Stage || s.Cutover != "" || s.advances() }

// Live checks of an enabled schedule change nothing in JSM, so automatic
// progression plans them as an explicit verify or activate plan does.
func (s Step) checks() bool { return s.Cutover != "" || s.advances() }

// Only these modes offer a verified active schedule to a new policy.
func (s Step) usesActive() bool { return s.Cutover == "activate" || s.advances() }

// A nil owner list means the source omitted ownership. The preview
// retains the proposed rotations and evidence needed for operator review.
type inventory struct {
	Model         string
	Name          string
	NameWithheld  bool   `json:",omitempty"`
	StagedFrom    string `json:",omitempty"`
	Zone          string
	Owners        []reference
	Policies      []reference
	Layers        []reference // PagerDuty precedence order, highest first.
	Rotations     []reference
	RotationEnds  map[string]time.Time `json:",omitempty"`
	RotationSizes map[string]int       `json:",omitempty"`
	OverrideEnds  map[string]time.Time `json:",omitempty"`
	Enabled       *bool
	Partial       bool
	Preview       *preview `json:",omitempty"`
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
	type rotationSummary struct {
		reference
		Participants []struct{} `json:"participants"`
		End          *time.Time `json:"endDate"`
	}
	type schedule struct {
		ID          string            `json:"id"`
		Name        string            `json:"name"`
		Description string            `json:"description"`
		Zone        string            `json:"timezone"`
		Team        string            `json:"teamId"`
		Enabled     *bool             `json:"enabled"`
		Rotations   []rotationSummary `json:"rotations"`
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
		source, marked := strings.CutPrefix(t.Description, stagedDescription)
		stagedHere := marked && validID(source)
		// Expanded references can omit participant counts and finite end dates.
		if rotations == nil || stagedHere && len(rotations) > 0 {
			rotations, rotationErr = ops.List[rotationSummary](ctx, s.Ops, ops.ListRequest{Path: "/v1/schedules/" + t.ID + "/rotations"})
		}
		item := inventory{
			Name: messages.Clean(t.Name), Zone: t.Zone, Enabled: t.Enabled,
			Owners: []reference{}, Partial: rotationErr != nil,
		}
		for _, r := range rotations {
			item.Rotations = append(item.Rotations, r.reference)
		}
		if stagedHere {
			item.StagedFrom = source
			item.RotationSizes = make(map[string]int, len(rotations))
			item.RotationEnds = make(map[string]time.Time)
			for _, r := range rotations {
				if r.End != nil {
					item.RotationEnds[r.ID] = *r.End
				}
				if r.Participants != nil {
					item.RotationSizes[r.ID] = len(r.Participants)
				}
			}
			item.OverrideEnds, err = s.readOverrideEnds(ctx, t.ID)
			if err != nil {
				item.Partial = true
				problems = append(problems, incomplete("reading overrides of JSM schedule "+t.ID, err))
			}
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

// Discovery needs only attribution and expiry, never responder details.
func (s Step) readOverrideEnds(ctx context.Context, scheduleID string) (map[string]time.Time, error) {
	type interval struct {
		Alias string    `json:"alias"`
		End   time.Time `json:"endDate"`
	}
	rows, err := ops.List[interval](ctx, s.Ops, ops.ListRequest{Path: schedulesPath + "/" + scheduleID + "/overrides"})
	if err != nil {
		return nil, err
	}
	ends := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		if !validID(row.Alias) || row.End.IsZero() {
			return nil, errors.New("override is missing a valid alias or end date")
		}
		if _, duplicate := ends[row.Alias]; duplicate {
			return nil, errors.New("override list contains a duplicate alias")
		}
		ends[row.Alias] = row.End
	}
	return ends, nil
}

func (s Step) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	plan := run.Planned{SchedulePreviews: []review.SchedulePreview{}}
	// A list of schedules to enable is a narrower request than the mode
	// that enables every matching one, which would not honour it.
	if len(s.Enable) != 0 && s.Cutover == "activate" {
		return plan, errors.New("schedules to enable were named in a plan that activates every matching schedule")
	}
	sources, targets := map[string]inventory{}, map[string]inventory{}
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
				sources[row.ID] = schedule
				item.Key = "schedules/" + row.ID
				item.PagerDuty = ref
				item.Summary = "PagerDuty " + modelName(schedule.Model) + " schedule " + schedule.Name
			} else {
				targets[row.ID] = schedule
				item.Key = "schedules/existing/" + row.ID
				item.JSM = ref
				item.Summary = "Existing JSM schedule " + schedule.Name
			}
			item.Summary = strings.TrimSpace(item.Summary) + " (inventory only)"
			item.Details = schedule.details()
			if snap.Side() == review.PagerDuty {
				lines := []string{"Coverage unverified. Schedule details were unavailable."}
				if schedule.Preview != nil {
					lines = schedule.Preview.details(schedule.Zone)
					if schedule.Preview.Problem == "" && schedule.Preview.Timing.needsWidening() {
						if s.writes() && s.Widen[row.ID] {
							lines = append(lines, "Widening the listed windows is selected for this plan.")
						} else if !s.writes() {
							lines = append(lines, "To select the displayed widening, plan with a user provisioning policy and without --schedules review, adding --widen-schedule-windows "+row.ID+".")
						} else {
							lines = append(lines, widenChoice(row.ID))
						}
					}
				}
				plan.SchedulePreviews = append(plan.SchedulePreviews, review.SchedulePreview{ID: row.ID, Details: lines, HasTimeChanges: schedule.Preview != nil && len(schedule.Preview.Timing) > 0})
				item.Details = append(item.Details, "See "+review.SchedulePreviewFile+" in the artifacts directory for the latest coverage check.")
			}
			plan.Items = append(plan.Items, item)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.Widen)) {
		if _, ok := sources[id]; !ok {
			plan.Messages = append(plan.Messages, messages.Message{Class: messages.Warning, Code: "invalid_schedule_widening", Text: "No PagerDuty schedule matched --widen-schedule-windows " + id + "."})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.Enable)) {
		if _, ok := sources[id]; !ok {
			plan.Messages = append(plan.Messages, messages.Message{Class: messages.Warning, Code: "invalid_schedule_activation", Text: "No PagerDuty schedule matched --activate-schedules " + id + "."})
		}
	}
	if len(s.Enable) != 0 && !s.advances() {
		plan.Messages = append(plan.Messages, messages.Message{Class: messages.Warning, Code: "unused_schedule_activation",
			Text: "The --activate-schedules setting applies only to a plan made in the default schedule mode, auto, with a user provisioning policy. This plan enables no schedule because of it."})
	}
	if s.Auto && !s.UsersVerified && len(sources) > 0 {
		plan.Messages = append(plan.Messages, messages.Message{Class: messages.Information, Code: "schedules_auto_needs_provisioning",
			Text: "Schedules are previewed only: staging them needs verified users. Choose --user-provisioning and plan again to stage them."})
	}
	if s.writes() {
		if (s.Cutover == "activate" || s.advances()) && s.PolicyTargets != nil {
			ids, err := s.PolicyTargets(ctx, in)
			if err != nil {
				return plan, err
			}
			s.policyTargets = ids
		}
		if err := s.stage(&plan, in, sources, targets); err != nil {
			return plan, err
		}
	} else if len(s.Owners) != 0 {
		plan.Messages = append(plan.Messages, messages.Message{Class: messages.Warning, Code: "unused_schedule_owners",
			Text: "The --schedule-owners setting has no effect in a plan that only previews schedules. Plan with a user provisioning policy and without --schedules review to apply these choices."})
	}
	if !s.writes() && len(s.Widen) != 0 {
		plan.Messages = append(plan.Messages, messages.Message{Class: messages.Warning, Code: "unused_schedule_widening",
			Text: "The --widen-schedule-windows setting has no effect in a plan that only previews schedules. Plan with a user provisioning policy and without --schedules review to apply these choices."})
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
