package schedules

import (
	"fmt"
	"slices"
	"time"
)

// All members share one calendar. Generate its restrictions and dated pieces
// once, then give each concurrent member a stable, individually overridable key.
func (p *preview) eventRotations(group string, event shiftEvent, loc *time.Location, notes *[]string) ([]rotation, error) {
	source := "rotation/" + group
	key := source + "/event/" + event.ID
	var simultaneous []string
	if event.Strategy.Type == "every_member_assignment_strategy" {
		if len(event.Strategy.Members) == 0 || event.Strategy.Turns != 0 {
			return nil, fmt.Errorf("invalid all-members assignment strategy")
		}
		for _, member := range event.Strategy.Members {
			id, err := member.participant()
			if err != nil {
				return nil, err
			}
			simultaneous = append(simultaneous, id)
		}
		slices.Sort(simultaneous)
		if len(slices.Compact(simultaneous)) != len(simultaneous) {
			return nil, fmt.Errorf("duplicate all-members assignment")
		}
		// Use one real member for the template so skipped turns remain noone.
		sample := simultaneous[len(simultaneous)-1]
		member := shiftMember{"user_member", sample}
		if sample == noOne {
			member = shiftMember{Type: "empty_member"}
		}
		event.Strategy = shiftStrategy{Type: "rotating_member_assignment_strategy", Turns: 1, Members: []shiftMember{member}}
	}
	ruleLines, dates, err := event.exceptionDates()
	if err != nil {
		return nil, err
	}
	event.Recurrence = ruleLines
	var changes timingChanges
	var eventNotes []string
	r, err := event.propose(p.Window, loc, source, dates, &changes, &eventNotes)
	if err != nil || len(r.Participants) == 0 {
		return nil, err
	}
	r.Layer, r.SourceKey, r.Name = source, key, "Event "+event.ID+" ("+group+")"
	parts := []rotation{r}
	if len(dates) > 0 {
		parts, err = event.datedRotations(r, dates, changes, p.Window)
		if err != nil {
			return nil, err
		}
	}
	parts = slices.DeleteFunc(parts, func(part rotation) bool { return part.EndDate != nil && !part.EndDate.After(p.Window.Start) })
	if len(parts) == 0 {
		return nil, nil
	}
	*notes = append(*notes, eventNotes...)
	if event.Start.Zone != loc.String() {
		*notes = append(*notes, fmt.Sprintf("%s uses %s. Converted its windows to %s.", r.Name, event.Start.Zone, loc))
	}
	for _, change := range changes {
		p.Timing.add(change)
	}
	if len(simultaneous) == 0 {
		return parts, nil
	}
	if len(simultaneous) > maxScheduleRotations/len(parts) {
		return nil, fmt.Errorf("all-members event exceeds the JSM rotation limit")
	}
	var result []rotation
	for _, part := range parts {
		for _, id := range simultaneous {
			clone := part
			suffix := "/member/" + id
			if id == noOne {
				suffix = "/empty"
			}
			clone.SourceKey += suffix
			clone.Name += " member " + id
			clone.ConcurrentEvent = key
			clone.Participants = slices.Clone(part.Participants)
			for i, who := range clone.Participants {
				if who != noOne {
					clone.Participants[i] = id
				}
			}
			result = append(result, clone)
		}
	}
	return result, nil
}
