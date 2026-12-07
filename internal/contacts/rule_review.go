package contacts

import (
	"fmt"
	"slices"
	"strings"
)

func channelLabel(method string) string {
	if method == "sms" {
		return "SMS"
	}
	return method
}

func (s ruleStep) label() string {
	return channelLabel(s.Method) + " " + s.Target
}

func (s deliveryStep) label(dst targetInventory) string {
	// Older snapshots can contain a device identifier in Target. Only show
	// identifiers from the inventory of supported email, SMS and voice contacts.
	for _, method := range []string{"email", "sms", "voice"} {
		if slices.ContainsFunc(dst.Existing[method], func(c existingContact) bool { return c.ID == s.Target }) {
			return channelLabel(method) + " " + s.Target
		}
	}
	switch s.Method {
	case "push", "email", "sms", "voice":
		return "JSM " + channelLabel(s.Method) + " contact"
	default:
		return "JSM contact"
	}
}

func (v ruleView) stepChanges(proposed []ruleStep, dst targetInventory) []string {
	// A contact can appear more than once. Reserve unchanged occurrences first,
	// then pair remaining occurrences of the same target in delivery order.
	used := make([]bool, len(v.Steps))
	unchanged := make([]bool, len(proposed))
	reordered := false
	for i, next := range proposed {
		for j, old := range v.Steps {
			if !used[j] && old.Target == next.Target && old.Minutes == next.Minutes {
				used[j], unchanged[i] = true, true
				reordered = reordered || i != j
				break
			}
		}
	}
	var changes []string
	for i, next := range proposed {
		if unchanged[i] {
			continue
		}
		line := fmt.Sprintf("Added %s after %d min.", next.label(), next.Minutes)
		for j, old := range v.Steps {
			if !used[j] && old.Target == next.Target {
				used[j] = true
				line = fmt.Sprintf("Retimed %s from %d min to %d min.", next.label(), old.Minutes, next.Minutes)
				break
			}
		}
		changes = append(changes, line)
	}
	for i, old := range v.Steps {
		if !used[i] {
			changes = append(changes, fmt.Sprintf("Removed %s after %d min.", old.label(dst), old.Minutes))
		}
	}
	if len(changes) == 0 && reordered {
		changes = append(changes, "Reorder the existing delivery steps to match the proposed sequence.")
	}
	if !v.AllStepsEnabled {
		changes = append(changes, "All proposed steps will be enabled.")
	}
	return changes
}

func (op ruleWrite) handoffReminders() []string {
	var contacts []string
	for _, step := range op.Steps {
		contacts = append(contacts, step.label())
	}
	recipients := strings.Join(contacts, ", ")
	event := strings.TrimPrefix(op.Event, "schedule-")
	var lines []string
	for _, slot := range []struct {
		minutes int
		term    string
	}{{1440, "1 day"}, {60, "1 hour"}, {15, "15 minutes"}, {0, "Just"}} {
		if slices.Contains(op.Times, advanceLabel(slot.minutes)) {
			lines = append(lines, fmt.Sprintf("%s before shift %s — %s", slot.term, event, recipients))
		}
	}
	return lines
}
