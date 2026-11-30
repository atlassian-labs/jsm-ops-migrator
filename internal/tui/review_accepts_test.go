package tui

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// provisioned is a plan whose first users get access once their proposal
// is accepted, every third of them an account that is granted it and the
// others a login that is invited, followed by users with an account to
// map. None of them needs review, and all start on accept.
func provisioned(sent, mapped int) Review {
	r := Review{Title: "Review user mappings: plan v1", Saving: "Saving records these decisions in this workspace only."}
	for i := range sent + mapped {
		u := ReviewUser{
			Email: fmt.Sprintf("user-%02d@example.com", i+1), Source: fmt.Sprintf("PagerDuty user P%02d, role user", i+1),
			Proposed: "map_existing", Reason: "Active exact match with JSM access on the target site.",
			Account: fmt.Sprintf("account-%02d", i+1), AccountID: fmt.Sprintf("id-%02d", i+1), Access: "yes", Acceptable: true,
		}
		switch {
		case i >= sent:
		case i%3 == 0:
			u.Proposed, u.Reason, u.Access, u.Authorizes = "propose_access", "If approved, invite this login by email for JSM access.", "no", "access grant"
		default:
			u.Proposed, u.Reason, u.Authorizes = "propose_invite", "If approved, invite this login by email for JSM access.", "invitation"
			u.Account, u.AccountID, u.Access = "", "", ""
		}
		r.Users = append(r.Users, u)
	}
	return r
}

// An invitation starts on accept, needs no review and can be far down the
// list, so the preview is where it has to be seen: named ahead of the
// mappings, and counted beside the key that saves.
func TestThePreviewNamesTheInvitationAnAcceptAuthorizes(t *testing.T) {
	// 24 users to map, and after them one to invite.
	r := provisioned(0, 24)
	r.Users = append(r.Users, ReviewUser{
		Email: "newcomer@example.com", Source: "PagerDuty user P25, role user", Proposed: "propose_invite",
		Reason: "If approved, invite this login by email for JSM access.", Acceptable: true, Authorizes: "invitation",
	})
	m := sized(r, 80, 24)
	if got := said(m, 24); got != "accept" {
		t.Fatalf("the invitation starts on %q", got)
	}
	if got := reviewScreen(m); strings.Contains(got, "newcomer@") {
		t.Fatalf("the invitation must be past the first page for this test:\n%s", got)
	}

	p, _ := reviewing(t, m, "p")
	want := strings.Join([]string{
		"Review user mappings: plan v1 › preview",
		"───────────────────────────────────────",
		"Saving records these decisions in this workspace only.",
		"",
		"  accept  25  (25 as proposed)",
		"  defer   0",
		"  skip    0",
		"",
		"Accepted invitations:",
		"  newcomer@example.com  invitation",
		"",
		"To save:",
		"  user-01@example.com   accept account-01",
		"  user-02@example.com   accept account-02",
		"  user-03@example.com   accept account-03",
		"  user-04@example.com   accept account-04",
		"  user-05@example.com   accept account-05",
		"  user-06@example.com   accept account-06",
		"  user-07@example.com   accept account-07",
		"  and 18 more",
		"",
		"Saving accepts 1 invitation.",
		"enter save • i show them in the list • esc back to the list",
	}, "\n")
	if got := reviewScreen(p); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if saved, ended := reviewing(t, p, "⏎"); !ended || !saved.saved || saved.final()[24] != (ReviewChoice{Decision: Accept}) {
		t.Errorf("saved as previewed: ended %v, saved %v, %+v", ended, saved.saved, saved.final()[24])
	}

	// The filter for who needs review does not show the invitation. The
	// next one shows nothing else, and i goes there from the preview.
	f, _ := reviewing(t, m, "f")
	if got := reviewScreen(f); !strings.Contains(got, "Showing only the users who need review\n") || !strings.Contains(got, "  No user needs review.\n") {
		t.Errorf("after f:\n%s", got)
	}
	for _, from := range []reviewModel{f, p} {
		key := "f"
		if from.mode == previewMode {
			key = "i"
		}
		l, _ := reviewing(t, from, key)
		got := reviewScreen(l)
		if l.mode != listMode || !slices.Equal(l.shown, []int{24}) || !strings.Contains(got, "Showing only invitations\n") ||
			!strings.Contains(got, "> newcomer@example.com  propose_invite  ‹ accept ›\n") || strings.Contains(got, "user-01@") {
			t.Errorf("after %s: mode %d, shown %v:\n%s", key, l.mode, l.shown, got)
		}
		if all, _ := reviewing(t, l, "f"); len(all.shown) != 25 || !strings.Contains(reviewScreen(all), "Showing all users, 0 need review") {
			t.Errorf("after %s and f: %d users shown", key, len(all.shown))
		}
		// Deferred there, the invitation stays in its list, and the preview
		// has nothing left to say of it. i has nowhere to go then.
		l, _ = reviewing(t, l, "→")
		if !slices.Equal(l.shown, []int{24}) || said(l, 24) != "defer" {
			t.Errorf("after %s and →: shown %v, %s", key, l.shown, said(l, 24))
		}
		l, _ = reviewing(t, l, "p")
		got = reviewScreen(l)
		if strings.Contains(got, "invitation") || !strings.HasSuffix(got, "\n\nenter save • esc back to the list") {
			t.Errorf("the preview without the invitation:\n%s", got)
		}
		if still, _ := reviewing(t, l, "i"); still.mode != previewMode {
			t.Errorf("i with nothing to show: mode %d", still.mode)
		}
	}

	// A plan without such a proposal has two filters, as before.
	plain, _ := reviewing(t, newReviewModel(NewTheme(true, false), sevenUsers()), "ff")
	if got := reviewScreen(plain); len(plain.shown) != 7 || !strings.Contains(got, "Showing all users, 3 need review\n") {
		t.Errorf("f twice without an invitation: %d users shown:\n%s", len(plain.shown), got)
	}
}

// Invitations and access grants are counted apart. Where there are more of
// them than the preview has room for, the count is whole all the same, on
// a terminal of any height, and the list shows every one.
func TestThePreviewCountsWhatItHasNoRoomToName(t *testing.T) {
	const keys = "enter save • i show them in the list • esc back to the list"
	m := sized(provisioned(15, 10), 80, 24)
	p, _ := reviewing(t, m, "p")
	got := reviewScreen(p)
	for _, s := range []string{
		"  accept  25  (25 as proposed)\n  defer   0\n  skip    0\n\nAccepted access grants and invitations:\n" +
			"  user-01@example.com  access grant to account-01\n  user-02@example.com  invitation\n",
		"  user-07@example.com  access grant to account-07\n  and 8 more\n\nTo save:\n  and 25 more\n\n",
	} {
		if !strings.Contains(got, s) {
			t.Errorf("the preview misses %q:\n%s", s, got)
		}
	}
	if !strings.HasSuffix(got, "\nSaving accepts 5 access grants and 10 invitations.\n"+keys) {
		t.Errorf("the preview does not end on the count and the keys:\n%s", got)
	}

	// The list of them has every one, a page at a time, in the plan's
	// order.
	l, _ := reviewing(t, p, "i")
	if got := reviewScreen(l); len(l.shown) != 15 || l.cursor != 0 ||
		!strings.Contains(got, "Showing only access grants and invitations • page 1 of 2 (n next, b back)\n") {
		t.Errorf("after i: %d users shown, cursor %d:\n%s", len(l.shown), l.cursor, got)
	}
	// The kinds keep their order when the first of one is not accepted.
	l, _ = reviewing(t, l, "→p")
	if got := reviewScreen(l); !strings.Contains(got, "\nAccepted access grants and invitations:\n  user-02@example.com  invitation\n") ||
		!strings.HasSuffix(got, "\nSaving accepts 4 access grants and 10 invitations.\n"+keys) {
		t.Errorf("after one is deferred:\n%s", got)
	}

	for _, height := range []int{16, 12, 10, 8, 6, 4, 3} {
		p, _ := reviewing(t, sized(provisioned(15, 10), 80, height), "p")
		got := reviewScreen(p)
		if !strings.HasSuffix(got, "Saving accepts 5 access grants and 10 invitations.\n"+keys) {
			t.Errorf("80x%d: the count or the keys are not the last lines:\n%s", height, got)
		}
		if n := len(strings.Split(got, "\n")); n > height-1 {
			t.Errorf("80x%d: %d lines", height, n)
		}
	}
	// A narrow terminal wraps the count: none of it is cut.
	p, _ = reviewing(t, sized(provisioned(15, 10), 40, 14), "p")
	if got := reviewScreen(p); !strings.Contains(got, "\nSaving accepts 5 access grants and 10\ninvitations.\nenter save") {
		t.Errorf("40x14:\n%s", got)
	}
}

// In accessible mode the users an accept authorizes something for are not
// gone through unless the admin asks for all, so the preview counts and
// names them before it asks whether to save.
func TestTheAccessiblePreviewNamesWhatTheAcceptsAuthorize(t *testing.T) {
	t.Setenv("ACCESSIBLE", "1")
	var out bytes.Buffer
	// None to go through, then save.
	choices, saved, err := ReviewMappings(context.Background(), strings.NewReader("2\n1\n"), &out, false, provisioned(3, 2))
	if err != nil || !saved || len(choices) != 5 || choices[1] != (ReviewChoice{Decision: Accept}) {
		t.Fatalf("choices %v, saved %v, err %v\n%s", choices, saved, err, out.String())
	}
	want := "  accept  5  (5 as proposed)\n  defer   0\n  skip    0\n" +
		"Saving accepts 1 access grant and 2 invitations:\n" +
		"  user-01@example.com  access grant to account-01\n  user-02@example.com  invitation\n  user-03@example.com  invitation\n" +
		"To save:\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("output misses %q:\n%s", want, out.String())
	}
	// A plan that proposes none says nothing of them.
	out.Reset()
	if _, _, err := ReviewMappings(context.Background(), strings.NewReader("2\n1\n"), &out, false, provisioned(0, 2)); err != nil ||
		strings.Contains(out.String(), "Saving accepts") {
		t.Errorf("err %v:\n%s", err, out.String())
	}
}
