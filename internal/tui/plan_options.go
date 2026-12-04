package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
)

// PlanOptions are what a plan is made with: the settings an operator
// otherwise gives plan as flags.
type PlanOptions struct {
	// Provisioning says who grants JSM access on the site: nobody through
	// this tool for "", whose plan is for review only, the migration admin
	// by invitation for "non-scim", and an identity provider for "scim".
	Provisioning string
	// Stakeholders are the PagerDuty IDs of the stakeholders to plan
	// standard JSM access for, separated by commas. The others are left
	// out.
	Stakeholders string
	// Only is the one side to read again, "pagerduty" or "jsm". It is
	// empty for a plan that reads both.
	Only string
	// Contacts plans the users' contacts instead of the migration, as plan
	// --contacts does.
	Contacts bool
}

// The fields of the form a new plan is asked for with, in its order.
const (
	provisioningField = iota
	stakeholdersField
	onlyField
	contactsField
	planFields
)

// planChoice is one value a field of the form turns through: how it is
// given to plan, how the form names it, and what choosing it means.
type planChoice struct{ value, name, means string }

// planChoices are the values of each field that is chosen, not typed.
var planChoices = map[int][]planChoice{
	provisioningField: {
		{"", "nobody: a plan to review only", "The plan proposes a mapping for each user, to review. Apply invites nobody and grants no access."},
		{"non-scim", "the migration admin, by invitation (non-SCIM)", "The plan proposes an invitation for each login that needs JSM access. Apply sends the ones you accept, and each can use an agent seat."},
		{"scim", "the identity provider (SCIM)", "The plan leaves access to the identity provider: it names the users to provision there, and maps those who have access."},
	},
	onlyField: {
		{"", "PagerDuty and JSM", "Both accounts are read again."},
		{"pagerduty", "PagerDuty only", "PagerDuty is read again, and the latest JSM read of this workspace is used with it."},
		{"jsm", "JSM only", "JSM is read again, and the latest PagerDuty read of this workspace is used with it."},
	},
	contactsField: {
		{"", "the migration", "The plan is the one apply runs."},
		{"contacts", "the users' contacts", "The plan creates or maps the contact methods of the users whose mappings are verified in this workspace, and previews their notification rules. Where it finds nothing to create or map, it is a read-only preview."},
	},
}

// planLabels name the fields, as a question each.
var planLabels = [planFields]string{"Who grants JSM access", "Stakeholders to include", "Read", "Plan"}

const stakeholdersMeans = "The PagerDuty IDs of the stakeholders to plan standard JSM access for, separated by commas. Every other stakeholder is left out."

// planSettingsSaved says which of the settings outlive the plan.
const planSettingsSaved = "A change to who grants access or to the stakeholders is saved in config.yaml for this workspace, for apply and for the plans after this one."

// chosen is the value of a field that is chosen, as plan takes it.
func (o PlanOptions) chosen(field int) string {
	switch field {
	case provisioningField:
		return o.Provisioning
	case onlyField:
		return o.Only
	case contactsField:
		if o.Contacts {
			return "contacts"
		}
	}
	return ""
}

// choose sets a field that is chosen to a value.
func (o PlanOptions) choose(field int, value string) PlanOptions {
	switch field {
	case provisioningField:
		o.Provisioning = value
	case onlyField:
		o.Only = value
	case contactsField:
		o.Contacts = value == "contacts"
	}
	return o
}

// choice is the value a field is on, among those it turns through. A value
// the form does not know, as a setting typed into config.yaml can be, is
// shown as it is.
func (o PlanOptions) choice(field int) planChoice {
	value := o.chosen(field)
	for _, c := range planChoices[field] {
		if c.value == value {
			return c
		}
	}
	return planChoice{value, value, "This is not a value plan knows: turn to one it does."}
}

// turned is the options with a field turned to the next of its values, or
// to the one before.
func (o PlanOptions) turned(field, step int) PlanOptions {
	all := planChoices[field]
	if len(all) == 0 {
		return o
	}
	at := slices.IndexFunc(all, func(c planChoice) bool { return c.value == o.chosen(field) })
	return o.choose(field, all[((at+step)%len(all)+len(all))%len(all)].value)
}

// optionsKey takes a key of the form a new plan is asked for with. The
// arrows move among the fields and turn the one under the cursor, the
// stakeholders are typed, Enter plans and Esc goes back to the front page.
func (m planModel) optionsKey(key, text string) planModel {
	switch key {
	case "up", "shift+tab":
		m.field = max(m.field-1, 0)
	case "down", "tab":
		m.field = min(m.field+1, planFields-1)
	case "left":
		m.options = m.options.turned(m.field, -1)
	case "right":
		m.options = m.options.turned(m.field, 1)
	case "enter":
		m.options.Stakeholders = stakeholderIDs(m.options.Stakeholders)
		m.next, m.done = NextPlan, true
	case "esc":
		m.planning = false
	case "backspace":
		if r := []rune(m.options.Stakeholders); m.field == stakeholdersField && len(r) > 0 {
			m.options.Stakeholders = string(r[:len(r)-1])
		}
	case "ctrl+u":
		if m.field == stakeholdersField {
			m.options.Stakeholders = ""
		}
	default:
		if m.field == stakeholdersField {
			m.options.Stakeholders += oneLine(text)
		}
	}
	return m
}

// stakeholderIDs is what was typed as IDs separated by commas: without the
// spaces around them and the empty ones between two commas.
func stakeholderIDs(typed string) string {
	var ids []string
	for _, id := range strings.Split(typed, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return strings.Join(ids, ",")
}

// renderOptions is the form a new plan is asked for with, in place of the
// front page: each setting on a line, the one under the cursor to change,
// and under them what its value means. A terminal too narrow for a setting
// and its longest value on one line has each value on a line of its own.
// Of stakeholders too many for their line, the end is on screen, where
// they are typed.
func (m planModel) renderOptions() frame {
	t := m.theme
	width, _ := m.size()
	labels, widest := 0, 0
	for field, l := range planLabels {
		labels = max(labels, lipgloss.Width(l))
		for _, c := range planChoices[field] {
			// With the marks around the one under the cursor.
			widest = max(widest, lipgloss.Width(c.name)+4)
		}
	}
	room, stacked := width-2-labels-2, false
	if room < widest {
		room, stacked = max(width-4, 1), true
	}
	lines := []string{t.Strong("Plan again"), ""}
	pin, means := -1, stakeholdersMeans
	for field, label := range planLabels {
		under := field == m.field
		cursor := "  "
		// A value is one line where it has the room, and goes on under
		// itself where even a line of its own is too short for it.
		var value []string
		switch {
		case field == stakeholdersField && under:
			value = []string{typedEnd(m.options.Stakeholders, max(room-1, 1)) + t.Paint(Note, "█")}
		case field == stakeholdersField && m.options.Stakeholders == "":
			value = []string{t.Paint(Muted, "none")}
		case field == stakeholdersField:
			value = []string{clip(m.options.Stakeholders, room)}
		case under:
			means = m.options.choice(field).means
			value = strings.Split(wrap(m.options.choice(field).name, max(room-4, 1)), "\n")
			for i := range value {
				value[i] = "  " + t.Strong(value[i])
			}
			value[0] = t.Paint(Note, "‹") + value[0][1:]
			value[len(value)-1] += " " + t.Paint(Note, "›")
		default:
			value = strings.Split(wrap(m.options.choice(field).name, room), "\n")
		}
		if under {
			cursor, pin = t.Paint(Note, ">")+" ", len(lines)
		}
		margin := "    "
		if stacked {
			lines = append(lines, cursor+clip(label, max(width-2, 1)), margin+value[0])
		} else {
			margin = strings.Repeat(" ", 2+labels+2)
			lines = append(lines, cursor+pad(label, labels)+"  "+value[0])
		}
		for _, more := range value[1:] {
			lines = append(lines, margin+more)
		}
	}
	lines = append(lines, "")
	lines = append(lines, strings.Split(wrap(means, width), "\n")...)
	lines = append(lines, "")
	lines = append(lines, wrappedLines(t, Muted, planSettingsSaved, width)...)
	if m.plan.OptionsNote != "" {
		lines = append(lines, wrappedLines(t, Caution, m.plan.OptionsNote, width)...)
	}
	return m.framed(lines, pin, m.notice, "↑/↓ move • ←/→ change • enter plan • esc back")
}

// optionsByLine asks for the settings of a new plan with numbered
// questions: first whether they stay as they are, and then each of them,
// with Enter keeping what it is. It returns false when the operator goes
// back instead.
func optionsByLine(ctx context.Context, ask lineQuestions, r PlanReview) (PlanOptions, bool, error) {
	o := r.Options
	lines := make([]string, planFields)
	for field, label := range planLabels {
		value := o.choice(field).name
		if field == stakeholdersField {
			if value = o.Stakeholders; value == "" {
				value = "none"
			}
		}
		lines[field] = fmt.Sprintf("%s: %s", label, value)
	}
	which, err := ask.choose(ctx, "Plan again with these settings? "+strings.Join(lines, ". ")+".", []Option{
		{Key: "same", Label: "Plan with these settings"}, {Key: "other", Label: "Change the settings first"}, {Key: "back", Label: "Back"},
	}, "same")
	if err != nil || which == "back" {
		return o, false, err
	}
	if which == "same" {
		return o, true, nil
	}
	for _, field := range []int{provisioningField, stakeholdersField, onlyField, contactsField} {
		if field == stakeholdersField {
			keeps := o.Stakeholders
			if keeps == "" {
				keeps = "none"
			}
			typed, err := ask.line(ctx, fmt.Sprintf("%s, as PagerDuty IDs separated by commas (Enter keeps %s, - for none)", planLabels[field], keeps))
			if err != nil {
				return o, false, err
			}
			switch typed = strings.TrimSpace(typed); typed {
			case "":
			case "-":
				o.Stakeholders = ""
			default:
				o.Stakeholders = stakeholderIDs(oneLine(typed))
			}
			continue
		}
		options := make([]Option, len(planChoices[field]))
		for i, c := range planChoices[field] {
			options[i] = Option{Key: c.value, Label: c.name + ". " + c.means}
		}
		value, err := ask.choose(ctx, planLabels[field]+"?", options, o.chosen(field))
		if err != nil {
			return o, false, err
		}
		o = o.choose(field, value)
	}
	return o, true, nil
}
