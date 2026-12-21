package schedules

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
)

// Only the converted proposal enters the snapshot. Event names, comments,
// links and raw recurrence text stay out of both the journal and the review.
type shiftRotation struct {
	reference
	Events []shiftEvent `json:"events"`
}

type shiftTime struct {
	Date time.Time `json:"date_time"`
	Zone string    `json:"time_zone"`
}

type shiftEvent struct {
	reference
	Start      shiftTime     `json:"start_time"`
	End        shiftTime     `json:"end_time"`
	Since      time.Time     `json:"effective_since"`
	Until      time.Time     `json:"effective_until"`
	Recurrence []string      `json:"recurrence"`
	Strategy   shiftStrategy `json:"assignment_strategy"`
}

type shiftStrategy struct {
	Type    string        `json:"type"`
	Turns   int           `json:"shifts_per_member"`
	Members []shiftMember `json:"members"`
}

type shiftMember struct {
	Type string `json:"type"`
	User string `json:"user_id"`
}

// Outside the source ID alphabet. An empty slot consumes its turn even
// though there is nobody to verify or page.
const noOne = "(no one)"

func (m shiftMember) participant() (string, error) {
	switch {
	case m.Type == "empty_member" && m.User == "":
		return noOne, nil
	case m.Type == "user_member" && validID(m.User):
		return m.User, nil
	default:
		return "", fmt.Errorf("unknown or invalid shift member")
	}
}

type customShift struct {
	reference
	Start       time.Time `json:"start_time"`
	End         time.Time `json:"end_time"`
	Assignments []struct {
		Member shiftMember `json:"member"`
	} `json:"assignments"`
}

type shiftOverride struct {
	reference
	Rotation string      `json:"rotation_id"`
	Shift    string      `json:"custom_shift_id"`
	Start    time.Time   `json:"start_time"`
	End      time.Time   `json:"end_time"`
	From     shiftMember `json:"overridden_member"`
	To       shiftMember `json:"overriding_member"`
}

type computedShift struct {
	Start  time.Time   `json:"start_time"`
	End    time.Time   `json:"end_time"`
	Member shiftMember `json:"member"`
	Source struct {
		Rotation string `json:"rotation_id"`
		Shift    string `json:"shift_id"`
	} `json:"source"`
}

type scopedShift struct {
	Piece              bool `json:",omitempty"` // The interval ends before the source override; its end distinguishes journal entries.
	ID, Rotation, User string
	Start, End         time.Time
}

func (s Step) readShifts(ctx context.Context, path string, query url.Values, source pdSchedule, w period, loc *time.Location) preview {
	p := preview{Window: w, ShiftBased: true}
	if source.Final.Assignments == nil {
		p.Problem = "PagerDuty did not return computed shift assignments."
		return p
	}
	// These two endpoints take a time range, not offset/limit pagination.
	if err := s.readCustomShifts(ctx, path, query, &source); err != nil {
		p.Problem = "Could not read custom shifts. " + messages.Clean(err.Error())
		return p
	}
	overrides, err := s.shiftOverrides(ctx, path, query)
	if err != nil {
		p.Problem = "Could not read shift overrides. " + messages.Clean(err.Error())
		return p
	}
	if err := p.convertShifts(source, overrides, loc); err != nil {
		p.Problem = err.Error()
	}
	return p
}

func (s Step) shiftOverrides(ctx context.Context, path string, query url.Values) ([]shiftOverride, error) {
	var response struct{ Overrides []shiftOverride }
	if err := s.PD.Get(ctx, path+"/overrides", query, &response); err != nil {
		return nil, err
	}
	if response.Overrides == nil {
		return nil, fmt.Errorf("incomplete shift overrides")
	}
	return response.Overrides, nil
}

func (s Step) readCustomShifts(ctx context.Context, path string, query url.Values, source *pdSchedule) error {
	if source.Custom != nil {
		return nil
	}
	var response struct {
		Shifts []customShift `json:"custom_shifts"`
	}
	if err := s.PD.Get(ctx, path+"/custom_shifts", query, &response); err != nil {
		return err
	}
	if response.Shifts == nil {
		return fmt.Errorf("incomplete shift data: custom shifts were not returned")
	}
	source.Custom = response.Shifts
	return nil
}

func (p *preview) convertShifts(source pdSchedule, overrides []shiftOverride, loc *time.Location) error {
	if source.Custom == nil || overrides == nil || source.Final.Assignments == nil || source.Rotations == nil {
		return fmt.Errorf("incomplete shift data, custom shifts, overrides or computed assignments")
	}
	// Publish the proposal only after all of its source shapes convert.
	candidate := preview{Window: p.Window}
	rotations, notes, err := candidate.shiftRotations(source, loc)
	if err != nil {
		return err
	}
	p.Rotations, p.Notes, p.Timing = rotations, notes, candidate.Timing
	return p.verifyShifts(source.Final.Assignments, overrides, loc)
}

func (p *preview) shiftRotations(source pdSchedule, loc *time.Location) ([]rotation, []string, error) {
	var rotations []rotation
	var notes []string
	// Source IDs keep the journal keys stable when past events disappear.
	slices.SortFunc(source.Rotations, func(a, b shiftRotation) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(source.Custom, func(a, b customShift) int { return strings.Compare(a.ID, b.ID) })
	seen := map[string]bool{}
	for _, group := range source.Rotations {
		if !validID(group.ID) || seen[group.ID] || group.Events == nil {
			return nil, nil, fmt.Errorf("missing events or invalid rotation identity")
		}
		seen[group.ID] = true
		slices.SortFunc(group.Events, func(a, b shiftEvent) int {
			if order := a.Since.Compare(b.Since); order != 0 {
				return order
			}
			return strings.Compare(a.ID, b.ID)
		})
		events := map[string]bool{}
		for _, event := range group.Events {
			if !validID(event.ID) || events[event.ID] || event.Since.IsZero() || (!event.Until.IsZero() && !event.Until.After(event.Since)) {
				return nil, nil, fmt.Errorf("rotation %s has invalid event IDs or effective dates", group.ID)
			}
			events[event.ID] = true
			if !event.Until.IsZero() && !event.Until.After(p.Window.Start) {
				continue
			}
			r, err := event.propose(p.Window, loc, "rotation/"+group.ID, &p.Timing, &notes)
			if err != nil {
				return nil, nil, fmt.Errorf("rotation %s event %s: %w", group.ID, event.ID, err)
			}
			if r.EndDate != nil && !r.EndDate.After(p.Window.Start) {
				continue
			}
			r.Layer = "rotation/" + group.ID
			r.SourceKey = r.Layer + "/event/" + event.ID
			r.Name = "Event " + event.ID + " (" + group.ID + ")"
			if event.Start.Zone != loc.String() {
				notes = append(notes, fmt.Sprintf("%s uses %s. Converted its windows to %s.", r.Name, event.Start.Zone, loc))
			}
			rotations = append(rotations, r)
		}
	}
	for _, c := range source.Custom {
		if !validID(c.ID) || seen["custom/"+c.ID] || c.Start.IsZero() || !c.Start.Before(c.End) || len(c.Assignments) != 1 {
			return nil, nil, fmt.Errorf("invalid custom shift or assignment count")
		}
		key := "custom/" + c.ID
		seen[key] = true
		if !c.End.After(p.Window.Start) || !c.Start.Before(p.Window.End) {
			continue
		}
		user, err := c.Assignments[0].Member.participant()
		if err != nil {
			return nil, nil, fmt.Errorf("custom shift %s: %w", c.ID, err)
		}
		a, b := roundDate(c.Start), roundDate(c.End)
		if !a.Before(b) {
			return nil, nil, fmt.Errorf("custom shift %s rounds to an empty interval: %s–%s to %s–%s", c.ID, stamp(c.Start), stamp(c.End), stamp(a), stamp(b))
		}
		if !a.Equal(c.Start) || !b.Equal(c.End) {
			notes = append(notes, fmt.Sprintf("Custom shift %s: rounded %s–%s to %s–%s.", c.ID, stamp(c.Start), stamp(c.End), stamp(a), stamp(b)))
			p.Timing.add(timingChange{Source: key, Edge: "start", From: c.Start.UTC(), To: a})
			p.Timing.add(timingChange{Source: key, Edge: "end", From: c.End.UTC(), To: b})
		}
		c.Start, c.End = a, b
		rotations = append(rotations, rotation{Name: "Custom shift " + c.ID, Layer: key, SourceKey: key, Type: "daily", Length: 1, StartDate: c.Start, EndDate: &c.End, Participants: []string{user}})
	}
	participants := 0
	for _, r := range rotations {
		participants += len(r.Participants)
	}
	if len(rotations) > maxScheduleRotations || participants > maxScheduleParticipants {
		return nil, nil, fmt.Errorf("conversion exceeds the JSM schedule limit of 500 rotations or 1000 participants")
	}
	return rotations, notes, nil
}
