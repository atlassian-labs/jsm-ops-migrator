package tui

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// A new plan is asked for on the front page: r opens a form with what the
// plan on screen was made with, the arrows change a setting, the
// stakeholders are typed, and Enter leaves the review for a plan made with
// what the form says.
func TestANewPlanIsAskedForWithItsSettings(t *testing.T) {
	r := decided()
	r.Options = PlanOptions{Provisioning: "non-scim", Stakeholders: "P4"}
	m, ended := planning(t, planSized(r, 110, 34), "r")
	want := strings.Join([]string{
		"Plan v2 • acme.atlassian.net",
		"────────────────────────────",
		"‹ 1 Overview ›  2 Items 11    3 Messages 3    4 Changes 5    5 Users 7",
		"",
		"Plan again",
		"",
		"> Who grants JSM access    ‹ the migration admin, by invitation (non-SCIM) ›",
		"  Stakeholders to include  P4",
		"  Read                     PagerDuty and JSM",
		"  Plan                     the migration",
		"",
		"The plan proposes an invitation for each login that needs JSM access. Apply sends the ones you accept, and",
		"each can use an agent seat.",
		"",
		"A change to who grants access or to the stakeholders is saved in config.yaml for this workspace, for apply",
		"and for the plans after this one.",
		"",
		"",
		"↑/↓ move • ←/→ change • enter plan • esc back",
	}, "\n")
	if got := planScreen(m); ended || got != want {
		t.Errorf("ended %v, got:\n%s\nwant:\n%s", ended, got, want)
	}

	// The arrows turn a setting through its values and back, and what the
	// value under the cursor means is said under the form.
	turned, _ := planning(t, m, "→")
	if got := planScreen(turned); turned.options.Provisioning != "scim" || !strings.Contains(got, "‹ the identity provider (SCIM) ›\n") ||
		!strings.Contains(got, "\nThe plan leaves access to the identity provider: it names the users to provision there") {
		t.Errorf("right:\n%s", got)
	}
	if again, _ := planning(t, turned, "→←←"); again.options.Provisioning != "non-scim" {
		t.Errorf("right, left, left: %q", again.options.Provisioning)
	}
	// The stakeholders are typed where the cursor is, and the keys of the
	// screen are letters there.
	typed, ended := planning(t, m, "↓, q1 ,P9")
	if got := planScreen(typed); ended || typed.section != overviewSection || typed.options.Stakeholders != "P4, q1 ,P9" ||
		!strings.Contains(got, "\n> Stakeholders to include  P4, q1 ,P9█\n") || !strings.Contains(got, "\nThe PagerDuty IDs of the stakeholders to plan standard JSM access for") {
		t.Errorf("typing the stakeholders: ended %v\n%s", ended, got)
	}
	if cut, _ := planning(t, typed, "⌫⌫⌫"); cut.options.Stakeholders != "P4, q1 " {
		t.Errorf("backspace: %q", cut.options.Stakeholders)
	}
	next, _ := typed.Update(tea.PasteMsg{Content: ",\nP7"})
	if pasted := next.(planModel); pasted.options.Stakeholders != "P4, q1 ,P9, P7" {
		t.Errorf("a paste: %q", pasted.options.Stakeholders)
	}
	// On the other settings a letter is no key.
	if on, ended := planning(t, m, "↓↓q1x↓→"); ended || on.options != (PlanOptions{Provisioning: "non-scim", Stakeholders: "P4", Kind: KindContacts}) || on.field != contactsField {
		t.Errorf("letters on a setting that is chosen: ended %v, %+v, field %d", ended, on.options, on.field)
	}

	// Enter plans with what the form says, the IDs as plan takes them.
	left, ended := planning(t, typed, "↓→→↓→⏎")
	wantOptions := PlanOptions{Provisioning: "non-scim", Stakeholders: "P4,q1,P9", Only: "jsm", Kind: KindContacts}
	if !ended || left.outcome() != (PlanOutcome{Next: NextPlan, Plan: wantOptions}) {
		t.Errorf("enter: ended %v, %+v", ended, left.outcome())
	}
	// Esc goes back to the front page, and nothing is planned.
	if back, ended := planning(t, typed, "⎋"); ended || back.planning || back.next != "" || !strings.Contains(planScreen(back), "\nBefore apply\n") {
		t.Errorf("esc: ended %v, planning %v, next %q", ended, back.planning, back.next)
	}
	if again, _ := planning(t, typed, "⎋r"); again.options != r.Options {
		t.Errorf("the form opened again with %+v", again.options)
	}
}

// A setting the form cannot change for good says so, and one whose value
// plan does not know is shown as it is until it is turned.
func TestTheFormSaysWhatItCannotChange(t *testing.T) {
	r := decided()
	r.Options = PlanOptions{Provisioning: "manual"}
	r.OptionsNote = "JSM_OPS_MIGRATOR_USER_PROVISIONING is set in the environment and wins over config.yaml in the commands typed later."
	m, _ := planning(t, planSized(r, 110, 34), "r")
	if got := planScreen(m); !strings.Contains(got, "> Who grants JSM access    ‹ manual ›\n") ||
		!strings.Contains(got, "\nThis is not a value plan knows: turn to one it does.\n") ||
		!strings.Contains(got, "and for the plans after this one.\nJSM_OPS_MIGRATOR_USER_PROVISIONING is set in the environment and wins over config.yaml in the commands typed\nlater.\n") {
		t.Errorf("the form:\n%s", got)
	}
	if turned, _ := planning(t, m, "→"); turned.options.Provisioning != "" {
		t.Errorf("right from an unknown value: %q", turned.options.Provisioning)
	}
	// The form fits a narrow terminal, with its keys last.
	narrow, _ := planning(t, planSized(r, 50, 24), "r")
	lines := strings.Split(planScreen(narrow), "\n")
	if len(lines) > 23 || !strings.HasSuffix(lines[len(lines)-1], "esc back") {
		t.Errorf("50 columns:\n%s", strings.Join(lines, "\n"))
	}
}

// The screen and the numbered questions give the settings back with what
// was asked for.
func TestReviewPlanGivesBackTheSettingsOfTheNewPlan(t *testing.T) {
	asAScreen(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	r := decided()
	r.Options = PlanOptions{Stakeholders: "P4"}
	// Right on the first setting, down twice, right on the third, Enter.
	got, err := ReviewPlan(ctx, strings.NewReader("r\x1b[C\x1b[B\x1b[B\x1b[C\r"), &out, false, r)
	if want := (PlanOutcome{Next: NextPlan, Plan: PlanOptions{Provisioning: "non-scim", Stakeholders: "P4", Only: "pagerduty"}}); err != nil || got != want {
		t.Errorf("on the screen: %+v, %v, want %+v", got, err, want)
	}

	t.Setenv("ACCESSIBLE", "1")
	out.Reset()
	// Plan again, with the settings as they are.
	got, err = ReviewPlan(context.Background(), strings.NewReader("7\n\n"), &out, false, r)
	if err != nil || got != (PlanOutcome{Next: NextPlan, Plan: r.Options}) ||
		!strings.Contains(out.String(), "Plan again with these settings? Who grants JSM access: nobody: users and teams are for review only. Stakeholders to include: P4. Read: PagerDuty and JSM. Plan: the migration.\n"+
			"1. Plan with these settings\n2. Change the settings first\n3. Back\nEnter a number between 1 and 3 (Enter keeps 1): ") {
		t.Errorf("by number, as they are: %+v, %v\n%s", got, err, out.String())
	}
	// Changed first: the identity provider, no stakeholders, JSM only, and
	// the plan kept as the migration with an empty line.
	out.Reset()
	got, err = ReviewPlan(context.Background(), strings.NewReader("7\n2\n3\n-\n3\n\n"), &out, false, r)
	if want := (PlanOutcome{Next: NextPlan, Plan: PlanOptions{Provisioning: "scim", Only: "jsm"}}); err != nil || got != want {
		t.Errorf("by number, changed: %+v, %v, want %+v\n%s", got, err, want, out.String())
	}
	for _, s := range []string{
		"Who grants JSM access?\n1. nobody: users and teams are for review only. The plan proposes a mapping for each user and lists the teams, to review.",
		"Stakeholders to include, as PagerDuty IDs separated by commas (Enter keeps P4, - for none): ",
		"Read?\n1. PagerDuty and JSM. Both accounts are read again.\n",
		"Plan?\n1. the migration. The plan is the one apply runs.\n2. the users' contacts.",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}
	// Back is no plan: the review asks what to see again.
	out.Reset()
	if got, err = ReviewPlan(context.Background(), strings.NewReader("7\n3\n8\n"), &out, false, r); err != nil || got != (PlanOutcome{}) ||
		strings.Count(out.String(), "What do you want to see or do?") != 2 {
		t.Errorf("back: %+v, %v\n%s", got, err, out.String())
	}
}

// The form fits a narrow terminal with each value on a line of its own,
// and of stakeholders too many for their line the end is on screen.
func TestTheFormFitsNarrowTerminalsAndLongLists(t *testing.T) {
	r := decided()
	r.Options = PlanOptions{Provisioning: "non-scim", Stakeholders: "PAAAAAA,PBBBBBB,PCCCCCC,PDDDDDD,PEEEEEE,PFFFFFF,PGGGGGG,PHHHHHH,PIIIIII"}
	wide, _ := planning(t, planSized(r, 80, 24), "r↓")
	got := planScreen(wide)
	if !strings.Contains(got, "\n> Stakeholders to include  CCC,PDDDDDD,PEEEEEE,PFFFFFF,PGGGGGG,PHHHHHH,PIIIIII█\n") {
		t.Errorf("80 columns, on the stakeholders:\n%s", got)
	}
	if off, _ := planning(t, wide, "↓"); !strings.Contains(planScreen(off), "\n  Stakeholders to include  PAAAAAA,PBBBBBB,PCCCCCC,PDDDDDD,PEEEEEE,PFFFFFF,PGG…\n") {
		t.Errorf("80 columns, off the stakeholders:\n%s", planScreen(off))
	}
	narrow, _ := planning(t, planSized(r, 50, 30), "r")
	got = planScreen(narrow)
	if !strings.Contains(got, "\n> Who grants JSM access\n    ‹ the migration admin, by invitation\n      (non-SCIM) ›\n  Stakeholders to include\n    PAAAAAA,PBBBBBB,PCCCCCC,PDDDDDD,PEEEEEE,PFFF…\n  Read\n    PagerDuty and JSM\n") {
		t.Errorf("50 columns:\n%s", got)
	}
	for _, size := range [][2]int{{80, 24}, {50, 18}, {30, 12}, {200, 8}} {
		for _, keys := range []string{"r", "r↓", "r↓↓↓"} {
			m, _ := planning(t, planSized(r, size[0], size[1]), keys)
			lines := strings.Split(planScreen(m), "\n")
			if len(lines) > size[1]-1 {
				t.Errorf("%dx%d %q: %d lines", size[0], size[1], keys, len(lines))
			}
			for _, l := range lines {
				if lipgloss.Width(l) > size[0]-1 {
					t.Errorf("%dx%d %q: a line of %d columns: %q", size[0], size[1], keys, lipgloss.Width(l), l)
				}
			}
			if size[0] >= 50 && !strings.Contains(strings.Join(lines, "\n"), "\n> ") {
				t.Errorf("%dx%d %q: the setting under the cursor is not on screen:\n%s", size[0], size[1], keys, strings.Join(lines, "\n"))
			}
		}
	}
}

// The form has no field for the choices about services, and the new plan
// is made with them all the same: both forms name them, as what the form
// cannot change, and give back only the settings they hold. A plan that is
// given no choice has no such line.
func TestTheFormNamesTheServiceChoicesOfTheNewPlan(t *testing.T) {
	const choices = "--exclude-services=PSVC1 --defer-services=PSVC5,PSVC7"
	r := decided()
	r.Options = PlanOptions{Provisioning: "non-scim", Stakeholders: "P4"}
	r.ServiceChoices = choices
	r.OptionsNote = "JSM_OPS_MIGRATOR_USER_PROVISIONING is set in the environment."
	m, _ := planning(t, planSized(r, 110, 34), "r")
	if got := planScreen(m); !strings.Contains(got, "each can use an agent seat.\n\n"+
		"Service choices, which the form cannot change: "+choices+".\n"+
		"A change to who grants access or to the stakeholders is saved in config.yaml for this workspace, for apply\n"+
		"and for the plans after this one.\n"+
		"JSM_OPS_MIGRATOR_USER_PROVISIONING is set in the environment.\n") {
		t.Errorf("the form:\n%s", got)
	}
	// They come before the notes, which a low terminal loses first.
	for _, size := range [][2]int{{80, 24}, {50, 24}} {
		low, _ := planning(t, planSized(r, size[0], size[1]), "r↓↓↓")
		if got := strings.Join(strings.Fields(planScreen(low)), " "); !strings.Contains(got, "Service choices, which the form cannot change: "+choices+".") {
			t.Errorf("%dx%d: the choices are not on screen:\n%s", size[0], size[1], planScreen(low))
		}
	}
	// The cursor does not reach them, and Enter plans with the settings.
	if left, ended := planning(t, m, "↓↓↓↓↓→⏎"); !ended || left.outcome() != (PlanOutcome{Next: NextPlan, Plan: PlanOptions{Provisioning: "non-scim", Stakeholders: "P4", Kind: KindContacts}}) {
		t.Errorf("enter: ended %v, %+v", ended, left.outcome())
	}
	// A long list is broken at the width of a narrow terminal, and on a
	// low one the setting under the cursor stays on screen.
	r.ServiceChoices = "--exclude-services=" + strings.TrimSuffix(strings.Repeat("PSVC1234,", 12), ",")
	narrow, _ := planning(t, planSized(r, 50, 40), "r")
	if got := strings.ReplaceAll(planScreen(narrow), "\n", ""); !strings.Contains(got, "PSVC1234,PSVC1234.A change to who grants access") {
		t.Errorf("50 columns: the end of the list is not on screen:\n%s", planScreen(narrow))
	}
	for _, size := range [][2]int{{50, 40}, {80, 24}, {50, 18}, {30, 12}} {
		for _, keys := range []string{"r", "r↓↓↓"} {
			sized, _ := planning(t, planSized(r, size[0], size[1]), keys)
			lines := strings.Split(planScreen(sized), "\n")
			if len(lines) > size[1]-1 {
				t.Errorf("%dx%d %q: %d lines", size[0], size[1], keys, len(lines))
			}
			for _, l := range lines {
				if lipgloss.Width(l) > size[0]-1 {
					t.Errorf("%dx%d %q: a line of %d columns: %q", size[0], size[1], keys, lipgloss.Width(l), l)
				}
			}
			if size[0] >= 50 && !strings.Contains(strings.Join(lines, "\n"), "\n> ") {
				t.Errorf("%dx%d %q: the setting under the cursor is not on screen:\n%s", size[0], size[1], keys, strings.Join(lines, "\n"))
			}
		}
	}

	r.ServiceChoices = ""
	without, _ := planning(t, planSized(r, 110, 34), "r")
	if got := planScreen(without); strings.Contains(got, "Service choices") ||
		!strings.Contains(got, "and for the plans after this one.\nJSM_OPS_MIGRATOR_USER_PROVISIONING is set in the environment.\n") {
		t.Errorf("the form of a plan without a choice:\n%s", got)
	}

	// The numbered form names them last in its question.
	t.Setenv("ACCESSIBLE", "1")
	r.ServiceChoices = choices
	var out bytes.Buffer
	got, err := ReviewPlan(context.Background(), strings.NewReader("7\n\n"), &out, false, r)
	if err != nil || got != (PlanOutcome{Next: NextPlan, Plan: r.Options}) ||
		!strings.Contains(out.String(), "Read: PagerDuty and JSM. Plan: the migration. Service choices, which the form cannot change: "+choices+".\n1. Plan with these settings\n") {
		t.Errorf("by number: %+v, %v\n%s", got, err, out.String())
	}
	// Changing the settings first asks for the four the form holds.
	out.Reset()
	if _, err = ReviewPlan(context.Background(), strings.NewReader("7\n2\n\n\n\n\n"), &out, false, r); err != nil ||
		strings.Count(out.String(), "Service choices") != 1 {
		t.Errorf("by number, changed: %v\n%s", err, out.String())
	}
	r.ServiceChoices = ""
	out.Reset()
	if _, err = ReviewPlan(context.Background(), strings.NewReader("7\n\n"), &out, false, r); err != nil ||
		!strings.Contains(out.String(), "Plan: the migration.\n1. Plan with these settings\n") || strings.Contains(out.String(), "Service choices") {
		t.Errorf("by number, without a choice: %v\n%s", err, out.String())
	}
}

// A plan that only verifies staged schedules has the form offer each of
// them to enable: none is chosen until the operator chooses it, the facts
// of the one under the cursor are under the form, and the numbered form
// asks for each by itself.
func TestTheFormOffersStagedSchedulesToEnable(t *testing.T) {
	r := decided()
	r.Options = PlanOptions{Provisioning: "non-scim"}
	if m, _ := planning(t, planSized(r, 110, 40), "r↓↓↓↓↓ "); m.field != contactsField || m.options.Enable != "" || strings.Contains(planScreen(m), "Schedules to enable") {
		t.Errorf("a plan without staged schedules: field %d, %q\n%s", m.field, m.options.Enable, planScreen(m))
	}
	r.Enables = []ScheduleEnable{
		{ID: "PS1", Name: "Support", Details: []string{"Destination: JSM schedule J1.", "Ongoing override. PagerDuty start 2027-01-01T00:00:00Z for PU1 (whole schedule)."}},
		{ID: "PS2", Name: "Billing", Details: []string{"Destination: JSM schedule J2."}},
	}
	m, _ := planning(t, planSized(r, 110, 40), "r")
	if got := planScreen(m); !strings.Contains(got, "\n  Schedules to enable      none: every staged schedule is only verified\n") {
		t.Errorf("nothing chosen:\n%s", got)
	}
	// Enter on the untouched form enables nothing.
	if left, ended := planning(t, m, "⏎"); !ended || left.outcome().Plan.Enable != "" {
		t.Errorf("an untouched form: ended %v, %+v", ended, left.outcome())
	}
	on, _ := planning(t, m, "↓↓↓↓↓")
	if got := planScreen(on); on.field != enableField || !strings.Contains(got, "> Schedules to enable      ‹ [ ] Support (PS1) ›\n") ||
		!strings.Contains(got, "  [ ] Billing (PS2)\n") || !strings.Contains(got, "\nDestination: JSM schedule J1.\nOngoing override. PagerDuty start") ||
		strings.Contains(got, "JSM schedule J2") || !strings.Contains(got, "space choose") {
		t.Errorf("the schedules:\n%s", got)
	}
	second, _ := planning(t, on, "→ ")
	if got := planScreen(second); second.options.Enable != "PS2" || !strings.Contains(got, "‹ [x] Billing (PS2) ›\n") ||
		!strings.Contains(got, "  [ ] Support (PS1)\n") || !strings.Contains(got, "\nDestination: JSM schedule J2.\n") {
		t.Errorf("the second chosen: %q\n%s", second.options.Enable, got)
	}
	// The IDs keep the order of the form, and space takes a choice back.
	if both, _ := planning(t, second, "→ "); both.options.Enable != "PS1,PS2" {
		t.Errorf("both: %q", both.options.Enable)
	}
	if none, _ := planning(t, second, " "); none.options.Enable != "" {
		t.Errorf("taken back: %q", none.options.Enable)
	}
	// Another kind of plan holds no schedules: the choice goes with the
	// switch, and the field with it.
	other, _ := planning(t, second, "↑→↓")
	if got := planScreen(other); other.options.Kind != KindContacts || other.options.Enable != "" || other.field != contactsField || strings.Contains(got, "Schedules to enable") {
		t.Errorf("switched to contacts: %+v, field %d\n%s", other.options, other.field, got)
	}
	away, _ := planning(t, second, "↑")
	if got := planScreen(away); !strings.Contains(got, "\n  Schedules to enable      PS2\n") {
		t.Errorf("away from the field:\n%s", got)
	}
	if left, ended := planning(t, second, "⏎"); !ended || left.outcome() != (PlanOutcome{Next: NextPlan, Plan: PlanOptions{Provisioning: "non-scim", Enable: "PS2"}}) {
		t.Errorf("enter: ended %v, %+v", ended, left.outcome())
	}

	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	got, err := ReviewPlan(context.Background(), strings.NewReader("7\n\n"), &out, false, r)
	if err != nil || got != (PlanOutcome{Next: NextPlan, Plan: r.Options}) ||
		!strings.Contains(out.String(), "Schedules to enable: none: every staged schedule is only verified, unless you change the settings.") {
		t.Errorf("by number, kept: %+v, %v\n%s", got, err, out.String())
	}
	out.Reset()
	got, err = ReviewPlan(context.Background(), strings.NewReader("7\n2\n\n\n\n\n\n2\n"), &out, false, r)
	if err != nil || got.Plan.Enable != "PS2" ||
		!strings.Contains(out.String(), "Schedule Support (PS1). Destination: JSM schedule J1. Ongoing override.") ||
		!strings.Contains(out.String(), "Enable it if its live timelines match PagerDuty.") {
		t.Errorf("by number, chosen: %+v, %v\n%s", got, err, out.String())
	}
}

// A terminal with fewer lines than schedules still shows the one under the
// cursor and what enabling it touches: that is what space decides on.
func TestTheEnableListFollowsTheCursor(t *testing.T) {
	r := decided()
	r.Options = PlanOptions{Provisioning: "non-scim"}
	for i := 1; i <= 30; i++ {
		r.Enables = append(r.Enables, ScheduleEnable{ID: fmt.Sprintf("PS%d", i), Name: fmt.Sprintf("Team %d", i),
			Details: []string{fmt.Sprintf("Destination: JSM schedule J%d.", i), "Owner from teams/T."}})
	}
	shows := func(m planModel, id int, marks ...string) {
		t.Helper()
		got := planScreen(m)
		want := []string{fmt.Sprintf("Team %d (PS%d) ›\n", id, id), fmt.Sprintf("\nDestination: JSM schedule J%d.\nOwner from teams/T.\n", id), "space choose"}
		for _, w := range append(want, marks...) {
			if !strings.Contains(got, w) {
				t.Fatalf("schedule %d of 30 lacks %q:\n%s", id, w, got)
			}
		}
		if n := strings.Count(got, "\n") + 1; n > 23 {
			t.Fatalf("schedule %d of 30 takes %d lines of 23", id, n)
		}
	}
	on, _ := planning(t, planSized(r, 80, 24), "r↓↓↓↓↓")
	shows(on, 1, "  ↓ ")
	if strings.Contains(planScreen(on), "  ↑ ") {
		t.Fatalf("the first schedule has some above it:\n%s", planScreen(on))
	}
	// Left from the first wraps to the last, which space then chooses.
	last, _ := planning(t, on, "← ")
	shows(last, 30, "‹ [x] Team 30 (PS30) ›", "  ↑ ")
	if last.options.Enable != "PS30" || strings.Contains(planScreen(last), "  ↓ ") {
		t.Fatalf("the last schedule: %q\n%s", last.options.Enable, planScreen(last))
	}
	middle, _ := planning(t, on, "→→→→→→→→→→→→→→")
	shows(middle, 15, "  ↑ ", "  ↓ ")
	// A lower terminal loses the help first, then the count of the others,
	// and keeps the schedule under the cursor with what enabling it touches.
	// Lower still, or narrower, the other settings scroll away.
	for _, size := range [][2]int{{80, 18}, {80, 16}, {80, 13}, {64, 18}, {64, 12}} {
		low, _ := planning(t, planSized(r, size[0], size[1]), "r↓↓↓↓↓← ")
		got := planScreen(low)
		for _, want := range []string{"‹ [x] Team 30 (PS30) ›\n", "\nDestination: JSM schedule J30.\nOwner from teams/T.\n", "space"} {
			if !strings.Contains(got, want) {
				t.Fatalf("%d×%d lacks %q:\n%s", size[0], size[1], want, got)
			}
		}
		if n := strings.Count(got, "\n") + 1; n > size[1]-1 {
			t.Fatalf("%d×%d takes %d lines", size[0], size[1], n)
		}
	}
	// Details that wrap past the terminal's end give way from their own
	// end: a schedule is chosen only with its name and where it goes on
	// screen, and one whose terminal has no room for both is not chosen.
	long := r
	long.Enables = slices.Clone(r.Enables)
	long.Enables[29].Details = append(slices.Clone(r.Enables[29].Details),
		"Override for PU1 on the primary layer from 2026-03-01 10:00 UTC to 2026-03-08 10:00 UTC keeps its responder. The projected JSM start is 2026-03-01 10:05 UTC, after the schedule is enabled.",
		"Override for PU2 on the secondary layer from 2026-03-02 09:00 UTC to 2026-03-09 09:00 UTC keeps its responder. The projected JSM start is 2026-03-02 09:05 UTC, after the schedule is enabled.")
	for _, size := range [][2]int{{80, 16}, {80, 13}, {64, 12}, {40, 12}} {
		low, _ := planning(t, planSized(long, size[0], size[1]), "r↓↓↓↓↓← ")
		got := planScreen(low)
		for _, want := range []string{"‹ [x] Team 30 (PS30) ›\n", "\nDestination: JSM schedule J30.\n", "space"} {
			if !strings.Contains(got, want) {
				t.Fatalf("%d×%d with long details lacks %q:\n%s", size[0], size[1], want, got)
			}
		}
		if n := strings.Count(got, "\n") + 1; n > size[1]-1 || low.options.Enable != "PS30" {
			t.Fatalf("%d×%d with long details takes %d lines and chose %q:\n%s", size[0], size[1], n, low.options.Enable, got)
		}
	}
	cut, _ := planning(t, planSized(long, 80, 10), "r↓↓↓↓↓← ")
	if got := planScreen(cut); cut.options.Enable != "PS30" || !strings.Contains(got, "‹ [x] Team 30 (PS30) ›\n\nDestination: JSM schedule J30.\n") || !strings.Contains(got, "more lines on a taller terminal") {
		t.Fatalf("details cut without a word:\n%s", got)
	}
	for _, size := range [][2]int{{80, 5}, {20, 8}} {
		none, _ := planning(t, planSized(long, size[0], size[1]), "r↓↓↓↓↓← ")
		if got := planScreen(none); none.options.Enable != "" || !strings.Contains(got, "Enlarge") {
			t.Fatalf("%d×%d chose %q unseen:\n%s", size[0], size[1], none.options.Enable, got)
		}
		// Enter then plans without it.
		if planned, _ := planning(t, none, "\n"); planned.options.Enable != "" {
			t.Fatalf("%d×%d planned %q", size[0], size[1], planned.options.Enable)
		}
	}
	// A terminal with room for all of them counts none.
	if all, _ := planning(t, planSized(r, 80, 60), "r↓↓↓↓↓"); strings.Contains(planScreen(all), " more") || !strings.Contains(planScreen(all), "Team 30 (PS30)") {
		t.Fatalf("a tall terminal:\n%s", planScreen(all))
	}
}
