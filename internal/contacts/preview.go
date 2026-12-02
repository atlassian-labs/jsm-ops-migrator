package contacts

import (
	"fmt"
	"slices"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// preview produces review rows only. Even a proposed addition has no write
// payload; the CLI can never execute these proposals during apply or resume.
func preview(key string, src sourceInventory, dst targetInventory, tier string) []review.Item {
	var items []review.Item
	add := func(suffix string, action review.Action, text string) {
		items = append(items, review.Item{Key: key + "/" + suffix, Action: action, Summary: text})
	}
	switch dst.RuleState {
	case "custom":
		add("rules", review.Manual, "Preserve existing JSM rules. Adding an email or voice contact may add an immediate step to the default New Alert rule.")
	case "defaults":
		add("rules", review.Manual, "Untouched JSM defaults. When replacing create-alert rules, disable the default New Alert rule before adding contacts. Review the proposed rules while disabled.")
	case "empty":
		add("rules", review.Manual, "No existing JSM rules. Review the proposed disabled rules.")
	}
	usable := map[string]bool{}
	proposed := map[string][]string{}
	if src.HighOnly {
		add("urgency", review.Skip, "PagerDuty returned only high-urgency rules because the account lacks low urgency.")
	}
	if src.StatusUnavailable {
		add("status-updates", review.Skip, "The PagerDuty plan does not include status-update rules.")
	}
	for _, c := range contactsByRuleUse(src, dst.RuleState, tier) {
		why := c.Skip
		action := review.Skip
		existing := dst.Existing[c.Method]
		match := slices.IndexFunc(existing, func(e existingContact) bool { return e.Match == c.Match })
		switch {
		case why != "":
		case c.Method == "voice" && tier == "free":
			why = "Voice notifications require a paid JSM plan."
		case match >= 0:
			usable[c.ID] = true
			why = "Reuse the matching destination."
			if existing[match].Enabled == nil {
				why += " JSM did not report whether the contact is enabled."
			} else if !*existing[match].Enabled {
				why += " The JSM contact is disabled. Check its status before activating rules."
			}
		case slices.Contains(proposed[c.Method], c.Match):
			usable[c.ID] = true
			why = "Reuse the destination already proposed for this user."
		case len(dst.Existing[c.Method])+len(proposed[c.Method]) >= 2:
			why = "The two contact slots for this method are already allocated."
		case c.Method == "email" && !dst.HasPrimaryEmail:
			action = review.Manual
			why = "The account email is not visible yet. Refresh JSM before allocating the additional email slot."
		default:
			usable[c.ID] = true
			proposed[c.Method] = append(proposed[c.Method], c.Match)
			action = review.Manual
			why = "Propose adding this contact."
			if c.Method == "email" {
				why += " JSM checks the destination against its disposable-email policy on creation."
			}
			if c.Method == "sms" || c.Method == "voice" {
				why += " The user may need to verify the number before activation."
			}
		}
		add("contact/"+c.ID, action, c.Method+": "+why)
	}
	for _, r := range src.Rules {
		action := review.Manual
		why := ""
		switch {
		case r.Kind == "status-update":
			action = review.Skip
			why = "PagerDuty status-update rules have no JSM equivalent."
		case dst.RuleState == "custom":
			action = review.Skip
			why = "Preserve the user's existing JSM rules."
		case !usable[r.ContactID]:
			action = review.Skip
			why = "The referenced contact cannot be migrated."
		case r.Kind == "high" || r.Kind == "low":
			if tier == "free" {
				action = review.Skip
				why = "Report only: Free does not support additional create-alert rules."
			} else {
				label, order := "High urgency", 0
				if r.Kind == "low" {
					label, order = "Low urgency", 1
				}
				why = fmt.Sprintf("Propose a step in %s (order %d), contact %s, delay %d minutes.", label, order, r.ContactID, r.Minutes)
				if r.Kind == "low" {
					why += " Narrow the High urgency match-all rule by priority so lower priorities can reach Low urgency."
				}
			}
		case r.Kind == "oncall" || r.Kind == "offcall" || r.Kind == "both":
			event := map[string]string{"oncall": "schedule start", "offcall": "schedule end", "both": "schedule start and end"}[r.Kind]
			advance := nearestAdvance(r.Minutes)
			why = fmt.Sprintf("Propose %s, contact %s, %d minutes in advance.", event, r.ContactID, advance)
			if advance != r.Minutes {
				why += fmt.Sprintf(" Rounded from %d minutes.", r.Minutes)
			}
			if tier == "free" {
				why += " Merge into the default handoff rule for each event. Advance times apply to all its contacts."
			} else {
				why += " Use one disabled rule per event. Disable the matching default once its replacement exists."
			}
		default:
			action = review.Skip
			why = "Unsupported PagerDuty notification rule."
		}
		add("rule/"+r.Kind+"/"+r.ID, action, why)
	}
	return items
}

// Reserve limited contact slots for migratable rules. Keep the source ID
// order within each group so a repeated preview makes the same choices.
func contactsByRuleUse(src sourceInventory, ruleState, tier string) []contact {
	if ruleState == "custom" {
		return src.Contacts
	}
	used := map[string]bool{}
	for _, r := range src.Rules {
		switch r.Kind {
		case "high", "low":
			if tier != "free" {
				used[r.ContactID] = true
			}
		case "oncall", "offcall", "both":
			used[r.ContactID] = true
		}
	}
	var referenced, other []contact
	for _, c := range src.Contacts {
		if used[c.ID] {
			referenced = append(referenced, c)
		} else {
			other = append(other, c)
		}
	}
	return append(referenced, other...)
}

// Prefer the earlier reminder if an advance falls exactly between two choices.
func nearestAdvance(n int) int {
	best := 0
	for _, v := range []int{15, 60, 1440} {
		if n >= (best+v+1)/2 {
			best = v
		}
	}
	return best
}
