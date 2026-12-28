package cli

import (
	"encoding/json"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// scheduleTimeline is the type the schedules step gives the item that
// compares a staged schedule with PagerDuty.
const scheduleTimeline = "schedule_timeline"

// scheduleEnables are the staged schedules the plan on screen only
// verifies, which a plan made from the review can enable. Only a plan of
// automatic progression offers them: it is the one mode that takes the
// choice per schedule, and its comparison item says what an enable touches.
func (s *reviewSession) scheduleEnables() []tui.ScheduleEnable {
	if c := s.scheduleChoices(); c == nil || c.Mode != "auto" {
		return nil
	}
	var out []tui.ScheduleEnable
	for _, it := range s.v.Plan.Items {
		id, ok := strings.CutSuffix(strings.TrimPrefix(it.Key, "schedules/"), "/verify")
		if !ok || it.Action != review.Verify || it.PagerDuty == nil || it.PagerDuty.Type != scheduleTimeline || it.Key != "schedules/"+id+"/verify" {
			continue
		}
		// The name is only a label. The ID is what the new plan is given.
		var named struct{ Name string }
		if err := json.Unmarshal(it.Payload, &named); err != nil || named.Name == "" {
			named.Name = id
		}
		out = append(out, tui.ScheduleEnable{ID: id, Name: named.Name, Details: it.Details})
	}
	return out
}
