package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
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

// A plan nobody gave a schedule mode advances schedules, and so does its
// repeat once the form chooses who grants access. A plan that was made
// read-only, or before plans recorded a mode, repeats read-only.
func TestSchedulesAdvanceByDefault(t *testing.T) {
	withoutSettingsAround(t)
	t.Setenv(envPrefix+"_SCHEDULES", "")
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	first := repeated(t, s)
	if s.env.Config.Schedules != "auto" || first.OptionsNote != "" {
		t.Fatalf("a preview does not repeat as the default: %+v %s", s.env.Config, first.OptionsNote)
	}
	for _, blank := range []string{"--schedules=", "--schedules=review"} {
		if r := s.run("plan", "--jsm-plan", "premium", "--user-provisioning", "non-scim", blank); r.code != ExitOK {
			t.Fatal(r.stderr)
		}
		want := strings.TrimPrefix(blank, "--schedules=")
		if held := repeated(t, s); s.env.Config.Schedules != want || strings.Contains(held.OptionsNote, "stage eligible") {
			t.Fatalf("%s repeated as %q: %s", blank, s.env.Config.Schedules, held.OptionsNote)
		}
	}
	saved, err := LoadConfigFile(s.env.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	saved.Schedules = "review"
	if err := SaveConfig(s.env.Workspace, saved); err != nil {
		t.Fatal(err)
	}
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || s.env.Config.Schedules != "review" {
		t.Fatalf("config.yaml ignored: %+v %s", s.env.Config, r.stderr)
	}
	for _, tc := range []struct {
		name string
		made *engine.PlanSettings
		want *engine.ScheduleChoices
	}{
		{"no settings recorded", nil, &engine.ScheduleChoices{Mode: "review"}},
		{"no mode recorded", &engine.PlanSettings{UserProvisioning: "scim"}, &engine.ScheduleChoices{Mode: "review"}},
		{"blank mode", &engine.PlanSettings{Schedules: &engine.ScheduleChoices{Owners: "S1=T1"}}, &engine.ScheduleChoices{Owners: "S1=T1"}},
		{"contact plan", &engine.PlanSettings{Kind: tui.KindContacts}, nil},
	} {
		session := reviewSession{env: &Env{Config: Config{Schedules: "auto"}}, v: &engine.PlanVersion{MadeWith: tc.made}}
		if got := session.scheduleChoices(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s repeats as %+v", tc.name, got)
		}
	}
}

// A blank mode in config.yaml reads like a missing one, which is auto and
// stages schedules. So the file must say which it means, while the blank
// flag, which a repeated old plan passes, stays a preview.
func TestABlankScheduleModeInTheFileIsRefused(t *testing.T) {
	withoutSettingsAround(t)
	t.Setenv(envPrefix+"_SCHEDULES", "")
	s := loggedIn(t, &teamStep{})
	ws, err := store.OpenWorkspace(s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(ws.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	plan := func(line string, args ...string) result {
		t.Helper()
		if err := os.WriteFile(ws.ConfigPath(), append(slices.Clone(saved), "user_provisioning: scim\n"+line...), 0o600); err != nil {
			t.Fatal(err)
		}
		return s.run(append([]string{"plan", "--jsm-plan", "premium"}, args...)...)
	}
	for _, tc := range []struct{ line, want string }{
		{"", "auto"},
		{"schedules: review\n", "review"},
		{"schedules: auto\n", "auto"},
	} {
		if r := plan(tc.line); r.code != ExitOK || s.env.Config.Schedules != tc.want {
			t.Fatalf("%q in the file: exit %d, mode %q\n%s", tc.line, r.code, s.env.Config.Schedules, r.stderr)
		}
	}
	for _, blank := range []string{"schedules: \"\"\n", "schedules:\n", "schedules: ''\n"} {
		if r := plan(blank); r.code == ExitOK || !strings.Contains(r.stderr, "schedules is blank") || !strings.Contains(r.stderr, "schedules: review") {
			t.Fatalf("%q in the file: exit %d, %s", blank, r.code, r.stderr)
		}
	}
	if r := plan("", "--schedules="); r.code != ExitOK || s.env.Config.Schedules != "" {
		t.Fatalf("the blank flag: exit %d, mode %q\n%s", r.code, s.env.Config.Schedules, r.stderr)
	}
}

// stagedSchedule plans the comparison of one staged schedule, as the
// schedules step does in a plan of automatic progression.
type stagedSchedule struct{ engine.Step }

func (stagedSchedule) Name() string                                              { return "schedules" }
func (stagedSchedule) Read(context.Context, review.Side, *discover.Writer) error { return nil }
func (stagedSchedule) Plan(context.Context, engine.PlanInput) (engine.Planned, error) {
	return engine.Planned{Items: []review.Item{{
		Key: "schedules/S1/verify", Action: review.Verify, Summary: "Compare the staged base and final timelines with PagerDuty for Support",
		Details:   []string{"Destination: JSM schedule J1."},
		PagerDuty: &review.Ref{Type: "schedule_timeline", ID: "S1/verify"}, JSM: &review.Ref{Type: "staged_schedule", ID: "J1"},
		Payload: json.RawMessage(`{"Name":"Support"}`),
	}}}, nil
}

// The choice to enable a schedule is made in the review of a plan that
// verifies it, reaches the next plan as its flag, and is in no later one.
func TestEnableChoiceHoldsForOnePlan(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	s.steps = append(s.steps, stagedSchedule{})
	if r := s.run("plan", "--jsm-plan", "premium", "--user-provisioning", "non-scim", "--schedules", "auto"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	s.terminal = true
	var shown []tui.PlanReview
	choose := func(enable string) result {
		shown = nil
		s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
			shown = append(shown, r)
			if len(shown) == 1 {
				r.Options.Enable = enable
				return tui.PlanOutcome{Next: tui.NextPlan, Plan: r.Options}, nil
			}
			return tui.PlanOutcome{}, nil
		}
		return s.run("--jsm-plan", "premium", "review")
	}
	if r := choose("S9"); r.code == ExitOK || !strings.Contains(r.stderr, "offers no staged schedule") {
		t.Fatalf("a schedule the form did not offer: exit %d, %s", r.code, r.stderr)
	}
	if r := choose("S1"); r.code != ExitOK || len(shown) != 2 || s.env.Command != "plan" || s.env.Config.ActivateSchedules != "S1" {
		t.Fatalf("chosen: exit %d, %d reviews, %+v\n%s", r.code, len(shown), s.env.Config, r.stderr)
	}
	want := []tui.ScheduleEnable{{ID: "S1", Name: "Support", Details: []string{"Destination: JSM schedule J1."}}}
	for i, r := range shown {
		if !reflect.DeepEqual(r.Enables, want) || r.Options.Enable != "" {
			t.Fatalf("review %d starts from %+v, %q", i, r.Enables, r.Options.Enable)
		}
	}
	// The plan repeated from here was not asked to enable anything.
	if r := choose(""); r.code != ExitOK || s.env.Config.ActivateSchedules != "" {
		t.Fatalf("the choice was carried into the next plan: %+v\n%s", s.env.Config, r.stderr)
	}
	// A flag of plan is carried into the commands that follow it, so the
	// plan made from an untouched form must be told that nothing is chosen.
	shown = nil
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		shown = append(shown, r)
		if len(shown) == 1 {
			return tui.PlanOutcome{Next: tui.NextPlan, Plan: r.Options}, nil
		}
		return tui.PlanOutcome{}, nil
	}
	if r := s.run("plan", "--jsm-plan", "premium", "--user-provisioning", "non-scim", "--schedules", "auto", "--activate-schedules", "S1"); r.code != ExitOK || len(shown) != 2 || s.env.Config.ActivateSchedules != "" {
		t.Fatalf("the flag of one plan reached the plan repeated from its review: %d reviews, %+v\n%s", len(shown), s.env.Config, r.stderr)
	}
	// The same holds for a choice made in the form: the plan it starts
	// carries the flag, and its own review repeats without it.
	if r := choose("S1"); r.code != ExitOK || s.env.Config.ActivateSchedules != "S1" {
		t.Fatalf("chosen again: %+v\n%s", s.env.Config, r.stderr)
	}
	shown = nil
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		shown = append(shown, r)
		switch len(shown) {
		case 1:
			r.Options.Enable = "S1"
			return tui.PlanOutcome{Next: tui.NextPlan, Plan: r.Options}, nil
		case 2:
			return tui.PlanOutcome{Next: tui.NextPlan, Plan: r.Options}, nil
		}
		return tui.PlanOutcome{}, nil
	}
	if r := s.run("--jsm-plan", "premium", "review"); r.code != ExitOK || len(shown) != 3 || s.env.Config.ActivateSchedules != "" {
		t.Fatalf("a choice made in the form reached the plan after the next: %d reviews, %+v\n%s", len(shown), s.env.Config, r.stderr)
	}
	// Outside a plan's own flags the setting would outlive the review.
	t.Setenv(envPrefix+"_ACTIVATE_SCHEDULES", "S1")
	if r := s.run("plan", "--jsm-plan", "premium", "--schedules", "auto"); r.code == ExitOK || !strings.Contains(r.stderr, "consent to one plan") {
		t.Fatalf("from the environment: exit %d, %s", r.code, r.stderr)
	}
	// A plan of another mode takes no choice per schedule, so its review offers none.
	t.Setenv(envPrefix+"_ACTIVATE_SCHEDULES", "")
	if r := s.run("plan", "--jsm-plan", "premium", "--schedules", "verify"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	if choose(""); len(shown) == 0 || shown[0].Enables != nil {
		t.Fatalf("a verify plan offers %+v", shown)
	}
}

// A form that asks for a plan of another kind with a schedule chosen is
// refused before anything is saved: plan would refuse it too, but only
// after the form's other settings were written for a plan never made.
func TestARefusedEnableChoiceSavesNothing(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	s.steps = append(s.steps, stagedSchedule{})
	if r := s.run("plan", "--jsm-plan", "premium", "--user-provisioning", "scim", "--schedules", "auto"); r.code != ExitOK {
		t.Fatal(r.stderr)
	}
	ws, err := store.OpenWorkspace(s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(ws.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	s.terminal = true
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		r.Options.Provisioning, r.Options.Kind, r.Options.Enable = "non-scim", tui.KindContacts, "S1"
		return tui.PlanOutcome{Next: tui.NextPlan, Plan: r.Options}, nil
	}
	r := s.run("--jsm-plan", "premium", "review")
	if r.code == ExitOK || !strings.Contains(r.stderr, "plan of the migration") {
		t.Fatalf("a schedule chosen for a contacts plan: exit %d, %s", r.code, r.stderr)
	}
	if after, err := os.ReadFile(ws.ConfigPath()); err != nil || string(after) != string(before) {
		t.Fatalf("the refused form was saved: %v\n%s\nwas\n%s", err, after, before)
	}
}

// The choice is a flag of plan alone. Given to the menu or to a review it
// would go with every plan they start, the second as well as the first.
func TestOnlyPlanTakesTheEnableChoice(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	s.steps = append(s.steps, stagedSchedule{})
	s.terminal = true
	for _, args := range [][]string{
		{"--activate-schedules", "S1"},
		{"review", "--activate-schedules", "S1"},
		{"apply", "--activate-schedules", "S1"},
	} {
		if r := s.run(args...); r.code == ExitOK || !strings.Contains(r.stderr, "unknown flag: --activate-schedules") {
			t.Fatalf("%v: exit %d, %s", args, r.code, r.stderr)
		}
	}
	// A plan without a schedules step would take the choice and say nothing.
	for _, kind := range []string{"--contacts", "--notification-rules", "--activate-notification-rules"} {
		if r := s.run("plan", "--jsm-plan", "premium", kind, "--activate-schedules", "S1"); r.code == ExitOK || !strings.Contains(r.stderr, "plan without "+kind+" to enable schedules") {
			t.Fatalf("plan %s: exit %d, %s", kind, r.code, r.stderr)
		}
	}
}

// The activate mode enables every schedule that matches, so a list beside
// it is refused wherever the mode comes from: honoured, it would enable
// schedules the operator did not name.
func TestEnableChoiceIsRefusedWithBulkActivation(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	s.steps = append(s.steps, stagedSchedule{})
	refused := func(from string, args ...string) {
		t.Helper()
		args = append([]string{"plan", "--jsm-plan", "premium", "--user-provisioning", "non-scim", "--activate-schedules", "S1"}, args...)
		if r := s.run(args...); r.code == ExitOK || !strings.Contains(r.stderr, "enables every matching schedule") {
			t.Fatalf("activate from %s: exit %d, %s", from, r.code, r.stderr)
		}
	}
	refused("the flag", "--schedules", "activate")
	t.Setenv(envPrefix+"_SCHEDULES", "activate")
	refused("the environment")
	t.Setenv(envPrefix+"_SCHEDULES", "")
	ws, err := store.OpenWorkspace(s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(ws.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ws.ConfigPath(), append(saved, "schedules: activate\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("config.yaml")
	// A script that passes the IDs it found passes an empty list when it
	// found none. That is not a request to enable every schedule.
	if r := s.run("plan", "--jsm-plan", "premium", "--user-provisioning", "non-scim", "--activate-schedules="); r.code == ExitOK || !strings.Contains(r.stderr, "enables every matching schedule") {
		t.Fatalf("an empty list beside activate: exit %d, %s", r.code, r.stderr)
	}
	// Without the flag the bulk plan is what was asked for, and it repeats
	// from its review as such.
	if r := s.run("plan", "--jsm-plan", "premium", "--user-provisioning", "non-scim"); r.code != ExitOK || s.env.Config.Schedules != "activate" {
		t.Fatalf("a bulk plan: exit %d, %+v\n%s", r.code, s.env.Config, r.stderr)
	}
	s.terminal = true
	if repeated(t, s); s.env.Command != "plan" || s.env.Config.Schedules != "activate" || s.env.Config.ActivateSchedules != "" {
		t.Fatalf("a bulk plan repeated from its review: %+v", s.env.Config)
	}
	s.terminal = false
	// The mode that takes the choice still does, over the saved one.
	if r := s.run("plan", "--jsm-plan", "premium", "--user-provisioning", "non-scim", "--schedules", "auto", "--activate-schedules", "S1"); r.code != ExitOK || s.env.Config.ActivateSchedules != "S1" {
		t.Fatalf("auto over a saved activate: exit %d, %+v\n%s", r.code, s.env.Config, r.stderr)
	}
}
