package contacts

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

func (s *Step) planUser(u identity, src sourceInventory, dst targetInventory) (run.Planned, error) {
	tier := s.tier
	key := "contacts/" + u.source
	var items []review.Item
	add := func(suffix string, action review.Action, text string) {
		items = append(items, review.Item{Key: key + "/" + suffix, Action: action, Summary: text})
	}
	preserve := s.preserveRules(u, dst)
	switch {
	case preserve:
		if dst.protectedRuleID != "" {
			add("rules", review.Manual, "Preserve the user's customized rules. The New Alert rule disabled by a previous run is still off. Check delivery before cutover.")
		} else {
			add("rules", review.Manual, "Preserve existing JSM rules. Adding an email or voice contact may add an immediate step to the default New Alert rule.")
		}
	case dst.RuleState == "custom":
		text := "This workspace began with empty or untouched JSM rules. Review each event's current settings in the notification rule plan."
		if dst.protectedRuleID != "" {
			text += " The New Alert rule disabled by this workspace is still off."
		}
		add("rules", review.Manual, text)
	case dst.RuleState == "defaults":
		add("rules", review.Manual, "Untouched JSM defaults. When replacing create-alert rules, disable the default New Alert rule before adding contacts. Review the proposed rules while disabled.")
	case dst.RuleState == "protected":
		add("rules", review.Manual, "A previous run disabled the default New Alert rule. Review the proposed rules before cutover.")
	case dst.RuleState == "empty":
		add("rules", review.Manual, "No existing JSM rules. Review the proposed disabled rules.")
	}
	var warnings []messages.Message
	if src.HighOnly {
		add("urgency", review.Skip, "PagerDuty returned only high-urgency rules because the account lacks low urgency.")
	}
	if src.StatusUnavailable {
		add("status-updates", review.Skip, "The PagerDuty plan does not include status-update rules.")
	}
	items, usable, writes := planContacts(u, src, dst, tier, preserve, items)
	replaceAlerts := !preserve && dst.RuleState != "custom" && tier != "free" && slices.ContainsFunc(src.Rules, func(r rule) bool {
		return (r.Kind == "high" || r.Kind == "low") && usable[r.ContactID]
	})
	var guard *review.Item
	guardKey := key + "/disable-new-alert"
	if len(writes) > 0 && replaceAlerts && dst.RuleState == "defaults" {
		if !safeSegment(dst.NewAlertID) {
			return run.Planned{}, fmt.Errorf("default New Alert rule needs a fresh read")
		}
		spec := contactWrite{User: u.source, Account: u.target, RuleID: dst.NewAlertID, Tier: tier}
		for _, wr := range writes {
			if items[wr.index].Action == review.Create {
				spec.Candidates = append(spec.Candidates, wr.contact)
			}
		}
		payload, err := json.Marshal(spec)
		if err != nil {
			return run.Planned{}, err
		}
		guard = &review.Item{Key: guardKey, Action: review.Update, PagerDuty: &review.Ref{Type: "user", ID: u.source}, JSM: &review.Ref{Type: defaultRuleType, ID: dst.NewAlertID}, Payload: payload,
			Summary: "Disable the untouched default New Alert rule before creating contacts."}
		warnings = append(warnings, messages.Message{Class: messages.Warning, Code: "disable_new_alert", Item: guardKey, Text: "New Alert will stay disabled after contacts are created. Arrange alternative alert delivery until cutover, or re-enable the rule in JSM."})
	}
	for _, wr := range writes {
		i, c := wr.index, wr.contact
		spec := contactWrite{User: u.source, Account: u.target, Method: c.Method, Match: c.Match, Tier: tier,
			RuleID: dst.protectedRuleID, ReplaceAlerts: replaceAlerts || dst.protectedRuleID != ""}
		if guard != nil && items[i].Action == review.Create {
			spec.RuleID = dst.NewAlertID
			items[i].DependsOn = []string{guardKey}
		}
		payload, err := json.Marshal(spec)
		if err != nil {
			return run.Planned{}, err
		}
		items[i].Payload = payload
		if !spec.ReplaceAlerts && items[i].Action == review.Create && (c.Method == "email" || c.Method == "voice") {
			warnings = append(warnings, messages.Message{Class: messages.Warning, Code: "default_contact_step", Item: items[i].Key, Text: "JSM may immediately add a notification step to this user's default New Alert rule when the contact is created."})
		}
	}
	if guard != nil {
		items = append([]review.Item{*guard}, items...)
	}
	for _, r := range src.Rules {
		action := review.Manual
		why := ""
		switch {
		case r.Kind == "status-update":
			action = review.Skip
			why = "PagerDuty status-update rules have no JSM equivalent."
		case preserve:
			action = review.Skip
			why = "Preserve the user's existing JSM rules."
		case dst.RuleState == "custom":
			why = "Review this event and any operator edits with plan --notification-rules."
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
	return run.Planned{Items: items, Messages: warnings}, nil
}

// Reserve limited contact slots for migratable rules. Keep the source ID
// order within each group so a repeated preview makes the same choices.
func contactsByRuleUse(src sourceInventory, tier string, preserveRules bool) []contact {
	if preserveRules {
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

type contactCandidate struct {
	index   int
	contact contact
}

// Both plan modes use the same allocation order and skip decisions.
func planContacts(u identity, src sourceInventory, dst targetInventory, tier string, preserveRules bool, items []review.Item) ([]review.Item, map[string]bool, []contactCandidate) {
	key := "contacts/" + u.source
	usable := map[string]bool{}
	proposed := map[string]map[string]string{}
	var writes []contactCandidate
	for _, c := range contactsByRuleUse(src, tier, preserveRules) {
		why := c.Skip
		action := review.Skip
		existing := dst.Existing[c.Method]
		match := slices.IndexFunc(existing, func(e existingContact) bool { return e.Match == c.Match })
		item := review.Item{Key: key + "/contact/" + c.ID}
		switch {
		case why != "":
		case c.Method == "voice" && tier == "free":
			why = "Voice notifications require a paid JSM plan."
		case match >= 0:
			if slices.ContainsFunc(existing[match+1:], func(e existingContact) bool { return e.Match == c.Match }) {
				why = "Multiple JSM contacts match this destination. Review the duplicates."
				break
			}
			usable[c.ID] = true
			action = review.Map
			item.JSM = &review.Ref{Type: "contact", ID: existing[match].ID}
			why = "Reuse the matching destination."
			if existing[match].Enabled == nil {
				why += " JSM did not report whether the contact is enabled."
			} else if !*existing[match].Enabled {
				why += " The JSM contact is disabled. Check its status before activating rules."
			}
		case proposed[c.Method][c.Match] != "":
			usable[c.ID] = true
			action = review.Verify
			item.DependsOn = []string{proposed[c.Method][c.Match]}
			writes = append(writes, contactCandidate{len(items), c})
			why = "Reuse the destination already proposed for this user."
		case len(dst.Existing[c.Method])+len(proposed[c.Method]) >= 2:
			why = "The two contact slots for this method are already allocated."
		case c.Method == "email" && !dst.HasPrimaryEmail:
			action = review.Manual
			why = "The account email is not visible yet. Refresh JSM before allocating the additional email slot."
		default:
			usable[c.ID] = true
			if proposed[c.Method] == nil {
				proposed[c.Method] = make(map[string]string)
			}
			proposed[c.Method][c.Match] = item.Key
			writes = append(writes, contactCandidate{len(items), c})
			action = review.Create
			why = "Create this contact."
			if c.Method == "email" {
				why += " JSM checks the destination against its disposable-email policy on creation."
			}
			if c.Method == "sms" || c.Method == "voice" {
				why += " The user may need to verify the number before activation."
			}
		}
		if action == review.Map || action.Calls() {
			item.PagerDuty = &review.Ref{Type: "contact", ID: c.ID}
		}
		item.Action, item.Summary = action, c.Method+": "+why
		items = append(items, item)
	}
	return items, usable, writes
}
