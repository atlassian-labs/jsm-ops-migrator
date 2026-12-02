package contacts

import (
	"fmt"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// AnnotateRun derives recovery tasks from the journal, including after resume.
// A successful guard can outlive every contact creation it protected.
func (*Step) AnnotateRun(plan review.Plan, record *review.Run) {
	if record.State == review.Running {
		return
	}
	type progress struct {
		first            int
		done, unresolved bool
	}
	byGuard := map[string]progress{}
	for i, it := range plan.Items {
		if it.Step() != "contacts" || it.Action != review.Create || len(it.DependsOn) != 1 {
			continue
		}
		key := it.DependsOn[0]
		p, seen := byGuard[key]
		if !seen {
			p.first = i
		}
		switch record.Entries[i].State {
		case review.Done:
			p.done = true
		case review.Pending, review.Unknown:
			p.unresolved = true
		}
		byGuard[key] = p
	}
	for i := range record.Entries {
		guard := &record.Entries[i]
		p, hasCreates := byGuard[guard.Key]
		if !hasCreates || p.done || guard.State != review.Done || guard.JSM == nil ||
			guard.JSM.Type != defaultRuleType || guard.PagerDuty == nil {
			continue
		}
		reason := "All dependent contact creates failed or were declined."
		if p.unresolved {
			reason = "No dependent contact create is confirmed yet. Check JSM before resuming the run."
		}
		// Attach the task to an unfinished contact so the CLI also shows it
		// alongside the cause of the failure.
		entry := &record.Entries[p.first]
		entry.Messages = append(entry.Messages, messages.Message{Class: messages.ManualTask, Code: "check_new_alert_delivery", Item: entry.Key,
			Text: fmt.Sprintf("This run disabled New Alert for PagerDuty user %s. %s Check alert delivery and re-enable New Alert in JSM if replacement rules are not ready.", guard.PagerDuty.ID, reason)})
	}
}
