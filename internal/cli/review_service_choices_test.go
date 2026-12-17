package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// repeating stands in for the operator of s: the first review is left for
// a new plan with the form as it stands, and every later one is just left.
// The returned list fills with what each review was opened with.
func repeating(s *loginSetup) *[]tui.PlanReview {
	shown := &[]tui.PlanReview{}
	s.reviewPlan = func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, r tui.PlanReview) (tui.PlanOutcome, error) {
		*shown = append(*shown, r)
		if len(*shown) == 1 {
			return tui.PlanOutcome{Next: tui.NextPlan, Plan: r.Options}, nil
		}
		return tui.PlanOutcome{}, nil
	}
	return shown
}

// repeated runs review with args in a terminal, has the plan it shows
// planned again with the form as it stands, and returns what the first
// review was opened with. The steps of the plan that followed are the last
// that s built, so s.env holds the settings they were built with.
func repeated(t *testing.T, s *loginSetup, args ...string) tui.PlanReview {
	t.Helper()
	s.terminal = true
	shown := repeating(s)
	r := s.run(append([]string{"--jsm-plan", "premium", "review"}, args...)...)
	if r.code != ExitOK || len(*shown) != 2 || s.env.Command != "plan" {
		t.Fatalf("review %v, plan again: exit %d, %d reviews opened, the last steps were built for %s, %s\n%s",
			args, r.code, len(*shown), s.env.Command, r.stderr, r.stdout)
	}
	return (*shown)[0]
}

// withoutSettingsAround keeps what the shell go test runs in sets out of
// a test: a choice in the environment is one of every plan the test makes,
// and of none it expects, and one of the two settings the form holds adds
// a note of its own to the form's, which these tests read whole.
func withoutSettingsAround(t *testing.T) {
	t.Helper()
	for _, key := range []string{"service_owners", "exclude_services", "defer_services", "create_services", "user_provisioning", "include_stakeholders"} {
		t.Setenv(envPrefix+"_"+strings.ToUpper(key), "")
	}
}

// choicesOf are the four choices about services of c, as a record of a
// plan holds them.
func choicesOf(c Config) engine.ServiceChoices {
	return engine.ServiceChoices{Owners: c.ServiceOwners, Exclude: c.ExcludeServices, Defer: c.DeferServices, Create: c.CreateServices}
}

// inConfig changes what config.yaml of s holds.
func inConfig(t *testing.T, s *loginSetup, change func(*Config)) {
	t.Helper()
	cfg := s.config()
	change(&cfg)
	ws, err := store.OpenWorkspace(s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(ws, cfg); err != nil {
		t.Fatal(err)
	}
}

// A service the operator excluded with a flag stays excluded in the plan
// that repeats that plan from its review. The form has no field for the
// choice, so it names it, and neither an untouched form nor a changed one
// drops it.
func TestAPlanRepeatedFromItsReviewKeepsTheExclusion(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--exclude-services", "PSVC1"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	if got := s.env.Config.ExcludeServices; got != "PSVC1" {
		t.Fatalf("the plan was made with exclude_services %q", got)
	}
	// Reviewed later, without the flag, and repeated with the form as it
	// stands.
	first := repeated(t, s)
	if got, want := choicesOf(s.env.Config), (engine.ServiceChoices{Exclude: "PSVC1"}); got != want {
		t.Errorf("the steps of the repeated plan were built with %+v, want %+v", got, want)
	}
	if first.ServiceChoices != "--exclude-services=PSVC1" || first.OptionsNote != "" {
		t.Errorf("the form named the choices %q, with the note %q", first.ServiceChoices, first.OptionsNote)
	}
	// The plan that repeated it recorded the choice in its turn, and a form
	// that is changed carries it too.
	shown := leavingForAPlan(s, tui.PlanOptions{Only: "jsm"})
	r := s.run("--jsm-plan", "premium", "review")
	if r.code != ExitOK || len(*shown) != 2 || s.env.Command != "plan" || !strings.Contains(r.stdout, "Using the PagerDuty read of ") {
		t.Fatalf("review, plan again with JSM alone: exit %d, %d reviews opened, %s\n%s", r.code, len(*shown), r.stderr, r.stdout)
	}
	if got, want := choicesOf(s.env.Config), (engine.ServiceChoices{Exclude: "PSVC1"}); got != want || (*shown)[0].ServiceChoices != "--exclude-services=PSVC1" {
		t.Errorf("the steps of the plan from a changed form were built with %+v, want %+v, and the form named %q", got, want, (*shown)[0].ServiceChoices)
	}
	// None of it is the workspace's: config.yaml took no choice, and a plan
	// typed later has none.
	if cfg := s.config(); choicesOf(cfg) != (engine.ServiceChoices{}) {
		t.Errorf("config.yaml took the choices of a plan: %+v", cfg)
	}
	s.terminal = false
	if r = s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK || choicesOf(s.env.Config) != (engine.ServiceChoices{}) {
		t.Errorf("a plan typed later: exit %d, built with %+v", r.code, choicesOf(s.env.Config))
	}
}

// Each of the four choices reaches the plan that repeats the one it was
// given to, to the letter: how an entry reads is the services step's to
// say, so one that was put in another form on the way could be another
// choice there. The form names it by its flag, with its entries.
func TestEachServiceChoiceReachesTheRepeatedPlan(t *testing.T) {
	withoutSettingsAround(t)
	for _, c := range []struct {
		flag, value, named string
		want               engine.ServiceChoices
	}{
		{"--service-owners", "PSVC5=PT2, PSVC6 =  PT1", "PSVC5=PT2,PSVC6 = PT1", engine.ServiceChoices{Owners: "PSVC5=PT2, PSVC6 =  PT1"}},
		{"--exclude-services", "PSVC1", "PSVC1", engine.ServiceChoices{Exclude: "PSVC1"}},
		{"--defer-services", " PSVC7 ,,PSVC8", "PSVC7,PSVC8", engine.ServiceChoices{Defer: " PSVC7 ,,PSVC8"}},
		{"--create-services", "PSVC4", "PSVC4", engine.ServiceChoices{Create: "PSVC4"}},
	} {
		t.Run(c.flag, func(t *testing.T) {
			s := loggedIn(t, &teamStep{})
			if r := s.run("plan", "--jsm-plan", "premium", c.flag, c.value); r.code != ExitOK {
				t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
			}
			first := repeated(t, s)
			if got := choicesOf(s.env.Config); got != c.want {
				t.Errorf("the steps of the repeated plan were built with %+v, want %+v", got, c.want)
			}
			if want := c.flag + "=" + c.named; first.ServiceChoices != want {
				t.Errorf("the form named the choices %q, want %q", first.ServiceChoices, want)
			}
		})
	}
}

// A choice given as a flag to review itself is what the operator says now:
// it replaces the recorded one in the plan made from the form, an empty one
// too, and the choices review was given no flag for are repeated.
func TestAFlagOfTheReviewWinsOverARecordedServiceChoice(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--exclude-services", "PSVC1", "--defer-services", "PSVC5", "--create-services", "PSVC4"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	first := repeated(t, s, "--exclude-services", "PSVC9", "--defer-services", "")
	if got, want := choicesOf(s.env.Config), (engine.ServiceChoices{Exclude: "PSVC9", Create: "PSVC4"}); got != want {
		t.Errorf("the steps of the repeated plan were built with %+v, want %+v", got, want)
	}
	if want := "--exclude-services=PSVC9 --create-services=PSVC4"; first.ServiceChoices != want {
		t.Errorf("the form named the choices %q, want %q", first.ServiceChoices, want)
	}
	// The new plan recorded what it was made with, the flag's value among
	// it: a review opened later, without a flag, repeats that.
	if later := reviewOf(t, s); later.ServiceChoices != "--exclude-services=PSVC9 --create-services=PSVC4" {
		t.Errorf("the review of the repeated plan named the choices %q", later.ServiceChoices)
	}
}

// recordedBeforeTheChoices rewrites what plan v1 of s records it was made
// with as the build before this one sealed it: the same settings, without
// the choices about services, schedules or escalations.
func recordedBeforeTheChoices(t *testing.T, s *loginSetup) {
	t.Helper()
	b := defaultBodies()
	b.plan = func(ctx context.Context, env *Env, _ PlanFlags) error {
		st, err := env.OpenStore(ctx, store.OpenExisting)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		v, err := env.newEngine(st).Version(ctx, 1)
		if err != nil {
			return err
		}
		before := *v.MadeWith
		before.Services = nil
		before.Schedules = nil
		before.Escalations = nil
		data, err := json.Marshal(before)
		if err != nil {
			return err
		}
		// What that build wrote, to the letter.
		if want := `{"user_provisioning":"","include_stakeholders":"","only":"","kind":""}`; string(data) != want {
			t.Errorf("the record without the choices is %s, want %s", data, want)
		}
		sealed, err := st.Cipher().Seal(store.FieldRef{Table: "plan_versions", Item: "v1", Column: "made_with"}, data)
		if err != nil {
			return err
		}
		_, err = st.DB().ExecContext(ctx, `UPDATE plan_versions SET made_with = ? WHERE version = 1`, sealed)
		return err
	}
	asATerminal(t)
	var errOut bytes.Buffer
	h := hooks{isTerminal: func(any) bool { return false }, menu: tui.Menu, accessible: func() bool { return false }, ask: s.ask, choose: s.choose}
	if code := executeWith(context.Background(), []string{"plan"}, strings.NewReader(""), io.Discard, &errOut, s.options(), b, h); code != ExitOK {
		t.Fatalf("rewriting the record of plan v1: exit %d, %s", code, errOut.String())
	}
}

// A version that recorded no choices about services has none to repeat:
// one made before plans recorded their settings, and one made by the build
// that recorded the settings without the choices. The plan asked for from
// its review takes them as any plan does, from config.yaml, the environment
// and the flags of the command that opened the review, and not from the
// flags of the plan on screen, which nothing kept.
func TestAVersionWithoutRecordedServiceChoicesLeavesThemToTheWorkspace(t *testing.T) {
	withoutSettingsAround(t)
	for name, older := range map[string]func(*testing.T, *loginSetup){
		"made before settings were recorded": func(t *testing.T, s *loginSetup) { inState(t, s, `UPDATE plan_versions SET made_with = NULL`) },
		"made before choices were recorded":  recordedBeforeTheChoices,
	} {
		t.Run(name, func(t *testing.T) {
			s := loggedIn(t, &teamStep{})
			if r := s.run("plan", "--jsm-plan", "premium", "--exclude-services", "PSVC1"); r.code != ExitOK {
				t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
			}
			older(t, s)
			inConfig(t, s, func(c *Config) { c.DeferServices = "PSVC7" })
			t.Setenv("JSM_OPS_MIGRATOR_SERVICE_OWNERS", "PSVC5=PT2")

			first := repeated(t, s, "--create-services", "PSVC4")
			if got, want := choicesOf(s.env.Config), (engine.ServiceChoices{Owners: "PSVC5=PT2", Defer: "PSVC7", Create: "PSVC4"}); got != want {
				t.Errorf("the steps of the repeated plan were built with %+v, want %+v", got, want)
			}
			if first.ServiceChoices != "" || strings.Contains(first.OptionsNote, "_services") || strings.Contains(first.OptionsNote, "service_owners") {
				t.Errorf("the form named the choices %q, with the note %q", first.ServiceChoices, first.OptionsNote)
			}
		})
	}
}

// A plan of the contacts has no step that reads the choices about services,
// so it keeps none: what it kept, and its form showed, would be a setting
// that nothing checked. A plan started from its review takes them as any
// plan does, the migration the form is turned to as well, and the form
// names none.
func TestAContactPlanKeepsNoServiceChoices(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	s.contacts = &teamStep{}
	if r := s.run("plan", "--contacts", "--jsm-plan", "premium", "--exclude-services", "PSVC1"); r.code != ExitOK {
		t.Fatalf("plan --contacts: exit %d, %s", r.code, r.stderr)
	}
	inConfig(t, s, func(c *Config) { c.DeferServices = "PSVC7" })

	// Reviewed later, and the form turned to the migration.
	s.terminal = true
	shown := leavingForAPlan(s, tui.PlanOptions{})
	r := s.run("--jsm-plan", "premium", "review")
	if r.code != ExitOK || len(*shown) != 2 || s.env.Command != "plan" {
		t.Fatalf("review, plan the migration: exit %d, %d reviews opened, the last steps were built for %s, %s", r.code, len(*shown), s.env.Command, r.stderr)
	}
	if first := (*shown)[0]; first.Options.Kind != tui.KindContacts || first.ServiceChoices != "" || first.OptionsNote != "" {
		t.Errorf("the form of the contact plan starts on %q and named the choices %q, with the note %q", first.Options.Kind, first.ServiceChoices, first.OptionsNote)
	}
	if got, want := choicesOf(s.env.Config), (engine.ServiceChoices{Defer: "PSVC7"}); got != want {
		t.Errorf("the steps of the migration plan were built with %+v, want %+v", got, want)
	}
	// That plan read them, and keeps them.
	if second := (*shown)[1]; second.Options.Kind != "" || second.ServiceChoices != "--defer-services=PSVC7" {
		t.Errorf("the form of the migration plan starts on %q and named the choices %q", second.Options.Kind, second.ServiceChoices)
	}
}

// Choices recorded as empty are repeated as empty, although config.yaml and
// the environment set some by then: they say nothing of the plan on screen,
// as for the settings the form holds. The form says which of them they set
// otherwise, because nothing else on it shows a choice the new plan does not
// take, and a plan that is typed takes them.
func TestRecordedEmptyServiceChoicesAreRepeatedAsEmpty(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	inConfig(t, s, func(c *Config) { c.ExcludeServices = "PSVC1" })
	t.Setenv("JSM_OPS_MIGRATOR_DEFER_SERVICES", "PSVC5")

	first := repeated(t, s)
	if got := choicesOf(s.env.Config); got != (engine.ServiceChoices{}) {
		t.Errorf("the steps of the repeated plan were built with %+v, want no choice", got)
	}
	const note = "exclude_services and defer_services are set in config.yaml or the environment to other values than plan v1 was made with: " +
		"the plan made here repeats what plan v1 was made with, and 'jsm-ops-migrator plan' uses what is set there."
	if first.ServiceChoices != "" || first.OptionsNote != note {
		t.Errorf("the form named the choices %q, with the note %q", first.ServiceChoices, first.OptionsNote)
	}
	if cfg := s.config(); cfg.ExcludeServices != "PSVC1" {
		t.Errorf("config.yaml after the repeated plan: %+v", cfg)
	}

	// A plan that is typed takes them, and records them: the same entries
	// in another order are no other choice, and one of them alone is.
	s.terminal = false
	inConfig(t, s, func(c *Config) { c.ExcludeServices = "PSVC1,PSVC2" })
	if r := s.run("plan", "--jsm-plan", "premium"); r.code != ExitOK {
		t.Fatalf("a plan typed later: exit %d, %s", r.code, r.stderr)
	}
	if got, want := choicesOf(s.env.Config), (engine.ServiceChoices{Exclude: "PSVC1,PSVC2", Defer: "PSVC5"}); got != want {
		t.Errorf("the steps of a plan typed later were built with %+v, want %+v", got, want)
	}
	inConfig(t, s, func(c *Config) { c.ExcludeServices = " PSVC2, PSVC1 " })
	if same := reviewOf(t, s); same.ServiceChoices != "--exclude-services=PSVC1,PSVC2 --defer-services=PSVC5" || same.OptionsNote != "" {
		t.Errorf("with the same entries in config.yaml, the form named the choices %q, with the note %q", same.ServiceChoices, same.OptionsNote)
	}
	inConfig(t, s, func(c *Config) { c.ExcludeServices = "PSVC2" })
	if one := reviewOf(t, s); !strings.HasPrefix(one.OptionsNote, "exclude_services is set in config.yaml or the environment to another value than plan v1 was made with: ") {
		t.Errorf("with one entry less in config.yaml, the form has the note %q", one.OptionsNote)
	}
	// A choice the workspace no longer sets is repeated without a note: the
	// form names it, which is where the operator sees it.
	inConfig(t, s, func(c *Config) { c.ExcludeServices = "" })
	if gone := reviewOf(t, s); gone.ServiceChoices != "--exclude-services=PSVC1,PSVC2 --defer-services=PSVC5" || gone.OptionsNote != "" {
		t.Errorf("with the choice gone from config.yaml, the form named the choices %q, with the note %q", gone.ServiceChoices, gone.OptionsNote)
	}
}

// The form says that config.yaml or the environment sets a repeated choice
// otherwise in every review, the one a plan ends in too. The plan a form
// starts is given each choice as a flag, and so is one the operator types
// with a flag: the settings such a plan resolved hold the flag, and not
// what the workspace sets. A choice that a flag of review changes is what
// the operator says now, and has no such note.
func TestTheFormSaysWhatTheWorkspaceSetsOtherwiseInEveryReview(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--exclude-services", "PSVC1"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	inConfig(t, s, func(c *Config) { c.ExcludeServices = "PSVC3" })
	const note = "exclude_services is set in config.yaml or the environment to another value than plan v1 was made with: " +
		"the plan made here repeats what plan v1 was made with, and 'jsm-ops-migrator plan' uses what is set there."

	// The review that is typed, and the review the plan it starts ends in.
	s.terminal = true
	shown := repeating(s)
	if r := s.run("--jsm-plan", "premium", "review"); r.code != ExitOK || len(*shown) != 2 || s.env.Command != "plan" {
		t.Fatalf("review, plan again: exit %d, %d reviews opened, the last steps were built for %s, %s", r.code, len(*shown), s.env.Command, r.stderr)
	}
	for i, form := range *shown {
		if form.ServiceChoices != "--exclude-services=PSVC1" || form.OptionsNote != note {
			t.Errorf("review %d: the form named the choices %q, with the note %q", i+1, form.ServiceChoices, form.OptionsNote)
		}
	}
	if got := s.env.Config.ExcludeServices; got != "PSVC1" {
		t.Errorf("the steps of the repeated plan were built with exclude_services %q", got)
	}
	// The review a plan ends in that the operator typed with the flag.
	shown = shownPlans(s)
	if r := s.run("plan", "--jsm-plan", "premium", "--exclude-services", "PSVC1"); r.code != ExitOK || len(*shown) != 1 || (*shown)[0].OptionsNote != note {
		t.Errorf("plan with the flag, in a terminal: exit %d, %d reviews opened, %+v", r.code, len(*shown), *shown)
	}

	// A flag of review that gives the choice of the plan again changes
	// nothing in what is repeated, and one that changes it is the
	// operator's word against the workspace's, which needs no note.
	if same := reviewOf(t, s, "--exclude-services", " PSVC1 "); same.ServiceChoices != "--exclude-services=PSVC1" || same.OptionsNote != note {
		t.Errorf("review with the plan's choice as a flag: the form named the choices %q, with the note %q", same.ServiceChoices, same.OptionsNote)
	}
	if changed := reviewOf(t, s, "--exclude-services", "PSVC9"); changed.ServiceChoices != "--exclude-services=PSVC9" || changed.OptionsNote != "" {
		t.Errorf("review with another choice as a flag: the form named the choices %q, with the note %q", changed.ServiceChoices, changed.OptionsNote)
	}

	// The environment comes before config.yaml in a plan that is typed,
	// so it is what the note goes by where it sets the choice.
	t.Setenv("JSM_OPS_MIGRATOR_EXCLUDE_SERVICES", "PSVC1")
	if agreed := reviewOf(t, s, "--exclude-services", "PSVC1"); agreed.OptionsNote != "" {
		t.Errorf("with the plan's choice in the environment, the form has the note %q", agreed.OptionsNote)
	}
	t.Setenv("JSM_OPS_MIGRATOR_EXCLUDE_SERVICES", "PSVC4")
	if differs := reviewOf(t, s, "--exclude-services", "PSVC1"); differs.OptionsNote != note {
		t.Errorf("with another choice in the environment, the form has the note %q", differs.OptionsNote)
	}
}

// The note goes by what config.yaml holds when the form is made up. A file
// that cannot be read by then stops the review: a form without the note
// would pass for the form of a workspace that sets no choice otherwise.
func TestTheReviewStopsAtAConfigFileItCannotReadForTheForm(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--exclude-services", "PSVC1"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	s.terminal = true
	shown := shownPlans(s)
	// The command has read its settings by the time the review builds the
	// steps, and makes up the form after that.
	s.onSteps = func() {
		if err := os.WriteFile(filepath.Join(s.dir, store.ConfigFile), []byte("exclude_services: [\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := s.run("--jsm-plan", "premium", "review")
	if r.code == ExitOK || len(*shown) != 0 || !strings.Contains(r.stderr, store.ConfigFile) {
		t.Errorf("review with a config.yaml spoiled under it: exit %d, %d reviews opened, %s", r.code, len(*shown), r.stderr)
	}
}

// A choice that review is given as a flag and that the steps cannot read is
// named on the form by its flag alone. The services step refuses a name
// that looks like it holds a phone number or a credential and says so
// without the name, so the form must not show it either. The flag still
// comes before the record: the plan made from the form is given it and
// stops at it. The review of a plan nothing can be decided for builds no
// steps for the plan, and its form holds back such a flag all the same.
func TestTheFormDoesNotRepeatAFlagTheStepsCannotRead(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--exclude-services", "PSVC1", "--create-services", "PSVC4=Reports EU"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	// As the binary's steps refuse a choice: the command ends as for a
	// setting that fails its check, and the error does not repeat the entry.
	const refused, why = "PSVC4=a name the steps refuse", "--create-services gives service \"PSVC4\" a name the steps cannot take"
	s.refuse = func(c Config) error {
		if c.CreateServices == refused {
			return messages.ValidationFailed(errors.New(why))
		}
		return nil
	}
	const held = "--exclude-services=PSVC1 --create-services " + withheldChoice
	const read = "--exclude-services=PSVC1 --create-services=PSVC4=Reports US"
	check := func(t *testing.T, readOnly string) {
		t.Helper()
		form := reviewOf(t, s, "--create-services", refused)
		if form.ServiceChoices != held || !strings.Contains(form.ReadOnly, readOnly) {
			t.Errorf("review with a flag the steps cannot read: the form named the choices %q, and nothing is decided because %q", form.ServiceChoices, form.ReadOnly)
		}
		// A flag the steps can read is named with its entries, as before.
		if form := reviewOf(t, s, "--create-services", "PSVC4=Reports US"); form.ServiceChoices != read {
			t.Errorf("review with a flag the steps can read: the form named the choices %q, want %q", form.ServiceChoices, read)
		}
		// The plan the form starts is given the flag, and stops at it.
		shown := repeating(s)
		r := s.run("--jsm-plan", "premium", "review", "--create-services", refused)
		if r.code != messages.ExitValidationFailed || len(*shown) != 1 || !strings.Contains(r.stderr, why) {
			t.Errorf("review with a flag the steps cannot read, plan again: exit %d, %d reviews opened, %s", r.code, len(*shown), r.stderr)
		}
		if strings.Contains(r.stdout+r.stderr, "a name the steps refuse") {
			t.Errorf("the output repeats the entry the steps refused:\n%s\n%s", r.stdout, r.stderr)
		}
		s.reviewPlan = nil
	}
	t.Run("the plan apply would run next", func(t *testing.T) { check(t, why) })
	// A plan.json that was changed is one of the reasons nothing is decided
	// for a plan, and the review says it before it builds the steps.
	t.Run("a plan nothing is decided for", func(t *testing.T) {
		path := s.artifact("plans", "v1", "plan.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		check(t, "was changed after plan wrote it")
	})
}

// The note about config.yaml and the environment goes by a choice as the
// services step reads it. The spaces around the "=" of a pair and an entry
// that is written twice make no other choice, so they bring no note. What
// is inside a name does: the service is created under it to the letter.
func TestTheFormsNoteReadsAChoiceAsTheServicesStepDoes(t *testing.T) {
	withoutSettingsAround(t)
	s := loggedIn(t, &teamStep{})
	if r := s.run("plan", "--jsm-plan", "premium", "--service-owners", "PSVC5=PT2", "--create-services", "PSVC4=Reports EU"); r.code != ExitOK {
		t.Fatalf("plan: exit %d, %s", r.code, r.stderr)
	}
	for _, c := range []struct {
		create string
		other  bool
	}{
		{"PSVC4 = Reports EU", false},
		{" PSVC4=Reports EU ,, PSVC4 =Reports EU", false},
		{"PSVC4=Reports  EU", true},
		{"PSVC4=reports eu", true},
		{"PSVC4", true},
	} {
		inConfig(t, s, func(cfg *Config) { cfg.ServiceOwners, cfg.CreateServices = "PSVC5 = PT2", c.create })
		form := reviewOf(t, s)
		if form.ServiceChoices != "--service-owners=PSVC5=PT2 --create-services=PSVC4=Reports EU" {
			t.Errorf("with create_services %q in config.yaml, the form named the choices %q", c.create, form.ServiceChoices)
		}
		if got := strings.HasPrefix(form.OptionsNote, "create_services is set in config.yaml or the environment to another value than plan v1 was made with: "); got != c.other || (!c.other && form.OptionsNote != "") {
			t.Errorf("with create_services %q in config.yaml, the form has the note %q", c.create, form.OptionsNote)
		}
	}
}
