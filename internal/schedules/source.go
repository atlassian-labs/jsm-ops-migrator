// Package schedules discovers the schedules visible to the migration operator.
package schedules

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// A source ID also becomes a path segment and part of a plan key.
var segment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type reference struct {
	ID string `json:"id"`
}

type pdSchedule struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	Zone      string          `json:"time_zone"`
	Teams     []reference     `json:"teams"`
	Policies  []reference     `json:"escalation_policies"`
	Layers    []layer         `json:"schedule_layers"`
	Rotations []shiftRotation `json:"rotations"`
	Custom    []customShift   `json:"custom_shifts"`
	Final     rendered        `json:"final_schedule"`
	Overrides rendered        `json:"overrides_subschedule"`
}

type scheduleAPI struct {
	path, kind, label string
}

var (
	layerAPI = scheduleAPI{"/schedules", "schedule", "v2"}
	shiftAPI = scheduleAPI{"/v3/schedules", "schedule_v3", "v3"}
)

func modelName(model string) string {
	if model == "v2" {
		return "layer-based (v2)"
	}
	return "shift-based (v3)"
}

// Keep every cause for classification while bounding the message printed in
// the terminal and risk queue when many schedules fail in the same read.
type readProblems []error

func (p readProblems) Unwrap() []error { return p }

func (p readProblems) Error() string {
	const limit = 3
	var lines []string
	for _, err := range p[:min(len(p), limit)] {
		lines = append(lines, err.Error())
	}
	if len(p) > limit {
		lines = append(lines, fmt.Sprintf("%d more problems", len(p)-limit))
	}
	return strings.Join(lines, ". ")
}

func (p readProblems) err() error {
	if len(p) == 0 {
		return nil
	}
	return p
}

// An upgraded schedule keeps its ID. Both reads share the same snapshot kind,
// and incompatible versions of the same ID make discovery incomplete.
func (s Step) readPagerDuty(ctx context.Context, w *discover.Writer) error {
	var problems readProblems
	seen := map[string]string{}
	for _, api := range []scheduleAPI{layerAPI, shiftAPI} {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.readCollection(ctx, w, api, seen); err != nil {
			problems = append(problems, fmt.Errorf("PagerDuty %s schedules: %w", api.label, err))
		}
	}
	return problems.err()
}

func (s Step) readCollection(ctx context.Context, w *discover.Writer, api scheduleAPI, seen map[string]string) error {
	type listedSchedule struct {
		ID      string `json:"id"`
		Summary string `json:"summary"`
		Zone    string `json:"time_zone"`
	}
	list, coverage, listErr := pd.List[listedSchedule](ctx, s.PD, pd.ListRequest{Path: api.path, Key: "schedules"})
	if len(list) == 0 && errors.Is(listErr, httperr.ErrNotInPlan) {
		// A plan may include one schedule model without including the other.
		return w.Put("unavailable", api.label, "The PagerDuty account's plan does not include "+modelName(api.label)+" schedules.")
	}
	var problems readProblems
	if listErr != nil {
		problems = append(problems, incomplete("listing schedules", listErr))
	} else if !coverage.Complete() {
		problems = append(problems, fmt.Errorf("read %d schedules of %d: %w", coverage.Read, coverage.Total, httperr.ErrPartial))
	}
	for _, ref := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !validID(ref.ID) {
			problems = append(problems, errors.New("schedule list contains an invalid ID"))
			continue
		}
		if previous, ok := seen[ref.ID]; ok {
			problems = append(problems, fmt.Errorf("schedule %s was listed twice (%s, %s); refresh discovery", ref.ID, previous, api.label))
			continue
		}
		seen[ref.ID] = api.label
		item, err := s.readSchedule(ctx, api, ref.ID, ref.Zone, w.StartedAt)
		if err != nil {
			// Even an unreadable schedule has an ID other domains may target.
			if item.Model == "" {
				item = inventory{Name: messages.Clean(ref.Summary), Model: api.label}
			}
			item.Partial = true
			problems = append(problems, incomplete("reading schedule "+ref.ID, err))
		}
		if err := item.store(w, ref.ID); err != nil {
			problems = append(problems, err)
		}
	}
	return problems.err()
}

// Restrictions are projected into the requested zone by PagerDuty. On list
// responses that omit the zone, obtain it before asking for a rendered window.
func (s Step) readSchedule(ctx context.Context, api scheduleAPI, id, zone string, now time.Time) (inventory, error) {
	path := api.path + "/" + id
	reported := zone
	inventoryOf := func(detail pdSchedule) (inventory, error) {
		item, err := detail.inventory(id, api)
		if err == nil && (reported == "" || detail.Zone != item.Zone) {
			reported = detail.Zone
		}
		return item, err
	}
	plain := func() (inventory, error) {
		detail, err := s.scheduleDetail(ctx, path, nil)
		if err != nil {
			return inventory{}, err
		}
		return inventoryOf(detail)
	}
	var item inventory
	if zone == "" {
		var err error
		item, err = plain()
		if err != nil {
			return item, err
		}
		zone = item.Zone
	}
	withPreview := func(p preview) (inventory, error) {
		if item.Model == "" {
			var err error
			item, err = plain()
			if err != nil {
				return item, err
			}
		}
		p.ShiftBased = api.label == "v3"
		if reported != item.Zone && api.zone(reported) == item.Zone {
			p.Notes = append(p.Notes, fmt.Sprintf("PagerDuty time zone %q maps to %s.", reported, item.Zone))
		}
		item.Preview = &p
		return item, nil
	}
	zone = api.zone(zone)
	loc, err := time.LoadLocation(zone)
	if zone == "" || zone == "Local" || err != nil {
		return withPreview(preview{Problem: fmt.Sprintf("Unknown schedule time zone %q. Choose an IANA time zone in PagerDuty and refresh discovery.", messages.Clean(reported))})
	}
	start := ceilSecond(now.In(loc))
	window := period{start.UTC(), start.AddDate(1, 0, 0).UTC()}
	query := url.Values{"since": {stamp(window.Start)}, "until": {stamp(window.End)}, "overflow": {"true"}, "time_zone": {zone}}
	if api.label == "v3" {
		query.Set("include[]", "final_schedule")
	}
	render := renderQuery(query, window.End)
	bounded, err := s.scheduleDetail(ctx, path, render)
	if err != nil {
		if ctx.Err() != nil {
			return item, ctx.Err()
		}
		return withPreview(preview{Window: window, Problem: "PagerDuty could not render the requested window. " + messages.Clean(err.Error())})
	}
	item, err = inventoryOf(bounded)
	if err != nil {
		return inventory{}, err
	}
	if item.Zone != zone {
		return withPreview(preview{Problem: "The schedule time zone changed during discovery. Refresh the PagerDuty read."})
	}
	var p preview
	if api.label == "v3" {
		render.Del("include[]")
		p = s.readShifts(ctx, path, render, bounded, window, loc)
	} else {
		bounded.Zone = item.Zone
		p = s.readV2Preview(ctx, path, query, bounded, window, &item, loc)
	}
	if ctx.Err() != nil {
		return item, ctx.Err()
	}
	return withPreview(p)
}

// A responder whose opening rounds backward can enter the comparison from
// beyond its right edge. Read the source through the largest backward move,
// including v3 overrides that could affect that opening, then clip to the plan.
func renderQuery(query url.Values, end time.Time) url.Values {
	render := maps.Clone(query)
	render.Set("until", stamp(ceilSecond(end.Add(16*time.Minute))))
	return render
}

func (s Step) scheduleDetail(ctx context.Context, path string, query url.Values) (pdSchedule, error) {
	var detail struct{ Schedule pdSchedule }
	err := s.PD.Get(ctx, path, query, &detail)
	return detail.Schedule, err
}

func (p pdSchedule) inventory(id string, api scheduleAPI) (inventory, error) {
	if p.ID != id || p.Type != api.kind {
		return inventory{}, errors.New("schedule detail has a different identity or model; refresh discovery")
	}
	if (api.label == "v2" && p.Layers == nil) || (api.label == "v3" && p.Rotations == nil) {
		return inventory{}, errors.New("schedule detail is missing its layers or rotations")
	}
	layers := make([]reference, len(p.Layers))
	for i, l := range p.Layers {
		layers[i] = l.reference
	}
	var rotations []reference
	for _, r := range p.Rotations {
		rotations = append(rotations, r.reference)
	}
	name := messages.Clean(p.Name)
	return inventory{
		Name: name, NameWithheld: name != p.Name, Zone: api.zone(p.Zone), Model: api.label,
		Owners: p.Teams, Policies: p.Policies, Layers: layers, Rotations: rotations,
	}, nil
}

// A schedule can keep its ID across a model change between plan and apply.
func (s Step) checkSourceModel(ctx context.Context, p proposal) (string, error) {
	const refresh = "Cannot confirm the planned PagerDuty schedule model. Refresh PagerDuty discovery and plan again."
	api := layerAPI
	if p.Model == shiftAPI.label {
		api = shiftAPI
	} else if p.Model != "" && p.Model != layerAPI.label {
		return refresh, nil
	}
	var detail struct {
		Schedule struct{ ID, Type string }
	}
	if err := s.PD.Get(ctx, api.path+"/"+p.Source, nil, &detail); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return refresh + " " + messages.Clean(err.Error()), nil
	}
	if detail.Schedule.ID != p.Source || detail.Schedule.Type != api.kind {
		return refresh, nil
	}
	return "", nil
}

func validID(id string) bool { return segment.MatchString(id) && len(review.ScreenID(id)) == 0 }

// A rejected detail or later page leaves a known collection incomplete, even
// when the individual call says the account's plan does not include it.
func incomplete(operation string, err error) error {
	if errors.Is(err, httperr.ErrNotInPlan) {
		return fmt.Errorf("%s: %v: %w", operation, err, httperr.ErrPartial)
	}
	return fmt.Errorf("%s: %w", operation, err)
}
