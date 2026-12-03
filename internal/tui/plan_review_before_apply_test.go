package tui

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// While no new plan can be made, as with a run to finish first, the form is
// not offered: r says why, the front page names no such key, and the
// numbered questions offer no new plan.
func TestNoNewPlanIsOfferedWhileOneCannotBeMade(t *testing.T) {
	const why = "A run is unfinished: run 7 of plan v2 is paused; run 'jsm-ops-migrator resume' to finish it first."
	r := decided()
	r.NoPlan = why
	m := planSized(r, 110, 34)
	if got := planScreen(m); !strings.HasSuffix(got, "\n↑/↓ move • enter open • 1-5 section • q leave") {
		t.Errorf("the keys of the front page:\n%s", got)
	}
	if on, ended := planning(t, m, "r"); ended || on.planning || on.notice != why {
		t.Errorf("r: ended %v, the form %v, notice %q", ended, on.planning, on.notice)
	}
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	if got, err := ReviewPlan(context.Background(), strings.NewReader(""), &out, false, r); err != nil || got != (PlanOutcome{}) ||
		strings.Contains(out.String(), "Plan again") || !strings.Contains(out.String(), "\n6. Apply this plan: ") {
		t.Errorf("by number: %+v, %v\n%s", got, err, out.String())
	}
}

// A plan of the notification rules is asked for with plan's own flags, with
// one exception: the form of a plan that was made as one starts on that
// kind, so Enter repeats the plan on screen, and making another kind of it
// is a setting the operator turns.
func TestTheFormRepeatsAPlanOfTheNotificationRules(t *testing.T) {
	r := decided()
	r.Options = PlanOptions{Kind: KindRules, Repeat: KindRules}
	m, _ := planning(t, planSized(r, 110, 34), "r")
	if got := planScreen(m); !strings.Contains(got, "\n  Plan                     the notification rules, as this plan\n") {
		t.Errorf("the form of a plan of the notification rules:\n%s", got)
	}
	if left, ended := planning(t, m, "⏎"); !ended || left.outcome() != (PlanOutcome{Next: NextPlan, Plan: r.Options}) {
		t.Errorf("enter: ended %v, %+v", ended, left.outcome())
	}
	// The setting turns through the migration and the contacts, and back
	// to the plan on screen.
	var kinds []string
	on, _ := planning(t, m, "↓↓↓")
	for range 3 {
		on, _ = planning(t, on, "→")
		kinds = append(kinds, on.options.Kind)
	}
	if strings.Join(kinds, ",") != ","+KindContacts+","+KindRules {
		t.Errorf("the kinds the setting turns through: %q", kinds)
	}
	if got := strings.Join(strings.Fields(planScreen(on)), " "); !strings.Contains(got, "disabled, as plan --notification-rules made the plan on screen.") {
		t.Errorf("what the kind means:\n%s", planScreen(on))
	}

	// A plan that was made as the migration or the contacts is offered no
	// such kind.
	plain := decided()
	plain.Options = PlanOptions{Kind: KindContacts}
	on, _ = planning(t, planSized(plain, 110, 34), "r↓↓↓→")
	if on.options.Kind != "" || strings.Contains(planScreen(on), "notification rules") {
		t.Errorf("right from the contacts: %q\n%s", on.options.Kind, planScreen(on))
	}

	// By number, the kind is named as it stands and offered among the
	// others: plan again, change the settings, keep each of them.
	t.Setenv("ACCESSIBLE", "1")
	r.Options = PlanOptions{Kind: KindActivateRules, Repeat: KindActivateRules}
	var out bytes.Buffer
	got, err := ReviewPlan(context.Background(), strings.NewReader("7\n2\n\n\n\n\n"), &out, false, r)
	if err != nil || got != (PlanOutcome{Next: NextPlan, Plan: r.Options}) ||
		!strings.Contains(out.String(), "Plan: the activation of the notification rules, as this plan.\n") ||
		!strings.Contains(out.String(), "\n3. the activation of the notification rules, as this plan. The plan reviews the activation") ||
		!strings.Contains(out.String(), "Enter a number between 1 and 3 (Enter keeps 3): ") {
		t.Errorf("by number: %+v, %v\n%s", got, err, out.String())
	}
}

// The numbered form says what the form on the screen says under its
// settings, before it asks anything: which of them are saved for the
// workspace, and what the environment sets. It does on a terminal that
// knows no escape sequences too.
func TestTheNumberedFormSaysWhatIsSavedAndWhatTheEnvironmentSets(t *testing.T) {
	const note = "JSM_OPS_MIGRATOR_USER_PROVISIONING is set in the environment, which wins over config.yaml: the plan made here uses what the form says, " +
		"and commands typed later use the environment."
	r := decided()
	r.OptionsNote = note
	// What was typed is not echoed here, so the lines follow the question
	// they answer.
	want := ": " + planSettingsSaved + "\n" + note + "\nPlan again with these settings? "
	for name, lines := range map[string]func(*testing.T){
		"accessible mode":    func(t *testing.T) { t.Setenv("ACCESSIBLE", "1") },
		"on a dumb terminal": onADumbTerminal,
	} {
		t.Run(name, func(t *testing.T) {
			lines(t)
			var out bytes.Buffer
			// Plan again, then back, then leave.
			if _, err := ReviewPlan(context.Background(), strings.NewReader("7\n3\n8\n"), &out, false, r); err != nil || !strings.Contains(out.String(), want) {
				t.Errorf("%v\n%s", err, out.String())
			}
		})
	}
	// Without a note, what is saved is said alone.
	t.Setenv("ACCESSIBLE", "1")
	r.OptionsNote = ""
	var out bytes.Buffer
	if _, err := ReviewPlan(context.Background(), strings.NewReader("7\n3\n8\n"), &out, false, r); err != nil ||
		!strings.Contains(out.String(), ": "+planSettingsSaved+"\nPlan again with these settings? ") {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// restoredHere is decided with an acceptance file apply would stop at, and
// a way to write it anew that answers as the test says.
func restoredHere(written *int, fail *error) PlanReview {
	r := decided()
	r.Refused, r.Missing = "As it is, the acceptance file is missing.", true
	r.Restore = func(context.Context) (map[string]string, error) {
		if fail != nil && *fail != nil {
			return nil, *fail
		}
		*written++
		return map[string]string{}, nil
	}
	return r
}

// Apply stops at an acceptance file that is missing, or one it refuses,
// before it asks anything, for a plan without a warning too. So the file
// stands before apply on the front page, and Enter on its line writes it
// anew, which a new plan would need new decisions for.
func TestTheAcceptanceFileStandsBeforeApply(t *testing.T) {
	written := 0
	m := planSized(restoredHere(&written, nil), 110, 34)
	// The reason the plan opened with is the file's, so it does not count.
	m.plan.Messages = accepted(m.plan.Messages, nil)
	if got := planScreen(m); !strings.Contains(got, "\n  ! 1 warning to accept\n  ✗ Acceptance file: missing, enter writes it anew\n  - Apply: 8 calls, after the lines above\n") {
		t.Errorf("the front page of a plan without its acceptance file:\n%s", got)
	}

	// A plan with nothing else to do is not ready either.
	m = planSized(restoredHere(&written, nil), 110, 34)
	m.plan.Messages = nil
	if got := planScreen(m); !strings.Contains(got, "\n  ✓ User mappings saved: 4 accept, 3 defer, 0 skip\n  ✗ Acceptance file: missing, enter writes it anew\n  - Apply: 8 calls, after the line above\n") {
		t.Errorf("the front page of a plan without a warning and without its acceptance file:\n%s", got)
	}
	if on, ended := planning(t, m, "↓↓↓⏎"); ended || on.next != "" || on.notice != "Apply comes after the lines above it." {
		t.Errorf("enter on apply: ended %v, next %q, notice %q", ended, on.next, on.notice)
	}
	// Enter on the file's line writes it, and apply is next.
	on, _ := planning(t, m, "↓↓")
	next, cmd := on.Update(press(tea.KeyEnter, ""))
	after := done(t, next, cmd)
	if got := planScreen(after); written != 1 || strings.Contains(got, "Acceptance file") ||
		!strings.Contains(got, "\n> → Apply: 8 calls\n") || !strings.Contains(got, "\n✓ Wrote the acceptance file anew.\n") {
		t.Errorf("after enter on the file's line, written %d times:\n%s", written, got)
	}
	if left, ended := planning(t, after, "⏎"); !ended || left.next != NextApply {
		t.Errorf("enter on apply after it: ended %v, next %q", ended, left.next)
	}

	// A file apply refuses says so, and one that cannot be written stays.
	fail := errors.New("the folder cannot be written to")
	refused := restoredHere(&written, &fail)
	refused.Messages, refused.Missing = nil, false
	m = planSized(refused, 110, 34)
	if got := planScreen(m); !strings.Contains(got, "\n  ✗ Acceptance file: apply would refuse it, enter writes it anew\n") {
		t.Errorf("the front page of a plan whose acceptance file apply refuses:\n%s", got)
	}
	on, _ = planning(t, m, "↓↓")
	next, cmd = on.Update(press(tea.KeyEnter, ""))
	if got := planScreen(done(t, next, cmd)); !strings.Contains(got, "\n✗ Not saved: the folder cannot be written to\n") ||
		!strings.Contains(got, "\n> ✗ Acceptance file: apply would refuse it, enter writes it anew\n") {
		t.Errorf("after a file that could not be written:\n%s", got)
	}

	// A plan nothing is decided for has no such line: it is not applied.
	old := restoredHere(&written, nil)
	old.ReadOnly, old.Restore = "Plan v2 is not the latest plan version.", nil
	if got := planScreen(planSized(old, 110, 34)); strings.Contains(got, "Acceptance file") {
		t.Errorf("the front page of an earlier version:\n%s", got)
	}
}

// By number, the file is written anew before apply is offered.
func TestTheAcceptanceFileIsWrittenAnewByNumber(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	written := 0
	r := restoredHere(&written, nil)
	r.Messages = nil
	var out bytes.Buffer
	// Write the file, then apply.
	got, err := ReviewPlan(context.Background(), strings.NewReader("5\n5\n"), &out, false, r)
	if err != nil || got != (PlanOutcome{Next: NextApply}) || written != 1 {
		t.Fatalf("%+v, %v, written %d times\n%s", got, err, written, out.String())
	}
	for _, s := range []string{
		"\n  Acceptance file: missing, enter writes it anew\n  Apply: 8 calls, after the line above\n",
		"\n5. Write the acceptance file anew\n6. Plan again\n7. Leave\n",
		"\nWrote the acceptance file anew.\n",
		"\n5. Apply this plan: 8 calls\n6. Plan again\n7. Leave\n",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}
}

// A plan that did not record which kind of plan it is, as one an earlier
// version of the tool made among the plans of the contacts, has a form
// that starts on no kind: Enter plans nothing before the operator has
// chosen one, and every kind the plan may have been is offered.
func TestTheFormPlansNothingBeforeAKindThatIsNotKnownIsChosen(t *testing.T) {
	r := decided()
	r.Options = PlanOptions{Kind: KindUnknown, Repeat: KindUnknown}
	m, _ := planning(t, planSized(r, 110, 34), "r")
	if got := planScreen(m); !strings.Contains(got, "\n  Plan                     not chosen yet\n") {
		t.Errorf("the form of a plan whose kind is not known:\n%s", got)
	}
	// Enter plans nothing, and says what to do on the setting it is about.
	on, ended := planning(t, m, "⏎")
	if got := strings.Join(strings.Fields(planScreen(on)), " "); ended || on.next != "" || on.field != contactsField ||
		on.notice != "Choose what to plan first: ← and → turn this setting." ||
		!strings.Contains(got, "> Plan ‹ not chosen yet ›") || !strings.Contains(got, "did not record which kind of plan it is, so none is planned in its place by itself") {
		t.Errorf("enter: ended %v, next %q, field %d, notice %q\n%s", ended, on.next, on.field, on.notice, planScreen(on))
	}
	// The setting turns through every kind the plan may have been.
	var kinds []string
	turned := on
	for range 4 {
		turned, _ = planning(t, turned, "→")
		kinds = append(kinds, turned.options.Kind)
	}
	if strings.Join(kinds, ",") != ","+KindContacts+","+KindRules+","+KindActivateRules {
		t.Errorf("the kinds the setting turns through: %q", kinds)
	}
	// Once one is chosen, Enter plans it.
	left, ended := planning(t, on, "→→→⏎")
	if want := (PlanOutcome{Next: NextPlan, Plan: PlanOptions{Kind: KindRules, Repeat: KindUnknown}}); !ended || left.outcome() != want {
		t.Errorf("enter on a kind that was chosen: ended %v, %+v", ended, left.outcome())
	}

	// By number, the settings can stay, and the kind is asked for all the
	// same, with no value that an empty line would keep.
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	got, err := ReviewPlan(context.Background(), strings.NewReader("7\n1\n\n3\n"), &out, false, r)
	if want := (PlanOutcome{Next: NextPlan, Plan: PlanOptions{Kind: KindRules, Repeat: KindUnknown}}); err != nil || got != want {
		t.Errorf("by number: %+v, %v\n%s", got, err, out.String())
	}
	for _, s := range []string{
		"Read: PagerDuty and JSM. Plan: not chosen yet.\n",
		"Plan?\n1. the migration. The plan is the one apply runs.\n2. the users' contacts. ",
		"\n3. the notification rules. The plan stages the notification rules",
		"\n4. the activation of the notification rules. The plan reviews the activation",
		"Enter a number between 1 and 4: That is not a number between 1 and 4.\nEnter a number between 1 and 4: ",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}
	// The end of the input plans nothing.
	out.Reset()
	if got, err := ReviewPlan(context.Background(), strings.NewReader("7\n1\n"), &out, false, r); err != nil || got != (PlanOutcome{}) {
		t.Errorf("the end of the input at the kind: %+v, %v", got, err)
	}
}
