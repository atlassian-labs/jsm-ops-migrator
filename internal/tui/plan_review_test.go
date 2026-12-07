package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	inviteSummary = "If approved, invite this login by email to grant JSM access on the target site (one agent seat)."
	waitSummary   = "If approved, invite this login by email for JSM access, then wait for its Operations account."
	seatsText     = "Up to 4 JSM agent seats are needed if every proposed invitation is approved. 1 seats remain. Apply checks approved invitations again before writing."
)

// elevenItems is a second plan version of the users step: four invitations
// with the check that follows each, one user left out and two left to the
// operator. Two invitations are new since the first version, and their
// checks changed with them.
func elevenItems() PlanReview {
	item := func(user int, key, action, summary, since string, details ...string) PlanItem {
		calls := action == "create" || action == "verify"
		return PlanItem{Key: key, Action: action, Summary: summary, Since: since, Details: details, User: user, Calls: calls, Waits: calls}
	}
	invited := func(email, source string) ReviewUser {
		return ReviewUser{Email: email, Source: source, Proposed: "propose_invite", Reason: waitSummary, Acceptable: true, Authorizes: "invitation"}
	}
	return PlanReview{
		Title: "Plan v2 • acme.atlassian.net",
		Made:  "Made 2 Dec 2026 13:59 UTC from the PagerDuty read of 13:59 (complete) and the JSM read of 13:59 (complete).",
		Users: &Review{
			Title:  "Review user mappings: plan v2",
			Saving: "Saving records these decisions for plan v2 in this workspace only.",
			Users: []ReviewUser{
				invited("changed@example.com", "PagerDuty user P1, role admin"),
				invited("missing@example.com", "PagerDuty user P2, role user"),
				{Email: "pending@example.com", Source: "PagerDuty user P3, role user", Proposed: "exclude_pending", Reason: "PagerDuty invitation is pending."},
				invited("stakeholder@example.com", "PagerDuty user P4, role read_only_limited_user"),
				{Email: "inactive@example.com", Source: "PagerDuty user P5, role user", Proposed: "review_inactive",
					Reason: "The directory did not confirm an active account.", NeedsReview: true},
				{Email: "ambiguous@example.com", Source: "PagerDuty user P6, role user", Proposed: "review_ambiguous",
					Reason: "Conflicting directory records for this exact email.", NeedsReview: true,
					Candidates: []ReviewCandidate{
						{ID: "id-amb1", Account: "amb1", Facts: "account active, organization membership active, JSM access yes"},
						{ID: "id-amb2", Account: "amb2", Facts: "account active, organization membership active, JSM access unknown",
							Problem: "Active exact match; target-site JSM access is unknown."},
					}},
				{Email: "other-site@example.com", Source: "PagerDuty user P7, role user", Proposed: "propose_access",
					Reason: "Active exact match needs JSM access on the target site.", Account: "other-site", AccountID: "id-7", Access: "no",
					Acceptable: true, Authorizes: "access grant"},
			},
		},
		Counts:  [][]string{{"Step", "create", "update", "map", "skip", "manual", "verify"}, {"users", "4", "0", "0", "1", "2", "4"}},
		Since:   1,
		Changed: "2 items added, 0 removed, 2 changed • 0 new messages, 0 no longer raised, 1 changed",
		Messages: []PlanMessage{{
			Class: WarningMessage, ID: "user_seats", Code: "user_seats", Text: seatsText,
			Todo:  "Apply runs only after this warning is accepted, with a reason.",
			Since: "changed", Was: []string{"Was information in v1."},
		}},
		Changes: []PlanChange{
			{Kind: "added", What: "users/access/P1", Is: "create", Text: inviteSummary},
			{Kind: "added", What: "users/access/P4", Is: "create", Text: inviteSummary},
			{Kind: "changed", What: "users/P1", Is: "verify", Text: waitSummary, Details: []string{"Action: manual, now verify", "Also changed: its summary, what it waits for"}},
			{Kind: "changed", What: "users/P4", Is: "verify", Text: "Stakeholder selected for standard user access. " + waitSummary,
				Details: []string{"Action: skip, now verify", `Decision: "exclude_stakeholder", now "propose_invite"`, "Also changed: its summary, what it waits for"}},
			{Kind: "changed", What: "user_seats", Is: "warning", Text: seatsText, Details: []string{"Class: information, now warning"}, Message: true},
		},
		Items: []PlanItem{
			item(1, "users/access/P1", "create", inviteSummary, "new", `Sends: {"email":"changed@example.com"}`, "Needed by users/P1"),
			item(1, "users/P1", "verify", waitSummary, "changed", "After users/access/P1"),
			item(2, "users/access/P2", "create", inviteSummary, "", `Sends: {"email":"missing@example.com"}`, "Needed by users/P2"),
			item(2, "users/P2", "verify", waitSummary, "", "After users/access/P2"),
			item(3, "users/P3", "skip", "PagerDuty invitation is pending.", ""),
			item(4, "users/access/P4", "create", inviteSummary, "new", `Sends: {"email":"stakeholder@example.com"}`, "Needed by users/P4"),
			item(4, "users/P4", "verify", "Stakeholder selected for standard user access. "+waitSummary, "changed", "After users/access/P4"),
			item(5, "users/P5", "manual", "The directory did not confirm an active account.", ""),
			item(6, "users/P6", "manual", "Conflicting directory records for this exact email.", ""),
			item(7, "users/access/P7", "create", inviteSummary, "", `Sends: {"email":"other-site@example.com"}`, "Needed by users/P7"),
			item(7, "users/P7", "verify", waitSummary, "", "After users/access/P7"),
		},
	}
}

// planning is the plan review after the keys, and whether the last one
// ended it.
func planning(t *testing.T, m tea.Model, keys string) (planModel, bool) {
	t.Helper()
	var cmd tea.Cmd
	for _, k := range typed(keys) {
		m, cmd = m.Update(k)
	}
	return m.(planModel), cmd != nil
}

func planScreen(m planModel) string { return escapeRe.ReplaceAllString(m.render(), "") }

// planSized is the plan review of r in a terminal of that size.
func planSized(r PlanReview, width, height int) planModel {
	var m tea.Model = newPlanModel(NewTheme(true, false), r)
	m, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return m.(planModel)
}

// The review opens on its front page: when the plan was made, what stands
// between it and apply, what it holds and what differs from the version
// before.
func TestThePlanReviewOpensOnWhatStandsBeforeApply(t *testing.T) {
	m := planSized(elevenItems(), 120, 40)
	want := strings.Join([]string{
		"Plan v2 • acme.atlassian.net",
		"────────────────────────────",
		"‹ 1 Overview ›  2 Items 11    3 Messages 1    4 Changes 5    5 Users 7",
		"",
		"Made 2 Dec 2026 13:59 UTC from the PagerDuty read of 13:59 (complete) and the JSM read of 13:59 (complete).",
		"",
		"Before apply",
		"> ✓ No blockers",
		"  → User mappings: not saved yet, 2 need review",
		"  ! 1 warning to accept",
		"  - Apply: 8 calls, after the lines above",
		"",
		"What the plan holds",
		"  Step   create  update  map  skip  manual  verify",
		"  users       4       0    0     1       2       4",
		"  Messages: 0 blockers, 1 warning, 0 manual tasks, 0 information",
		"",
		"Since v1",
		"  2 items added, 0 removed, 2 changed • 0 new messages, 0 no longer raised, 1 changed",
		"",
		"",
		"↑/↓ move • enter open • r plan again • 1-5 section • q leave",
	}, "\n")
	if got := planScreen(m); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	// A plan nothing can be decided for says why, and a first version has
	// nothing to be compared with.
	r := elevenItems()
	r.ReadOnly, r.Since, r.Changed = "Plan v2 is not the latest plan version.", 0, ""
	got := planScreen(planSized(r, 120, 40))
	if !strings.Contains(got, "(complete).\nPlan v2 is not the latest plan version.\n\nBefore apply\n") || strings.Contains(got, "Since v") {
		t.Errorf("read-only first version:\n%s", got)
	}
	// Either key leaves, from any section.
	for _, keys := range []string{"q", "⎋", "2q"} {
		if left, ended := planning(t, m, keys); !ended || planScreen(left) != "" {
			t.Errorf("%q: ended %v, screen %q", keys, ended, planScreen(left))
		}
	}
}

// The second section lists every item in the plan's order with what it
// does, shows the one under the cursor in full, and narrows to the items
// that make a call, to those that differ from the version before, and to a
// search.
func TestThePlanReviewListsEveryItemAndNarrowsTheList(t *testing.T) {
	m, _ := planning(t, planSized(elevenItems(), 100, 40), "2↓")
	want := strings.Join([]string{
		"Plan v2 • acme.atlassian.net",
		"────────────────────────────",
		"  1 Overview  ‹ 2 Items 11 ›  3 Messages 1    4 Changes 5    5 Users 7",
		"",
		"11 items in the order apply takes them • 8 make a call",
		"Showing all items",
		"",
		"   #  Item             Action  What it does                                               Since v1",
		"   1  users/access/P1  create  If approved, invite this login by email to grant JSM acc…  new",
		">  2  users/P1         verify  If approved, invite this login by email for JSM access, …  changed",
		"   3  users/access/P2  create  If approved, invite this login by email to grant JSM acc…",
		"   4  users/P2         verify  If approved, invite this login by email for JSM access, …",
		"   5  users/P3         skip    PagerDuty invitation is pending.",
		"   6  users/access/P4  create  If approved, invite this login by email to grant JSM acc…  new",
		"   7  users/P4         verify  Stakeholder selected for standard user access. If approv…  changed",
		"   8  users/P5         manual  The directory did not confirm an active account.",
		"   9  users/P6         manual  Conflicting directory records for this exact email.",
		"  10  users/access/P7  create  If approved, invite this login by email to grant JSM acc…",
		"  11  users/P7         verify  If approved, invite this login by email for JSM access, …",
		"",
		"users/P1 • verify • changed since v1",
		"If approved, invite this login by email for JSM access, then wait for its Operations account.",
		"After users/access/P1",
		"User mapping of changed@example.com: accept, not saved yet",
		"Runs only once this user is accepted and the user mappings are saved.",
		"",
		"",
		"",
		"↑/↓ item • enter its user • d in full • f filter • / search • 1-5 section • q leave",
	}, "\n")
	if got := planScreen(m); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	// The filter keeps the cursor on its item, or on the next one shown,
	// and the items keep their numbers in the plan.
	m, _ = planning(t, m, "↓↓↓f")
	got := planScreen(m)
	if !strings.Contains(got, "Showing only the items that make a call\n") ||
		!strings.Contains(got, "   4  users/P2         verify  If approved, invite this login by email for JSM access, …\n>  6  users/access/P4  create") ||
		strings.Contains(got, "users/P3 ") || strings.Contains(got, "users/P5 ") {
		t.Errorf("calls only:\n%s", got)
	}
	m, _ = planning(t, m, "f")
	if got = planScreen(m); !strings.Contains(got, "Showing only the items new or changed since v1\n") ||
		len(m.items.shown) != 4 || !strings.Contains(got, ">  6  users/access/P4  create") {
		t.Errorf("new or changed: %d shown\n%s", len(m.items.shown), got)
	}
	if m, _ = planning(t, m, "f"); m.items.only != everyEntry || len(m.items.shown) != 11 || m.items.shown[m.items.cursor] != 5 {
		t.Errorf("back to all: filter %d, %d shown, cursor on %d", m.items.only, len(m.items.shown), m.items.shown[m.items.cursor])
	}
	// A first version has nothing to differ from: its filter has two turns.
	first := elevenItems()
	first.Since = 0
	if two, _ := planning(t, planSized(first, 100, 40), "2ff"); two.items.only != everyEntry || strings.Contains(planScreen(two), "Since v") {
		t.Errorf("first version: filter %d\n%s", two.items.only, planScreen(two))
	}

	withDetails := elevenItems()
	withDetails.Items[0].SummaryDetails = []string{"Removed JSM push contact after 3 min."}
	searched, _ := planning(t, planSized(withDetails, 100, 40), "2/push⏎")
	if len(searched.items.shown) != 1 || !strings.Contains(planScreen(searched), "Removed JSM push contact") {
		t.Fatal("delivery details missing from item search")
	}

	// A search is typed above the keys that end it. It looks in the key,
	// the action and what the item does, whatever the case.
	m, _ = planning(t, m, "/Stake")
	if got = planScreen(m); !strings.HasSuffix(got, "\n\nSearch the items: Stake█\nenter search • esc back") {
		t.Errorf("typing:\n%s", got)
	}
	m, _ = planning(t, m, "⏎")
	if got = planScreen(m); len(m.items.shown) != 1 || !strings.Contains(got, "Showing all items, matching \"Stake\"\n") ||
		!strings.Contains(got, ">  7  users/P4         verify  Stakeholder selected") {
		t.Errorf("searched: %d shown\n%s", len(m.items.shown), got)
	}
	// Esc leaves a search as it was, the keys of the screen are letters
	// while one is typed, and a search for nothing shows every item again.
	if m, ended := planning(t, m, "/q1⎋"); ended || m.query != "Stake" || m.section != itemsSection || m.typing != notTyping {
		t.Errorf("esc: ended %v, query %q, section %d, typing %d", ended, m.query, m.section, m.typing)
	}
	m, _ = planning(t, m, "/")
	m, _ = planning(t, m, "⌫⌫⌫⌫⌫⏎")
	if len(m.items.shown) != 11 || m.query != "" {
		t.Errorf("cleared: %d shown, query %q", len(m.items.shown), m.query)
	}
	m, _ = planning(t, m, "/nothing like it⏎")
	if got = planScreen(m); len(m.items.shown) != 0 || !strings.Contains(got, "  No item to show.\n") ||
		!strings.Contains(got, "\nNo item matches: / and enter alone show every item again.\n") {
		t.Errorf("no match:\n%s", got)
	}
}

// fourMessages is elevenItems with a message of each class: a blocker
// about the whole plan, a warning and a manual task about an item each,
// and information.
func fourMessages() PlanReview {
	r := elevenItems()
	r.Messages = []PlanMessage{
		{Class: BlockerMessage, ID: "users_jsm_read", Code: "users_jsm_read", Text: "The JSM read is incomplete.", Todo: "Fix this, then plan again: apply runs no plan with a blocker.", Since: "new"},
		{Class: WarningMessage, ID: "users/P4/stakeholder_access", Code: "stakeholder_access", About: "users/P4", Text: "A stakeholder gets standard access.",
			Todo: "Apply runs only after this warning is accepted, with a reason."},
		{Class: ManualMessage, ID: "users/P5/inactive", Code: "inactive", About: "users/P5", Text: "Confirm the account with its owner.", Todo: "Do this by hand."},
		{Class: InformationMessage, ID: "users_counted", Code: "users_counted", Text: "Seven users were read.", Todo: "Nothing to do."},
	}
	return r
}

// The front page says what stands between the plan and apply, in the
// order it is dealt with, and Enter on a line opens what clears it.
func TestTheFrontPageOpensWhatStandsBeforeApply(t *testing.T) {
	m := planSized(fourMessages(), 120, 40)
	if got := planScreen(m); !strings.Contains(got, "\nBefore apply\n> ✗ 1 blocker to fix, then plan again\n  → User mappings: not saved yet, 2 need review\n"+
		"  ! 1 warning to accept\n  - Apply: 8 calls, once a new plan has no blocker\n") ||
		!strings.Contains(got, "\n  Messages: 1 blocker, 1 warning, 1 manual task, 1 information\n") {
		t.Errorf("a plan with a blocker:\n%s", got)
	}
	// The blockers and the warnings open the messages, narrowed to them.
	opened, _ := planning(t, m, "⏎")
	if got := planScreen(opened); opened.section != messagesSection || !strings.Contains(got, "Showing only the blockers\n") ||
		!strings.Contains(got, "\n> blocker      users_jsm_read") || strings.Contains(got, "stakeholder_access") {
		t.Errorf("enter on the blockers:\n%s", got)
	}
	opened, _ = planning(t, m, "↓↓⏎")
	if got := planScreen(opened); opened.section != messagesSection || !strings.Contains(got, "Showing only the warnings\n") ||
		!strings.Contains(got, "\n> warning      stakeholder_access  not yet   users/P4") || strings.Contains(got, "users_jsm_read") {
		t.Errorf("enter on the warnings:\n%s", got)
	}
	// The cursor stays on the lines, and the last one says why apply is
	// not next.
	if last, _ := planning(t, m, "↓↓↓↓↓⏎"); last.check != 3 || last.notice != "Apply comes after the lines above it." || last.section != overviewSection {
		t.Errorf("the last line: check %d, notice %q, section %d", last.check, last.notice, last.section)
	}
	if first, _ := planning(t, m, "↓↓↑↑↑"); first.check != 0 {
		t.Errorf("the first line: check %d", first.check)
	}

	// With nothing left to wait for, apply is the next step.
	ready := elevenItems()
	ready.Messages = nil
	for i := range ready.Users.Users {
		ready.Users.Users[i].Saved = startChoice(ready.Users.Users[i])
	}
	if got := planScreen(planSized(ready, 120, 40)); !strings.Contains(got, "\n> ✓ No blockers\n  ✓ User mappings saved: 4 accept, 3 defer, 0 skip\n  → Apply: 8 calls\n\n") {
		t.Errorf("a plan ready to apply:\n%s", got)
	}
	// A plan nothing can be decided for has no apply, and a preview has its
	// blockers alone.
	old := elevenItems()
	old.ReadOnly = "Plan v2 is not the latest plan version."
	if got := planScreen(planSized(old, 120, 40)); !strings.Contains(got, "\n  ! 1 warning to accept\n\nWhat the plan holds") {
		t.Errorf("a plan nothing can be decided for:\n%s", got)
	}
	preview := elevenItems()
	preview.Preview = true
	if got := planScreen(planSized(preview, 120, 40)); !strings.Contains(got, "\nBefore the preview is complete\n> ✓ No blockers\n\nWhat the plan holds") {
		t.Errorf("a preview:\n%s", got)
	}
}

// The third section lists every message with its class, what it is about
// and what it says, shows the one under the cursor in full, narrows to one
// class at a time, and opens the item a message is about.
func TestThePlanReviewListsEveryMessage(t *testing.T) {
	m, _ := planning(t, planSized(elevenItems(), 110, 34), "3")
	want := strings.Join([]string{
		"Plan v2 • acme.atlassian.net",
		"────────────────────────────",
		"  1 Overview    2 Items 11  ‹ 3 Messages 1 ›  4 Changes 5    5 Users 7",
		"",
		"1 message: 0 blockers, 1 warning, 0 manual tasks, 0 information",
		"Showing all messages",
		"",
		"  Class    Message     Accepted  About     What it says                                             Since v1",
		"> warning  user_seats  not yet   the plan  Up to 4 JSM agent seats are needed if every proposed i…  changed",
		"",
		"user_seats • warning • changed since v1",
		"Up to 4 JSM agent seats are needed if every proposed invitation is approved. 1 seats remain. Apply checks",
		"approved invitations again before writing.",
		"Apply runs only after this warning is accepted, with a reason.",
		"Was information in v1.",
		"",
		"",
		"↑/↓ message • a accept • enter its item • d in full • f filter • 1-5 section • q leave",
	}, "\n")
	if got := planScreen(m); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if said, _ := planning(t, m, "⏎"); said.section != messagesSection || said.notice != "This message is about the whole plan, not about one item." {
		t.Errorf("enter on a message about the plan: section %d, notice %q", said.section, said.notice)
	}

	// The filter turns through the classes the plan has messages of.
	m, _ = planning(t, planSized(fourMessages(), 110, 34), "3")
	for _, want := range []string{"Showing only the blockers", "Showing only the warnings", "Showing only the manual tasks", "Showing only the information", "Showing all messages"} {
		m, _ = planning(t, m, "f")
		if got := planScreen(m); !strings.Contains(got, want+"\n") || (want != "Showing all messages" && len(m.messages.shown) != 1) {
			t.Errorf("%s: %d shown\n%s", want, len(m.messages.shown), got)
		}
	}
	// A plan with warnings alone has one turn before all are shown again.
	if one, _ := planning(t, planSized(elevenItems(), 110, 34), "3ff"); one.messages.only != everyEntry {
		t.Errorf("one class: filter %d", one.messages.only)
	}

	// Enter opens the item a message is about, whatever narrowed the items.
	opened, _ := planning(t, m, "2f/P1⏎3↑↑↑↓↓⏎")
	if got := planScreen(opened); opened.section != itemsSection || len(opened.items.shown) != 11 || !strings.Contains(got, ">  8  users/P5         manual") {
		t.Errorf("enter on a message about an item:\n%s", got)
	}
	// A plan without messages says so.
	none := elevenItems()
	none.Messages = nil
	if got := planScreen(func() planModel { m, _ := planning(t, planSized(none, 110, 34), "3"); return m }()); !strings.Contains(got, "\n0 messages: 0 blockers, 0 warnings, 0 manual tasks, 0 information\n") ||
		!strings.Contains(got, "\n  The plan raises no message.\n") {
		t.Errorf("no messages:\n%s", got)
	}
}

// The fourth section lists what differs from the version before, shows how
// the entry under the cursor changed, and opens it where it is now.
func TestThePlanReviewListsWhatChanged(t *testing.T) {
	m, _ := planning(t, planSized(elevenItems(), 110, 34), "4↓↓↓")
	want := strings.Join([]string{
		"Plan v2 • acme.atlassian.net",
		"────────────────────────────",
		"  1 Overview    2 Items 11    3 Messages 1  ‹ 4 Changes 5 ›  5 Users 7",
		"",
		"Since v1: 2 items added, 0 removed, 2 changed • 0 new messages, 0 no longer raised, 1 changed",
		"Showing every change",
		"",
		"  Change   What             What it does or says",
		"  added    users/access/P1  If approved, invite this login by email to grant JSM access on the target site (…",
		"  added    users/access/P4  If approved, invite this login by email to grant JSM access on the target site (…",
		"  changed  users/P1         If approved, invite this login by email for JSM access, then wait for its Operat…",
		"> changed  users/P4         Stakeholder selected for standard user access. If approved, invite this login by…",
		"  changed  user_seats       Up to 4 JSM agent seats are needed if every proposed invitation is approved. 1 s…",
		"",
		"users/P4 • verify • changed",
		"Action: skip, now verify",
		"Decision: \"exclude_stakeholder\", now \"propose_invite\"",
		"Also changed: its summary, what it waits for",
		"Now: Stakeholder selected for standard user access. If approved, invite this login by email for JSM access,",
		"then wait for its Operations account.",
		"",
		"",
		"↑/↓ change • enter open it • d in full • 1-5 section • q leave",
	}, "\n")
	if got := planScreen(m); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	// Enter opens the item or the message as the plan has it now.
	if item, _ := planning(t, m, "⏎"); item.section != itemsSection || !strings.Contains(planScreen(item), ">  7  users/P4         verify") {
		t.Errorf("enter on a changed item:\n%s", planScreen(item))
	}
	if msg, _ := planning(t, m, "↓⏎"); msg.section != messagesSection || !strings.Contains(planScreen(msg), "\n> warning  user_seats  not yet") {
		t.Errorf("enter on a changed message:\n%s", planScreen(msg))
	}
	// What was removed is not there to open, and its details say what it
	// was.
	r := elevenItems()
	r.Changes = []PlanChange{{Kind: "removed", What: "users/P9", Is: "skip", Text: "PagerDuty invitation is pending."}}
	gone, _ := planning(t, planSized(r, 110, 34), "4⏎")
	if got := planScreen(gone); gone.section != changesSection || gone.notice != "It is not in this plan anymore." ||
		!strings.Contains(got, "\nusers/P9 • skip • removed\nWas: PagerDuty invitation is pending.\n") {
		t.Errorf("a removed item: notice %q\n%s", gone.notice, got)
	}

	// A first version has nothing to compare with, and a version that does
	// the same as the one before says so.
	first := elevenItems()
	first.Since, first.Changes = 0, nil
	shown, _ := planning(t, planSized(first, 110, 34), "4")
	if got := planScreen(shown); !strings.Contains(got, "‹ 4 Changes ›  5 Users 7\n\nThis is the first plan, so there is nothing to compare it with.\n") || !strings.HasSuffix(got, "\n1-5 section • q leave") {
		t.Errorf("a first version:\n%s", got)
	}
	same := elevenItems()
	same.Changed, same.Changes = "Nothing changed.", nil
	shown, _ = planning(t, planSized(same, 110, 34), "4⏎")
	if got := planScreen(shown); !strings.Contains(got, "\nSince v1: Nothing changed.\n") || !strings.Contains(got, "\n  Nothing changed since v1.\n") {
		t.Errorf("an unchanged version:\n%s", got)
	}
	// A version that holds the same in another order did change, and no
	// entry of the list says how: the section does, in place of the list.
	moved := elevenItems()
	moved.Changes, moved.Reordered = nil, "the items"
	moved.Changed = "0 items added, 0 removed, 0 changed • 0 new messages, 0 no longer raised, 0 changed • the items are in another order"
	shown, _ = planning(t, planSized(moved, 80, 24), "4")
	if got := planScreen(shown); !strings.Contains(got, "‹ 4 Changes 0 ›  5 Users 7\n\nOnly the order changed since v1: the items are in another order. Nothing was\nadded, removed or changed.\n") ||
		strings.Contains(got, "Nothing changed") || !strings.HasSuffix(got, "\n1-5 section • q leave") {
		t.Errorf("a version in another order:\n%s", got)
	}
	// With a change to list, the list is what the section shows.
	moved.Changes = elevenItems().Changes[:1]
	shown, _ = planning(t, planSized(moved, 110, 34), "4")
	if got := planScreen(shown); !strings.Contains(got, "\n> added    users/access/P1  ") || strings.Contains(got, "Only the order changed") {
		t.Errorf("a version with a change, in another order:\n%s", got)
	}
}

// What is pasted into a search arrives as one message, and stays on one
// line whatever it holds.
func TestAPasteGoesIntoTheSearch(t *testing.T) {
	m, _ := planning(t, planSized(elevenItems(), 100, 40), "2/")
	next, _ := m.Update(tea.PasteMsg{Content: "users/\nP7\x1b[2J"})
	if m = next.(planModel); m.typed != "users/ P7 [2J" {
		t.Errorf("typed %q", m.typed)
	}
	// Outside a search a paste is not a key of the screen.
	next, _ = planSized(elevenItems(), 100, 40).Update(tea.PasteMsg{Content: "2q"})
	if m = next.(planModel); m.section != overviewSection || m.done {
		t.Errorf("section %d, done %v", m.section, m.done)
	}
}

// manyItems is a plan of n items whose details take two lines.
func manyItems(n int) PlanReview {
	r := PlanReview{Title: "Plan v1", Made: "Made now.", Counts: [][]string{{"Step", "create"}, {"teams", fmt.Sprint(n)}}}
	for i := range n {
		r.Items = append(r.Items, PlanItem{Key: fmt.Sprintf("teams/T%04d", i+1), Action: "create", Summary: "Create the team.", Calls: true})
	}
	return r
}

// A long plan is shown a page at a time, and only the page is laid out:
// a key press does not go through every item.
func TestThePlanReviewShowsALongPlanAPageAtATime(t *testing.T) {
	m, _ := planning(t, planSized(manyItems(25000), 100, 60), "2")
	got := planScreen(m)
	if n := strings.Count(got, "\n   ") + strings.Count(got, "\n>  "); n != maxPageRows+1 {
		t.Errorf("a page of a tall terminal holds %d lines of items and their names, want %d:\n%s", n, maxPageRows+1, got)
	}
	if !strings.Contains(got, "Showing all items • page 1 of 1250 (n next, b back)\n") || !strings.Contains(got, ">     1  teams/T0001   create  Create the team.\n") {
		t.Errorf("first page:\n%s", got)
	}
	m, _ = planning(t, m, "nn↓")
	if got = planScreen(m); !strings.Contains(got, "page 3 of 1250") || !strings.Contains(got, ">    42  teams/T0042   create") || strings.Contains(got, "teams/T0040 ") {
		t.Errorf("third page:\n%s", got)
	}
	start := time.Now()
	for range 200 {
		m, _ = planning(t, m, "↓")
		_ = m.render()
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("200 key presses in a plan of 25000 items took %s", took)
	}
}

// The screen never takes more lines or columns than the terminal has. The
// keys stay its last line, and the item under the cursor stays on it. A
// terminal of a usual size needs nothing cut to fit.
func TestThePlanReviewFitsTheTerminal(t *testing.T) {
	r := elevenItems()
	for i := range 60 {
		r.Items = append(r.Items, PlanItem{
			Key: fmt.Sprintf("escalation_policies/a-rather-long-source-identifier-%02d", i), Action: "create", Calls: true,
			Summary: "Create the escalation policy with the rules, the repeat and the teams it has in PagerDuty, in that order.",
			Details: []string{"Sends: " + strings.Repeat(`{"name":"an escalation policy"}`, 6), "After " + strings.Repeat("teams/T1, ", 30) + "teams/T2"},
		})
	}
	for _, size := range []struct{ width, height int }{{80, 24}, {120, 50}, {50, 18}, {30, 12}, {200, 8}} {
		for _, keys := range []string{"", "↓↓", "2", "2↓↓↓↓↓↓", "2nn↓", "2/P4", "2/long-source⏎↓", "3", "3f", "4", "4↓↓↓↓"} {
			m, _ := planning(t, planSized(r, size.width, size.height), keys)
			what := fmt.Sprintf("%dx%d after %q", size.width, size.height, keys)
			// The front page is not a list: it is as long as what it says,
			// and a low terminal shows the start of it.
			if size.width >= 50 && size.height >= 18 && m.section != overviewSection && m.frame().whole() != m.render() {
				t.Errorf("%s: the screen is laid out too large:\n%s", what, escapeRe.ReplaceAllString(m.frame().whole(), ""))
			}
			lines := strings.Split(planScreen(m), "\n")
			if len(lines) > size.height-1 {
				t.Errorf("%s: %d lines", what, len(lines))
			}
			for _, l := range lines {
				if w := lipgloss.Width(l); w > size.width-1 {
					t.Errorf("%s: a line of %d columns: %q", what, w, l)
				}
			}
			end := "leave"
			if m.typing != notTyping {
				end = "back"
			}
			if last := strings.TrimRight(lines[len(lines)-1], " "); size.width >= 50 && !strings.HasSuffix(last, end) {
				t.Errorf("%s: the keys are not the last line: %q", what, last)
			}
			if size.width >= 50 && size.height > 8 && !strings.Contains(strings.Join(lines, "\n"), "\n> ") {
				t.Errorf("%s: the item under the cursor is not on screen:\n%s", what, strings.Join(lines, "\n"))
			}
		}
	}
	// A terminal with no room for every section's name keeps their keys.
	m, _ := planning(t, planSized(elevenItems(), 28, 24), "2")
	if got := planScreen(m); !strings.Contains(got, "\n  1  ‹ 2 Items 11 ›  3    4\n") {
		t.Errorf("narrow sections:\n%s", got)
	}
	// One with no room for what the items do shows it in the details, and
	// one with no room for the table of counts has them in words.
	m, _ = planning(t, planSized(elevenItems(), 60, 30), "2")
	if got := planScreen(m); !strings.Contains(got, "   #  Item             Action  Since v1\n>  1  users/access/P1  create  new\n") ||
		!strings.Contains(got, "\nIf approved, invite this login by email to grant JSM access\non the target site (one agent seat).\n") {
		t.Errorf("60 columns:\n%s", got)
	}
	if got := planScreen(planSized(elevenItems(), 50, 30)); !strings.Contains(got, "\nWhat the plan holds\n  users: 4 create, 1 skip, 2 manual, 4 verify\n") {
		t.Errorf("50 columns:\n%s", got)
	}
}

// Where the terminal gets lines only, the review prints the front page and
// asks what to print next, by number, until the operator leaves.
func TestThePlanReviewInAccessibleMode(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	// The items, a number that is no answer, the messages, the changes, and
	// then leave.
	if _, err := ReviewPlan(context.Background(), strings.NewReader("1\n9\n2\n3\n7\n"), &out, false, elevenItems()); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"Plan v2 • acme.atlassian.net\n────────────────────────────\nMade 2 Dec 2026 13:59 UTC",
		"\nBefore apply:\n  No blockers\n  User mappings: not saved yet, 2 need review\n  1 warning to accept\n  Apply: 8 calls, after the lines above\n",
		"\nWhat the plan holds:\n  Step   create  update  map  skip  manual  verify\n  users       4       0    0     1       2       4\n  Messages: 0 blockers, 1 warning, 0 manual tasks, 0 information\n",
		"\nSince v1: 2 items added, 0 removed, 2 changed • 0 new messages, 0 no longer raised, 1 changed\n",
		"What do you want to see or do?\n1. Items (11)\n2. Messages (1)\n3. Changes since v1 (5)\n4. User mappings (7, 2 need review)\n5. Accept the warnings\n6. Plan again\n7. Leave\nEnter a number between 1 and 7: ",
		"Items in the order apply takes them:\n1. users/access/P1 create: " + inviteSummary + "\n   New since v1\n   Sends: {\"email\":\"changed@example.com\"}\n",
		"\n2. users/P1 verify: " + waitSummary + "\n   Changed since v1\n   After users/access/P1\n   User mapping of changed@example.com: accept, not saved yet\n" +
			"   Runs only once this user is accepted and the user mappings are saved.\n3. users/access/P2 create",
		"\n5. users/P3 skip: PagerDuty invitation is pending.\n   User mapping of pending@example.com: defer, not saved yet\n6. ",
		"That is not a number between 1 and 7.\n",
		"\nMessages: 0 blockers, 1 warning, 0 manual tasks, 0 information\nWarning user_seats: " + seatsText +
			"\n   Apply runs only after this warning is accepted, with a reason.\n   Changed since v1\n   Was information in v1.\n",
		"\nChanges since v1: 2 items added, 0 removed, 2 changed • 0 new messages, 0 no longer raised, 1 changed\nAdded users/access/P1 (create): " + inviteSummary + "\n",
		"\nChanged users/P4 (verify): Stakeholder selected for standard user access. " + waitSummary +
			"\n   Action: skip, now verify\n   Decision: \"exclude_stakeholder\", now \"propose_invite\"\n   Also changed: its summary, what it waits for\nChanged user_seats (warning): ",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output misses %q:\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "\x1b[") || strings.Count(out.String(), "What do you want to see or do?") != 4 {
		t.Errorf("drew on the screen, or did not ask again after each section:\n%s", out.String())
	}
	// A first version has no changes to print, and a preview says what its
	// blockers stand before.
	first := elevenItems()
	first.Since, first.Preview, first.Messages, first.Users = 0, true, nil, nil
	out.Reset()
	if _, err := ReviewPlan(context.Background(), strings.NewReader("2\n4\n"), &out, false, first); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\n1. Items (11)\n2. Messages (0)\n3. Plan again\n4. Leave\n") || !strings.Contains(got, "\nThe plan raises no message.\n") ||
		!strings.Contains(got, "\nBefore the preview is complete:\n  No blockers\n\nWhat the plan holds:") {
		t.Errorf("a first preview:\n%s", got)
	}
	// Input that ends leaves the review, as a canceled command does.
	out.Reset()
	if _, err := ReviewPlan(context.Background(), strings.NewReader(""), &out, false, elevenItems()); err != nil {
		t.Errorf("end of input: %v", err)
	}
	done, stop := context.WithCancel(context.Background())
	stop()
	if _, err := ReviewPlan(done, strings.NewReader("1\n"), &out, false, elevenItems()); err != nil {
		t.Errorf("canceled: %v", err)
	}
}

// The screen takes real key presses: the review runs as a program of its
// own on the alternate screen and leaves the terminal as it was. From the
// menu, which holds that screen already, it clears it and does not leave
// it.
func TestReviewPlanTakesTheKeysOfATerminal(t *testing.T) {
	asAScreen(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	if _, err := ReviewPlan(ctx, strings.NewReader("2\x1b[B/p7\rq"), &out, false, elevenItems()); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "\x1b[?1049h") || !strings.HasSuffix(got, "\x1b[?1049l") {
		t.Errorf("the review must open and leave the alternate screen: %q", got)
	}
	// A canceled command ends the review.
	done, stop := context.WithCancel(context.Background())
	stop()
	if _, err := ReviewPlan(done, strings.NewReader(""), &out, false, elevenItems()); err != nil {
		t.Errorf("canceled: %v", err)
	}

	f, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var copied bytes.Buffer
	if _, err := ReviewPlan(ctx, strings.NewReader("q"), Tee(f, &copied), false, elevenItems()); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(f.Name())
	if got := string(data); strings.Contains(got, "\x1b[?1049") || !strings.HasPrefix(got, "\x1b[H\x1b[2J") || !strings.HasSuffix(got, "\x1b[H\x1b[2J") {
		t.Errorf("the terminal got %q", got)
	}
	if copied.Len() != 0 {
		t.Errorf("the menu's copy got the review: %q", copied.String())
	}
}
