package cli

import (
	"strings"
	"testing"
)

func TestRepeatScheduleChoices(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--schedules", "stage", "--schedule-owners", "S1=T1", "--widen-schedule-windows", "S1"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	first := repeated(t, s)
	if s.env.Config.WidenScheduleWindows != "S1" || s.env.Config.Schedules != "stage" || s.env.Config.ScheduleOwners != "S1=T1" || !strings.Contains(first.OptionsNote, "stage eligible") {
		t.Fatalf("repeat: %+v %s", s.env.Config, first.OptionsNote)
	}
	repeated(t, s, "--schedules", "review", "--schedule-owners=", "--widen-schedule-windows=")
	if s.env.Config.WidenScheduleWindows != "" || s.env.Config.Schedules != "review" || s.env.Config.ScheduleOwners != "" {
		t.Fatalf("review flag ignored: %+v", s.env.Config)
	}
}

// A plan records the mode it ran, so automatic progression that could
// stage nothing repeats as the review it was.
func TestAutoScheduleModeIsRecordedAsItRan(t *testing.T) {
	for _, tc := range []struct{ mode, provisioning, want string }{
		{"auto", "", "review"}, {"auto", "non-scim", "auto"}, {"auto", "scim", "auto"},
		{"", "scim", ""}, {"", "", ""}, {"stage", "", "stage"}, {"review", "scim", "review"},
	} {
		if got := (Config{Schedules: tc.mode, UserProvisioning: tc.provisioning}).ScheduleMode(); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--user-provisioning", "non-scim", "--schedules", "auto"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	first := repeated(t, s)
	if s.env.Config.Schedules != "auto" || !strings.Contains(first.OptionsNote, "It enables none") {
		t.Fatalf("repeat: %+v %s", s.env.Config, first.OptionsNote)
	}
	repeated(t, s, "--user-provisioning=", "--schedules", "auto")
	held := repeated(t, s)
	if s.env.Config.Schedules != "review" || strings.Contains(held.OptionsNote, "stage eligible") {
		t.Fatalf("a preview repeated as a staging plan: %+v %s", s.env.Config, held.OptionsNote)
	}
}
