// Package schedules discovers the schedules visible to the migration operator.
package schedules

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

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
	ID        string      `json:"id"`
	Type      string      `json:"type"`
	Name      string      `json:"name"`
	Zone      string      `json:"time_zone"`
	Teams     []reference `json:"teams"`
	Policies  []reference `json:"escalation_policies"`
	Layers    []reference `json:"schedule_layers"`
	Rotations []reference `json:"rotations"`
}

type scheduleAPI struct {
	path, kind, label string
}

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
	for _, api := range []scheduleAPI{
		{"/schedules", "schedule", "v2"},
		{"/v3/schedules", "schedule_v3", "v3"},
	} {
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
		var detail struct {
			Schedule pdSchedule `json:"schedule"`
		}
		err := s.PD.Get(ctx, api.path+"/"+ref.ID, nil, &detail)
		var item inventory
		if err == nil {
			item, err = detail.Schedule.inventory(ref.ID, api)
		}
		if err != nil {
			// Even an unreadable schedule has an ID other domains may target.
			item = inventory{Name: messages.Clean(ref.Summary), Model: api.label, Partial: true}
			problems = append(problems, incomplete("reading schedule "+ref.ID, err))
		}
		if err := item.store(w, ref.ID); err != nil {
			problems = append(problems, err)
		}
	}
	return problems.err()
}

func (p pdSchedule) inventory(id string, api scheduleAPI) (inventory, error) {
	if p.ID != id || p.Type != api.kind {
		return inventory{}, errors.New("schedule detail has a different identity or model; refresh discovery")
	}
	if (api.label == "v2" && p.Layers == nil) || (api.label == "v3" && p.Rotations == nil) {
		return inventory{}, errors.New("schedule detail is missing its layers or rotations")
	}
	return inventory{
		Name: messages.Clean(p.Name), Zone: p.Zone, Model: api.label,
		Owners: p.Teams, Policies: p.Policies, Layers: p.Layers, Rotations: p.Rotations,
	}, nil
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
