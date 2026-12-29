package tui

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
)

// PlanOptions are what a plan is made with: the settings an operator
// otherwise gives plan as flags.
type PlanOptions struct {
	// Provisioning says who grants JSM access on the site: nobody through
	// this tool for "", which leaves users and teams for review, the migration admin
	// by invitation for "non-scim", and an identity provider for "scim".
	Provisioning string
	// Stakeholders are the PagerDuty IDs of the stakeholders to plan
	// standard JSM access for, separated by commas. The others are left
	// out.
	Stakeholders string
	// Only is the one side to read again, "pagerduty" or "jsm". It is
	// empty for a plan that reads both.
	Only string
	// Kind is the plan to make, as the flag of plan that asks for it is
	// named: the migration for "", and the users' contacts for "contacts".
	// The form offers no other, with one exception: where the plan on
	// screen was made as another kind, "notification-rules" or
	// "activate-notification-rules", it starts on that kind, to repeat it.
	// KindUnknown is a kind that is still to choose: the form plans
	// nothing before it is.
	Kind string
	// Repeat is that kind of the plan on screen, which the form offers
	// only to repeat. It is empty for the migration and the contacts, and
	// KindUnknown for a plan that did not record its kind and may have
	// been either: the form then offers both, and starts on neither.
	Repeat string
	// Enable are the PagerDuty IDs of the staged schedules the new plan
	// enables once their live check passes, separated by commas. It is
	// empty unless the operator chooses one: a plan only verifies them.
	Enable string
}

// ScheduleEnable is a staged schedule the form offers to enable: what the
// plan on screen says the enable touches, for the operator to decide by.
type ScheduleEnable struct {
	ID, Name string
	// Details are the destination, the owner, the policies that wait for
	// the schedule, and each ongoing override with its projected start.
	// The first says where the schedule goes: the form takes no choice of a
	// schedule it cannot show with that line.
	Details []string
}

// label names the schedule as the form lists it.
func (e ScheduleEnable) label() string {
	if e.Name == "" || e.Name == e.ID {
		return e.ID
	}
	return e.Name + " (" + e.ID + ")"
}

const (
	enableUnseen = "This terminal is too low to show which schedule this is and where it goes. Enlarge it to choose."
	enableNone   = "none: every staged schedule is only verified"
	enableMeans  = "Space chooses the schedule under the cursor, ← and → move among them. Apply enables a chosen schedule only if its live timelines match PagerDuty, and only verifies the others. The choice holds for the plan made here alone."
)

// enabled reports whether the form has id among the schedules to enable.
func (o PlanOptions) enabled(id string) bool {
	return slices.Contains(strings.Split(o.Enable, ","), id)
}

// toggled is the options with id chosen to enable, or no longer chosen.
// The IDs keep the order the form lists them in.
func (o PlanOptions) toggled(id string, offered []ScheduleEnable) PlanOptions {
	var ids []string
	for _, e := range offered {
		if o.enabled(e.ID) != (e.ID == id) {
			ids = append(ids, e.ID)
		}
	}
	o.Enable = strings.Join(ids, ",")
	return o
}

const enableKeys = "↑/↓ move • ←/→ schedule • space choose • enter plan • esc back"

// enableWindow is which of n schedules a list with room for rows lines
// shows, as a half-open range around the one under the cursor at, and
// whether it counts the ones it leaves out. Counting takes a line on each
// side. A list without room for that shows the one under the cursor alone.
func enableWindow(n, at, rows int) (from, to int, counted bool) {
	if n <= rows {
		return 0, n, false
	}
	if rows < 3 {
		at = min(at, n-1)
		return at, at + 1, false
	}
	shown := rows - 2
	from = min(max(at-shown/2, 0), n-shown)
	return from, from + shown, true
}

// lastField is the last field of the form: the schedules to enable are
// asked for only where the plan on screen has some to offer.
func (r PlanReview) lastField() int {
	if len(r.Enables) == 0 {
		return enableField - 1
	}
	return enableField
}

// lastField is the last field of the form as it stands: schedules are
// offered only for a plan of the migration, the one kind that holds them.
func (m planModel) lastField() int {
	if m.options.Kind != "" {
		return enableField - 1
	}
	return m.plan.lastField()
}

// The kinds of plan the form names.
const (
	KindContacts      = "contacts"
	KindRules         = "notification-rules"
	KindActivateRules = "activate-notification-rules"
	// KindUnknown is the kind of a plan that did not record it, as one an
	// earlier version of the tool made among the plans of the contacts.
	KindUnknown = "unknown"
)

// The fields of the form a new plan is asked for with, in its order.
const (
	provisioningField = iota
	stakeholdersField
	onlyField
	contactsField
	enableField
	planFields
)

// planChoice is one value a field of the form turns through: how it is
// given to plan, how the form names it, and what choosing it means.
type planChoice struct{ value, name, means string }

// planChoices are the values of each field that is chosen, not typed.
var planChoices = map[int][]planChoice{
	provisioningField: {
		{"", "nobody: users and teams are for review only", "The plan proposes a mapping for each user and lists the teams, to review. Apply invites nobody, grants no access and migrates no team. It still makes the plan's other calls, such as the ones that create services."},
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
		{KindContacts, "the users' contacts", "The plan creates or maps the contact methods of the users whose mappings are verified in this workspace, and previews their notification rules. Where it finds nothing to create or map, it is a read-only preview."},
	},
}

// repeatChoices are the kinds of plan the form offers only to repeat: the
// plan on screen was made as one, and planning something else in its
// place is a choice the operator makes, not what Enter does by itself.
var repeatChoices = map[string]planChoice{
	KindRules:         {KindRules, "the notification rules, as this plan", "The plan stages the notification rules of the users whose contacts are in JSM, disabled, as plan --notification-rules made the plan on screen."},
	KindActivateRules: {KindActivateRules, "the activation of the notification rules, as this plan", "The plan reviews the activation of the notification rules staged before, as plan --activate-notification-rules made the plan on screen."},
}

// eitherChoices are the same kinds for a plan that did not record which
// it was made as: the operator knows the command that made it, and chooses.
var eitherChoices = []planChoice{
	{KindRules, "the notification rules", "The plan stages the notification rules of the users whose contacts are in JSM, disabled, as plan --notification-rules does."},
	{KindActivateRules, "the activation of the notification rules", "The plan reviews the activation of the notification rules staged before, as plan --activate-notification-rules does."},
}

// unchosen stands for a kind that is still to choose.
var unchosen = planChoice{KindUnknown, "not chosen yet", "The plan on screen did not record which kind of plan it is, so none is planned in its place by itself: choose the one to make."}

// choices are the values a field that is chosen turns through.
func (o PlanOptions) choices(field int) []planChoice {
	all := planChoices[field]
	if field != contactsField {
		return all
	}
	if c, ok := repeatChoices[o.Repeat]; ok {
		all = append(slices.Clone(all), c)
	}
	if o.Repeat == KindUnknown {
		all = append(slices.Clone(all), eitherChoices...)
	}
	return all
}

// planLabels name the fields, as a question each.
var planLabels = [planFields]string{"Who grants JSM access", "Stakeholders to include", "Read", "Plan", "Schedules to enable"}

const stakeholdersMeans = "The PagerDuty IDs of the stakeholders to plan standard JSM access for, separated by commas. Every other stakeholder is left out."

// planSettingsSaved says which of the settings outlive the plan.
const planSettingsSaved = "A change to who grants access or to the stakeholders is saved in config.yaml for this workspace, for apply and for the plans after this one."

// serviceChoicesLabel comes before the choices about services that the new
// plan is made with. They are no setting of the form, and the label says
// so: an operator who reads them among the settings would look for the
// field that changes them.
const serviceChoicesLabel = "Service choices, which the form cannot change"

// chosen is the value of a field that is chosen, as plan takes it.
func (o PlanOptions) chosen(field int) string {
	switch field {
	case provisioningField:
		return o.Provisioning
	case onlyField:
		return o.Only
	case contactsField:
		return o.Kind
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
		o.Kind = value
		if value != "" {
			// A plan of another kind holds no schedules: a choice made
			// before the switch would go with it unseen.
			o.Enable = ""
		}
	}
	return o
}

// choice is the value a field is on, among those it turns through. A value
// the form does not know, as a setting typed into config.yaml can be, is
// shown as it is.
func (o PlanOptions) choice(field int) planChoice {
	value := o.chosen(field)
	if field == contactsField && value == KindUnknown {
		return unchosen
	}
	for _, c := range o.choices(field) {
		if c.value == value {
			return c
		}
	}
	return planChoice{value, value, "This is not a value plan knows: turn to one it does."}
}

// turned is the options with a field turned to the next of its values, or
// to the one before.
func (o PlanOptions) turned(field, step int) PlanOptions {
	all := o.choices(field)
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
		m.field = min(m.field+1, m.lastField())
	case "left", "right":
		step := 1
		if key == "left" {
			step = -1
		}
		if n := len(m.plan.Enables); m.field == enableField && n > 0 {
			m.enableAt = ((m.enableAt+step)%n + n) % n
		} else {
			m.options = m.options.turned(m.field, step)
		}
	case "enter":
		if m.options.Kind == KindUnknown {
			// Nothing is planned in place of a plan whose kind is not
			// known until the operator says which.
			m.field, m.notice = contactsField, "Choose what to plan first: ← and → turn this setting."
			break
		}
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
		switch {
		case m.field == stakeholdersField:
			m.options.Stakeholders += oneLine(text)
		case m.field == enableField && key == "space" && m.enableAt < len(m.plan.Enables):
			if _, unseen := m.layoutOptions(); unseen {
				// A choice is consent to what is on screen.
				m.notice = enableUnseen
				break
			}
			m.options = m.options.toggled(m.plan.Enables[m.enableAt].ID, m.plan.Enables)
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
	f, _ := m.layoutOptions()
	return f
}

// layoutOptions is the form, and whether the terminal is too low to show
// the schedule under the cursor together with where it goes.
func (m planModel) layoutOptions() (form frame, unseen bool) {
	t := m.theme
	width, height := m.size()
	labels, widest := 0, 0
	for field, l := range planLabels[:m.lastField()+1] {
		labels = max(labels, lipgloss.Width(l))
		if field == enableField {
			continue
		}
		for _, c := range append(slices.Clone(m.options.choices(field)), m.options.choice(field)) {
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
	var facts []string
	// row is the line of the schedule under the cursor, and foot the lines
	// under the form that every terminal keeps.
	row, at, foot := -1, 0, 0
	for field, label := range planLabels[:m.lastField()+1] {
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
		case field == enableField && under:
			// One schedule a line: each is decided by itself.
			means = enableMeans
			if m.enableAt < len(m.plan.Enables) {
				facts = m.plan.Enables[m.enableAt].Details
			}
			// The terminal cuts the end of a screen that is too long for it,
			// which here is the schedule under the cursor and what enabling
			// it touches. So the list gives way: it shows the schedules
			// around the cursor and counts the ones it leaves out.
			// The help under them is the same for every schedule and is
			// the first to go.
			under := 1
			for _, fact := range facts {
				under += len(strings.Split(wrap(fact, width), "\n"))
			}
			foot = len(wrappedLines(t, Muted, enableKeys, width))
			if m.notice != "" {
				foot += len(wrappedLines(t, Caution, m.notice, width))
			}
			rows := height - foot - len(m.frameHead(width)) - len(lines) - under
			if rows < 3 {
				// No room under the other settings: they scroll away, and
				// the list has the screen down to the details.
				rows = height - foot - under - 2
			}
			from, to, counted := enableWindow(len(m.plan.Enables), m.enableAt, rows)
			if counted && from > 0 {
				value = append(value, t.Paint(Muted, clip(fmt.Sprintf("  ↑ %d more", from), room)))
			}
			at = len(value) + m.enableAt - from
			for i, e := range m.plan.Enables[from:to] {
				box := "[ ] "
				if m.options.enabled(e.ID) {
					box = "[x] "
				}
				line := "  " + clip(box+e.label(), max(room-4, 1))
				if from+i == m.enableAt {
					line = t.Paint(Note, "‹") + " " + t.Strong(clip(box+e.label(), max(room-4, 1))) + " " + t.Paint(Note, "›")
				}
				value = append(value, line)
			}
			if rest := len(m.plan.Enables) - to; counted && rest > 0 {
				value = append(value, t.Paint(Muted, clip(fmt.Sprintf("  ↓ %d more", rest), room)))
			}
		case field == enableField && m.options.Enable == "":
			value = []string{t.Paint(Muted, clip(enableNone, room))}
		case field == enableField:
			value = strings.Split(wrap(strings.ReplaceAll(m.options.Enable, ",", ", "), room), "\n")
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
			row = len(lines) - 1 + at
		} else {
			margin = strings.Repeat(" ", 2+labels+2)
			lines = append(lines, cursor+pad(label, labels)+"  "+value[0])
			row = len(lines) - 1 + at
		}
		if !under || field != enableField {
			row = -1
		}
		for _, more := range value[1:] {
			lines = append(lines, margin+more)
		}
	}
	lines = append(lines, "")
	// What is decided on comes before what the keys do: a terminal too low
	// for both cuts the end.
	var details []string
	first := 0
	for i, fact := range facts {
		details = append(details, strings.Split(wrap(fact, width), "\n")...)
		if i == 0 {
			first = len(details)
		}
	}
	if len(details) > 0 {
		// The screen stays down to the last detail: on a terminal too low
		// for the form, the settings above scroll away before the schedule
		// under the cursor is parted from what enabling it touches. Details
		// too long for that give way from their end, so the schedule and
		// where it goes stay on screen together.
		switch left := height - foot - (len(lines) - row); {
		case left >= len(details):
		case left > first:
			rest := len(details) - (left - 1)
			details = append(details[:left-1:left-1], t.Paint(Muted, clip(fmt.Sprintf("… %d more lines on a taller terminal", rest), width)))
		default:
			unseen = true
		}
		lines = append(lines, details...)
		pin = len(lines) - 1
		if unseen {
			pin = row
		}
		lines = append(lines, "")
	}
	lines = append(lines, strings.Split(wrap(means, width), "\n")...)
	lines = append(lines, "")
	if m.plan.ServiceChoices != "" {
		// Before the notes: a terminal too low for the form loses its end
		// first, and what the plan is made with matters more than what the
		// form saves.
		lines = append(lines, strings.Split(wrap(serviceChoicesLabel+": "+m.plan.ServiceChoices+".", width), "\n")...)
	}
	lines = append(lines, wrappedLines(t, Muted, planSettingsSaved, width)...)
	if m.plan.OptionsNote != "" {
		lines = append(lines, wrappedLines(t, Caution, m.plan.OptionsNote, width)...)
	}
	keys := "↑/↓ move • ←/→ change • enter plan • esc back"
	if m.field == enableField {
		keys = enableKeys
	}
	return m.framed(lines, pin, m.notice, keys), unseen
}

// optionsByLine asks for the settings of a new plan with numbered
// questions: first whether they stay as they are, and then each of them,
// with Enter keeping what it is. It returns false when the operator goes
// back instead.
func optionsByLine(ctx context.Context, ask lineQuestions, r PlanReview) (PlanOptions, bool, error) {
	o := r.Options
	// What the screen says under its form, before anything is asked: which
	// settings outlive the plan, and what the form cannot change.
	notes := planSettingsSaved
	if r.OptionsNote != "" {
		notes += "\n" + r.OptionsNote
	}
	if _, err := io.WriteString(ask.out, notes+"\n"); err != nil {
		return o, false, err
	}
	lines := make([]string, r.lastField()+1)
	for field, label := range planLabels[:r.lastField()+1] {
		value := o.choice(field).name
		if field == stakeholdersField {
			if value = o.Stakeholders; value == "" {
				value = "none"
			}
		}
		if field == enableField {
			// Nothing is enabled by keeping the settings: choosing a
			// schedule is an answer of its own.
			if value = strings.ReplaceAll(o.Enable, ",", ", "); value == "" {
				value = enableNone + ", unless you change the settings"
			}
		}
		lines[field] = fmt.Sprintf("%s: %s", label, value)
	}
	if r.ServiceChoices != "" {
		lines = append(lines, serviceChoicesLabel+": "+r.ServiceChoices)
	}
	which, err := ask.choose(ctx, "Plan again with these settings? "+strings.Join(lines, ". ")+".", []Option{
		{Key: "same", Label: "Plan with these settings"}, {Key: "other", Label: "Change the settings first"}, {Key: "back", Label: "Back"},
	}, "same")
	if err != nil || which == "back" {
		return o, false, err
	}
	fields := []int{provisioningField, stakeholdersField, onlyField, contactsField}
	if len(r.Enables) > 0 {
		fields = append(fields, enableField)
	}
	if which == "same" {
		if o.Kind != KindUnknown {
			return o, true, nil
		}
		// The settings stay, and the kind that is not known is asked for:
		// nothing is planned in its place by itself.
		fields = []int{contactsField}
	}
	for _, field := range fields {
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
		if field == enableField {
			if o.Kind != "" {
				// Not asked for a plan that holds no schedules.
				continue
			}
			for _, e := range r.Enables {
				selected := "verify"
				if o.enabled(e.ID) {
					selected = "enable"
				}
				answer, err := ask.choose(ctx, "Schedule "+e.label()+". "+strings.Join(e.Details, " ")+" Enable it in the new plan?", []Option{
					{Key: "verify", Label: "Verify only. The schedule stays disabled."},
					{Key: "enable", Label: "Enable it if its live timelines match PagerDuty."},
				}, selected)
				if err != nil {
					return o, false, err
				}
				if (answer == "enable") != o.enabled(e.ID) {
					o = o.toggled(e.ID, r.Enables)
				}
			}
			continue
		}
		options := make([]Option, len(o.choices(field)))
		for i, c := range o.choices(field) {
			options[i] = Option{Key: c.value, Label: c.name + ". " + c.means}
		}
		// A kind that is still to choose has no value to keep.
		value, err := ask.choose(ctx, planLabels[field]+"?", options, o.chosen(field))
		if err != nil {
			return o, false, err
		}
		o = o.choose(field, value)
	}
	return o, true, nil
}
