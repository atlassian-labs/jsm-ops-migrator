package tui

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
)

// Apply by itself takes the plan shown last, which may be another than the
// one on screen. The line of apply names the command with the version.
func TestApplyIsNamedWithTheVersionOnScreen(t *testing.T) {
	ready := elevenItems()
	ready.Messages, ready.Mappings = nil, &Line{Text: "User mappings saved: 7 accept, 0 defer, 0 skip", Tone: Good}
	ready.Apply = "jsm-ops-migrator apply --version 2"
	if m, _ := planning(t, planSized(ready, 120, 40), "↓↓⏎"); m.notice != "Run 'jsm-ops-migrator apply --version 2' after leaving the review." {
		t.Errorf("enter on apply: %q", m.notice)
	}
	// While something stands before apply, its line says that and no more.
	if m, _ := planning(t, planSized(elevenItems(), 120, 40), "↓↓↓⏎"); m.notice != "Apply comes after the lines above it." {
		t.Errorf("enter on an apply that is not next: %q", m.notice)
	}

	// A reader who takes the review a line at a time is told the same once
	// apply is next, and not before.
	t.Setenv("ACCESSIBLE", "1")
	said := func(r PlanReview) string {
		var out bytes.Buffer
		if err := ReviewPlan(context.Background(), strings.NewReader("4\n"), &out, false, r); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := said(ready); !strings.Contains(got, "  Apply: 8 calls\n  To apply it, leave the review and run 'jsm-ops-migrator apply --version 2'.\n") {
		t.Errorf("a plan ready to apply, by lines:\n%s", got)
	}
	waiting := elevenItems()
	waiting.Apply = ready.Apply
	if got := said(waiting); strings.Contains(got, "To apply it") {
		t.Errorf("a plan with something before apply, by lines:\n%s", got)
	}
}

// The user mappings saved for a plan leave out the calls of the users they
// defer or skip. Those calls are not counted as apply's, not shown as
// items that make a call, and marked where the item is read.
func TestCallsLeftOutByTheUserMappingsAreNotApplys(t *testing.T) {
	r := elevenItems()
	r.Messages, r.Mappings = nil, &Line{Text: "User mappings saved: 2 accept, 5 defer, 0 skip", Tone: Good}
	left := map[string]string{"users/access/P2": "defer", "users/P2": "defer", "users/access/P7": "skip", "users/P7": "skip"}
	for i, it := range r.Items {
		r.Items[i].LeftOut = left[it.Key]
	}
	m := planSized(r, 120, 40)
	if got := planScreen(m); !strings.Contains(got, "\n  → Apply: 4 calls, 4 left out by the user mappings\n") {
		t.Errorf("the front page:\n%s", got)
	}
	items, _ := planning(t, m, "2↓↓")
	if got := planScreen(items); !strings.Contains(got, "\n11 items in the order apply takes them • 4 make a call, 4 left out by the user mappings\n") ||
		!strings.Contains(got, "\nusers/access/P2 • create • left out\n") {
		t.Errorf("the items:\n%s", got)
	}
	calling, _ := planning(t, m, "2f")
	var shown []string
	for _, i := range calling.items.shown {
		shown = append(shown, r.Items[i].Key)
	}
	if want := "users/access/P1 users/P1 users/access/P4 users/P4"; strings.Join(shown, " ") != want {
		t.Errorf("the items that make a call: %q, want %q", shown, want)
	}
	// A skip that the plan itself proposed was never a call.
	if r.Items[4].Action != "skip" || r.Items[4].runs() || calling.leftOut != 4 {
		t.Errorf("the plan's own skip: %+v, %d left out", r.Items[4], calling.leftOut)
	}
}

// longItem is a plan with an item whose details take many lines, and whose
// long list of names is whole only in full.
func longItem() PlanReview {
	r := elevenItems()
	var details []string
	for i := range 30 {
		details = append(details, fmt.Sprintf("Detail %02d of what the item sends.", i+1))
	}
	short := append(append([]string{}, details...), "Needed by teams/T1, teams/T2 and 5 more")
	full := append(append([]string{}, details...), "Needed by teams/T1, teams/T2, teams/T3, teams/T4, teams/T5, teams/T6, teams/T7")
	r.Items = append([]PlanItem{{Key: "escalation_policies/E1", Action: "create", Summary: "Create the escalation policy.", Calls: true, Details: short, Full: full}}, r.Items...)
	return r
}

// The details under a list have the lines a low terminal can spare, and a
// taller one gives them up to half of what the list and they share. What
// still does not fit says how to read it: d shows the entry on a screen of
// its own, a line or a page at a time, with nothing left out.
func TestTheDetailsOfAnEntryAreAllReachable(t *testing.T) {
	low := planSized(longItem(), 120, 24)
	low, _ = planning(t, low, "2")
	if got := planScreen(low); !strings.Contains(got, "\nDetail 05 of what the item sends.\n… 26 lines more: d shows all of it\n") {
		t.Errorf("a terminal of 24 lines:\n%s", got)
	}
	tall, _ := planning(t, planSized(longItem(), 120, 60), "2")
	if got := planScreen(tall); !strings.Contains(got, "\nDetail 20 of what the item sends.\n… 11 lines more: d shows all of it\n") ||
		!strings.Contains(got, "\n  12  users/P7 ") {
		t.Errorf("a terminal of 60 lines:\n%s", got)
	}

	// In full, on the low terminal, which keeps its last line free: the
	// first page, the next ones, the end with every name of the list, and
	// back to where the list stood.
	full, _ := planning(t, low, "d")
	got := planScreen(full)
	if !full.full || !strings.Contains(got, "\nAll of it: lines 1 to 14 of 33\n\nescalation_policies/E1 • create\nCreate the escalation policy.\nDetail 01 of what the item sends.\n") ||
		!strings.HasSuffix(got, "\n↑/↓ line • n next page • b page back • esc back to the list") || len(strings.Split(got, "\n")) != 23 {
		t.Errorf("in full:\n%s", got)
	}
	for keys, want := range map[string]string{
		"n":    "All of it: lines 15 to 28 of 33\n\nDetail 13 of",
		"nn":   "All of it: lines 20 to 33 of 33\n\nDetail 18 of",
		"nnnb": "All of it: lines 6 to 19 of 33\n\nDetail 04 of",
		"↓↓↑":  "All of it: lines 2 to 15 of 33\n\nCreate the escalation policy.",
		"↑↑":   "All of it: lines 1 to 14 of 33\n\nescalation_policies/E1",
	} {
		if m, _ := planning(t, full, keys); !strings.Contains(planScreen(m), want) {
			t.Errorf("after %q:\n%s", keys, planScreen(m))
		}
	}
	end, _ := planning(t, full, "nn")
	if got := planScreen(end); !strings.Contains(got, "\nDetail 30 of what the item sends.\nNeeded by teams/T1, teams/T2, teams/T3, teams/T4, teams/T5, teams/T6, teams/T7\n") {
		t.Errorf("the end of it:\n%s", got)
	}
	for _, key := range []string{"⎋", "d", "q", "⏎"} {
		back, ended := planning(t, end, key)
		if ended || back.full || back.section != itemsSection || back.items.cursor != 0 || !strings.Contains(planScreen(back), ">  1  escalation_policies/E1") {
			t.Errorf("%q in full: ended %v, in full %v\n%s", key, ended, back.full, planScreen(back))
		}
	}
	// A section's key opens that section from there, as everywhere.
	if m, _ := planning(t, end, "3"); m.full || m.section != messagesSection {
		t.Errorf("3 in full: in full %v, section %d", m.full, m.section)
	}

	// An entry that fits is shown whole, and says so. Messages and changes
	// open in full the same way, and a list that shows nothing has nothing
	// to open.
	short, _ := planning(t, low, "↓d")
	if got := planScreen(short); !short.full || !strings.Contains(got, "\nAll of it\n\nusers/access/P1 • create • new since v1\n") {
		t.Errorf("an entry that fits:\n%s", got)
	}
	if m, _ := planning(t, low, "3d"); !m.full || !strings.Contains(planScreen(m), "\nAll of it\n\nuser_seats • warning • changed since v1\n") {
		t.Errorf("a message in full:\n%s", planScreen(m))
	}
	if m, _ := planning(t, low, "4d"); !m.full || !strings.Contains(planScreen(m), "\nAll of it\n\n") {
		t.Errorf("a change in full:\n%s", planScreen(m))
	}
	if m, _ := planning(t, low, "/no such item⏎d"); m.full || m.notice != "The list shows no entry." {
		t.Errorf("d on an empty list: in full %v, notice %q", m.full, m.notice)
	}
	if m, _ := planning(t, low, "1d"); m.full {
		t.Error("d on the front page opened an entry")
	}

	// A reader who takes the review a line at a time gets every name too.
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	if err := ReviewPlan(context.Background(), strings.NewReader("1\n4\n"), &out, false, longItem()); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\n   Needed by teams/T1, teams/T2, teams/T3, teams/T4, teams/T5, teams/T6, teams/T7\n") || strings.Contains(got, "and 5 more") {
		t.Errorf("by lines:\n%s", got)
	}
}

// A notice can name the command to run next, which is of no use cut short:
// with a workspace given, the command that applies the plan does not fit
// beside the words around it in 80 columns, and the version at its end is
// what the operator came to read. The notice takes the lines it needs, and
// the command stays on one line while a line has room for it.
func TestANoticeThatNamesACommandIsShownWhole(t *testing.T) {
	const keys = "\n↑/↓ move • enter open • 1-4 section • q leave"
	ready := elevenItems()
	ready.Messages, ready.Mappings = nil, &Line{Text: "User mappings saved: 7 accept, 0 defer, 0 skip", Tone: Good}
	ready.Since, ready.Changed, ready.Changes = 0, "", nil
	fits := func(got string) {
		t.Helper()
		for _, l := range strings.Split(got, "\n") {
			if len([]rune(l)) > 79 || strings.HasSuffix(l, "…") {
				t.Errorf("a line is cut or too long: %q", l)
			}
		}
	}
	ready.Apply = "jsm-ops-migrator --workspace /srv/migrations/acme apply --version 2"
	m, _ := planning(t, planSized(ready, 80, 24), "↓↓⏎")
	got := planScreen(m)
	if !strings.HasSuffix(got, "\n\nRun 'jsm-ops-migrator --workspace /srv/migrations/acme apply --version 2' after\nleaving the review."+keys) {
		t.Errorf("a command a line has room for:\n%s", got)
	}
	fits(got)

	// A command longer than the line breaks between its words, and a path
	// longer than the line at its slashes.
	ready.Apply = "jsm-ops-migrator --workspace /Users/operator/Documents/migrations/acme-production apply --version 2"
	m, _ = planning(t, planSized(ready, 80, 24), "↓↓⏎")
	got = planScreen(m)
	if !strings.HasSuffix(got, "\n\nRun 'jsm-ops-migrator --workspace\n/Users/operator/Documents/migrations/acme-production apply --version 2' after\nleaving the review."+keys) {
		t.Errorf("a command longer than the line:\n%s", got)
	}
	fits(got)

	// A terminal too short for the page keeps the notice and the keys: the
	// page above them gives way.
	m, _ = planning(t, planSized(ready, 80, 8), "↓↓⏎")
	if got := planScreen(m); !strings.HasSuffix(got, "\n> → Apply: 8 calls\nRun 'jsm-ops-migrator --workspace\n/Users/operator/Documents/migrations/acme-production apply --version 2' after\nleaving the review."+keys) ||
		len(strings.Split(got, "\n")) > 7 {
		t.Errorf("80x8:\n%s", got)
	}
}

// The command that decides the user mappings refuses a plan nothing can be
// decided for, or takes another one. Enter on their line names it where it
// takes this plan, and says why nothing is decided where it does not.
func TestTheUserMappingsLineNamesNoCommandThatRefusesThePlan(t *testing.T) {
	if m, _ := planning(t, planSized(elevenItems(), 120, 40), "↓⏎"); m.notice != "The user mappings are decided with plan review-mappings." {
		t.Errorf("a plan to decide for: %q", m.notice)
	}
	const why = "This plan was made by an earlier version of jsm-ops-migrator, and its user mappings cannot be reviewed: run plan again to make a new one."
	old := elevenItems()
	old.Messages, old.ReadOnly = nil, why
	old.Since, old.Changed, old.Changes = 0, "", nil
	old.Mappings = &Line{Text: "User mappings: cannot be reviewed in this plan, so plan again", Tone: Bad}
	m, _ := planning(t, planSized(old, 80, 24), "↓⏎")
	got := planScreen(m)
	if m.notice != why || strings.Contains(got, "review-mappings") || strings.Contains(got, "Apply:") ||
		!strings.Contains(got, "\nBefore apply\n  ✓ No blockers\n> ✗ User mappings: cannot be reviewed in this plan, so plan again\n\nWhat the plan holds\n") ||
		!strings.HasSuffix(got, "\n\nThis plan was made by an earlier version of jsm-ops-migrator, and its user\nmappings cannot be reviewed: run plan again to make a new one.\n↑/↓ move • enter open • 1-4 section • q leave") {
		t.Errorf("a plan whose user mappings cannot be reviewed: notice %q\n%s", m.notice, got)
	}
}
