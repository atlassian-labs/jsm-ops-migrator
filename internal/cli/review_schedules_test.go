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
