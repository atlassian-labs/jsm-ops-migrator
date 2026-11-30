package cli

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

func check(title string, s preflight.Status, detail string) preflight.Check {
	return preflight.Check{Title: title, Status: s, Detail: detail}
}

// A detail several checks share is printed once, under the table.
func TestWriteChecksSaysASharedReasonOnce(t *testing.T) {
	var b strings.Builder
	err := writeChecks(&b, &Env{}, "Login checks", []preflight.Check{
		check("PagerDuty API key", preflight.NotChecked, "the API clients are not built yet"),
		check("Site", preflight.OK, "acme.atlassian.net, cloudId cloud-1"),
		check("Org API key", preflight.NotChecked, "the API clients are not built yet"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "Login checks\n" +
		"  PagerDuty API key  not checked\n" +
		"  Site               ok           acme.atlassian.net, cloudId cloud-1\n" +
		"  Org API key        not checked\n" +
		"  PagerDuty API key and Org API key: the API clients are not built yet.\n"
	if got := b.String(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// On a screen each check has a mark before its title, and its status is
// still there in words: the mark and its color only repeat it.
func TestWriteChecksOnAScreenMarksEachCheck(t *testing.T) {
	checks := []preflight.Check{
		check("Site", preflight.OK, "acme.atlassian.net, cloudId cloud-1"),
		check("Org admin", preflight.Warning, "make sure it is"),
		check("Org API key", preflight.Failed, "the key was rejected"),
		check("JSM plan", preflight.Missing, "not stated"),
		check("Clock", preflight.NotChecked, "needs the site"),
	}
	want := "Login checks\n" +
		"  ✓ Site         ok           acme.atlassian.net, cloudId cloud-1\n" +
		"  ! Org admin    warning      make sure it is\n" +
		"  ✗ Org API key  failed       the key was rejected\n" +
		"  ? JSM plan     missing      not stated\n" +
		"  - Clock        not checked  needs the site\n"
	for _, color := range []bool{false, true} {
		var b strings.Builder
		env := &Env{screen: tui.NewScreen(io.Discard, tui.NewTheme(true, color))}
		if err := writeChecks(&b, env, "Login checks", checks); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(b.String(), "\x1b["); got != color {
			t.Errorf("color %v: color sequences %v in %q", color, got, b.String())
		}
		if got := strings.Join(tui.LastLines(b.String(), 10), "\n") + "\n"; got != want {
			t.Errorf("color %v: got\n%s\nwant\n%s", color, got, want)
		}
	}
}

// The messages of a plan or a run keep their words on a screen, where a
// long text wraps under itself instead of at the terminal's edge.
func TestWriteMessagesOnAScreenKeepsTheWords(t *testing.T) {
	msgs := []messages.Message{
		{Class: messages.Information, Code: "not_in_plan", Text: "Nothing to read."},
		{Class: messages.Blocker, Item: "teams/T1", Code: "read", Text: "The read is incomplete."},
	}
	var plain, rich strings.Builder
	if err := writeMessages(&plain, &Env{}, msgs); err != nil {
		t.Fatal(err)
	}
	if err := writeMessages(&rich, &Env{screen: tui.NewScreen(io.Discard, tui.NewTheme(true, true))}, msgs); err != nil {
		t.Fatal(err)
	}
	if want := "  blocker      teams/T1/read  The read is incomplete.\n  information  not_in_plan    Nothing to read.\n"; plain.String() != want {
		t.Errorf("plain: %q", plain.String())
	}
	if got := strings.Join(tui.LastLines(rich.String(), 10), "\n") + "\n"; got != plain.String() || !strings.Contains(rich.String(), "\x1b[") {
		t.Errorf("on a screen: %q", rich.String())
	}
}

func TestChecksSummary(t *testing.T) {
	cases := []struct {
		name   string
		checks []preflight.Check
		want   []string
	}{
		{"all passed", []preflight.Check{
			check("Site", preflight.OK, "acme"),
			check("Org admin", preflight.Warning, "make sure it is"),
		}, []string{"All checks passed", "Warning: Org admin (make sure it is)"}},
		{"problems first, a shared reason once", []preflight.Check{
			check("PagerDuty API key", preflight.Failed, "PagerDuty rejected the key"),
			check("Site", preflight.NotChecked, "the API clients are not built yet"),
			check("JSM plan", preflight.Missing, "not stated"),
			check("Org API key", preflight.NotChecked, "the API clients are not built yet"),
			check("Clock", preflight.Missing, "needs the site"),
		}, []string{
			"Failed: PagerDuty API key (PagerDuty rejected the key)",
			"Not checked: Site and Org API key (the API clients are not built yet)",
			"Missing: JSM plan and Clock",
		}},
	}
	for _, c := range cases {
		if got := checksSummary(c.checks); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got  %q\n want %q", c.name, got, c.want)
		}
	}
}

func TestLoginSummary(t *testing.T) {
	checks := []preflight.Check{check("PagerDuty API key", preflight.OK, "works")}
	got := loginSummary(loginResult{Checks: checks, storedNow: []credentials.Kind{credentials.PagerDutyKey, credentials.OrgAPIKey}, savedSite: true})
	if want := []string{"All checks passed", "Stored the PagerDuty API key and org API key; saved the site"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := loginSummary(loginResult{Checks: checks}); got[len(got)-1] != "Nothing new was stored or saved" {
		t.Errorf("got %q", got)
	}
}

func TestJoinWords(t *testing.T) {
	for in, want := range map[string]string{"": "", "a": "a", "a,b": "a and b", "a,b,c": "a, b and c"} {
		var items []string
		if in != "" {
			items = strings.Split(in, ",")
		}
		if got := joinWords(items); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
