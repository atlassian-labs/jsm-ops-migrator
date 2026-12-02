package cli

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

// A command that got its folder with --workspace names that folder in every
// command it tells the operator to run next: pasted without it, the command
// would open the default workspace, which can hold another migration. The
// folder is quoted, so one with a space in its name is still one argument.
func TestSuggestedCommandsNameTheWorkspaceFlag(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	s := newLoginSetup(t)
	step := &teamStep{fail: map[string]error{}, found: map[string]engine.Lookup{}}
	s.steps = []engine.Step{step}
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	t.Setenv("JSM_OPS_MIGRATOR_WORKSPACE", "")
	s.dir = filepath.Join(t.TempDir(), "customer a")
	in := []string{"--workspace", s.dir}
	tool := `jsm-ops-migrator --workspace "` + s.dir + `" `
	run := func(args ...string) result { t.Helper(); return s.run(append(args, in...)...) }

	if r := run("apply"); r.code != ExitError || !strings.Contains(r.stderr, "Run '"+tool+"login' first") {
		t.Errorf("an apply before the workspace exists: exit %d, stderr %q", r.code, r.stderr)
	}

	s.terminal, s.answers = true, [][]string{{"acme", ""}}
	if r, want := run("login"), "\n→ Next: run '"+tool+"plan' to read PagerDuty and JSM\n"; r.code != ExitOK || !strings.HasSuffix(tui.Unstyled(r.stdout), want) {
		t.Fatalf("a login in a terminal: exit %d, %q\n%s", r.code, r.stderr, r.stdout)
	}
	s.terminal = false
	if r := run("apply"); r.code != ExitError || !strings.Contains(r.stderr, "Run '"+tool+"plan' first") {
		t.Errorf("an apply before a plan: exit %d, stderr %q", r.code, r.stderr)
	}
	if r := run("plan", "review-mappings"); r.code != ExitError || !strings.Contains(r.stderr, "and run '"+tool+"plan approve-mappings' with --version and --csv") {
		t.Errorf("a review without a terminal: exit %d, stderr %q", r.code, r.stderr)
	}
	s.terminal = true
	if r := run("plan", "review-mappings"); r.code != ExitError || !strings.Contains(r.stderr, "Run '"+tool+"plan' first") {
		t.Errorf("a review before a plan: exit %d, stderr %q", r.code, r.stderr)
	}
	s.terminal = false
	if r := run("plan", "--only", "jsm", "--jsm-plan", "premium"); r.code == ExitOK || !strings.Contains(r.stderr, "Run '"+tool+"plan' without --only first") {
		t.Errorf("a plan of one side before any read: exit %d, stderr %q", r.code, r.stderr)
	}
	s.terminal = true
	r := run("plan", "--jsm-plan", "premium")
	if want := "\n→ Next: review " + displayPath(s.artifact("plans", "v1", "plan.md")) + ", then run '" + tool + "apply'\n"; r.code != ExitOK || !strings.HasSuffix(tui.Unstyled(r.stdout), want) {
		t.Fatalf("a plan in a terminal: exit %d, %q\n%s", r.code, r.stderr, r.stdout)
	}
	s.terminal = false

	// pause, run from another window during the first call, as an operator
	// would.
	step.during = func(_ context.Context, key string) error {
		if key != "teams/PT1" {
			return nil
		}
		if r := run("pause"); r.code != ExitOK || !strings.Contains(r.stdout, "Then run '"+tool+"resume' to continue.") {
			t.Errorf("pause during the apply: exit %d, stderr %q\n%s", r.code, r.stderr, r.stdout)
		}
		return nil
	}
	if r := run("apply", "--jsm-plan", "premium", "--accept-file", s.acceptanceFile("known")); r.code != messages.ExitPartial ||
		!strings.Contains(r.stderr, "Run '"+tool+"resume' to finish it") {
		t.Fatalf("an apply that was paused: exit %d, stderr %q\n%s", r.code, r.stderr, r.stdout)
	}
	step.during = nil
	if r := run("pause"); r.code != ExitOK || !strings.Contains(r.stdout, "run '"+tool+"resume' to continue it.") {
		t.Errorf("pause after the pause: exit %d\n%s", r.code, r.stdout)
	}
	if r := run("plan", "--jsm-plan", "premium"); r.code != ExitError || !strings.Contains(r.stderr, "Run '"+tool+"resume' to finish it first") {
		t.Errorf("a plan during a paused run: exit %d, stderr %q", r.code, r.stderr)
	}
}

// Without --workspace the commands stay as they were: the default folder
// needs no flag.
func TestSuggestedCommandsForTheDefaultWorkspace(t *testing.T) {
	t.Setenv("ACCESSIBLE", "")
	s := newLoginSetup(t)
	setCredentialsInEnv(t, credentials.Set{}, credentials.Kinds...)
	t.Setenv("JSM_OPS_MIGRATOR_WORKSPACE", "")

	if r := s.run("apply"); r.code != ExitError || !strings.Contains(r.stderr, "Run 'jsm-ops-migrator login' first") {
		t.Errorf("an apply before the workspace exists: exit %d, stderr %q", r.code, r.stderr)
	}
	s.terminal, s.answers = true, [][]string{{"acme", ""}}
	if r, want := s.run("login"), "\n→ Next: run 'jsm-ops-migrator plan' to read PagerDuty and JSM\n"; r.code != ExitOK || !strings.HasSuffix(tui.Unstyled(r.stdout), want) {
		t.Fatalf("a login in a terminal: exit %d, %q\n%s", r.code, r.stderr, r.stdout)
	}
	s.terminal = false
	if r := s.run("apply"); r.code != ExitError || !strings.Contains(r.stderr, "Run 'jsm-ops-migrator plan' first") {
		t.Errorf("an apply before a plan: exit %d, stderr %q", r.code, r.stderr)
	}
}

// A folder given relative to the current one is named in full, so the
// command opens it from wherever it is pasted.
func TestSuggestedCommandsNameARelativeWorkspaceInFull(t *testing.T) {
	inTempDir(t)
	t.Setenv("JSM_OPS_MIGRATOR_WORKSPACE", "")
	abs, err := filepath.Abs("customer a")
	if err != nil || !filepath.IsAbs(abs) {
		t.Fatal(abs, err)
	}
	r := run(t, defaultBodies(), Options{}, "apply", "--workspace", "customer a")
	if want := `Run 'jsm-ops-migrator --workspace "` + abs + `" login' first`; r.code != ExitError || !strings.Contains(r.stderr, want) {
		t.Errorf("exit %d, stderr %q, want %q", r.code, r.stderr, want)
	}
}

// The menu's line that names a command names the workspace of the session.
func TestMenuNamesTheWorkspaceFlag(t *testing.T) {
	inTempDir(t)
	t.Setenv("JSM_OPS_MIGRATOR_WORKSPACE", "")
	withCredentialsInEnv(t)
	dir := filepath.Join(t.TempDir(), "customer a")
	ws, err := store.OpenWorkspace(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(ws, Config{Site: "acme.atlassian.net", CloudID: "cloud-1"}); err != nil {
		t.Fatal(err)
	}
	opts := Options{DescribeWorkspace: func(_ context.Context, _ *store.Workspace, _ Config, s *MenuState) {
		s.Plan = &PlanStatus{Version: 1, NeedsMappingApproval: true, Dir: filepath.Join(dir, "artifacts", "plans", "v1")}
	}}
	m := &scriptedMenu{}
	runMenuSession(t, stubBodies(), opts, m, "--workspace", dir)
	want := `run 'jsm-ops-migrator --workspace "` + dir + `" plan approve-mappings'`
	if len(m.shown) != 1 || !strings.Contains(strings.Join(m.shown[0], "\n"), want) {
		t.Errorf("shown %q, want %q", m.shown, want)
	}
}

func TestCommandLine(t *testing.T) {
	if got := commandLine("", "plan approve-mappings --version 3 --csv reviewed.csv"); got != "jsm-ops-migrator plan approve-mappings --version 3 --csv reviewed.csv" {
		t.Errorf("without a workspace: %q", got)
	}
	// The flag comes before the command, where it is right for every one:
	// after resume --skip-create it would be read as the key to skip.
	if got := commandLine("/w", "resume --skip-create"); got != "jsm-ops-migrator --workspace /w resume --skip-create" {
		t.Errorf("with a workspace: %q", got)
	}
}

func TestShellQuoted(t *testing.T) {
	for _, c := range []struct {
		arg     string
		windows bool
		want    string
	}{
		{"/home/sam/acme-1_2.d", false, "/home/sam/acme-1_2.d"},
		{"/home/sam/acme corp", false, `"/home/sam/acme corp"`},
		{"/home/sam/sam's", false, `"/home/sam/sam's"`},
		{"/home/sam/a&b;c(d)*", false, `"/home/sam/a&b;c(d)*"`},
		{"/home/sam/caf\u00e9", false, "\"/home/sam/caf\u00e9\""},
		// zsh takes ~ and # as part of a pattern when extended_glob is set.
		{"/home/sam/a~b#c", false, `"/home/sam/a~b#c"`},
		{"/home/sam/cost $5", false, `'/home/sam/cost $5'`},
		{"/home/sam/new!", false, `'/home/sam/new!'`},
		{"/home/sam/a`b", false, "'/home/sam/a`b'"},
		{`/home/sam/a\b c`, false, `'/home/sam/a\b c'`},
		{`/home/sam/the "one"`, false, `'/home/sam/the "one"'`},
		{"/home/sam/sam's $5", false, `'/home/sam/sam'\''s $5'`},
		{"", false, `""`},
		{`C:\Users\RUNNER~1\acme-1_2.d`, true, `C:\Users\RUNNER~1\acme-1_2.d`},
		{`C:\Users\Sam Lee\acme corp`, true, `"C:\Users\Sam Lee\acme corp"`},
		{`C:\Users\sam\a&b`, true, `"C:\Users\sam\a&b"`},
		{`C:\Users\sam\sam's`, true, `"C:\Users\sam\sam's"`},
		{`\\server\share\acme corp`, true, `"\\server\share\acme corp"`},
	} {
		if got := shellQuoted(c.arg, c.windows); got != c.want {
			t.Errorf("%q, windows %v: got %s, want %s", c.arg, c.windows, got, c.want)
		}
	}
}

// A POSIX shell is asked what it makes of a command: four words, the third
// of which is the folder.
func TestACommandLineIsReadBackByAShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if runtime.GOOS == "windows" || err != nil {
		t.Skip("needs a POSIX shell")
	}
	for _, dir := range []string{
		"/home/sam/acme", "/home/sam/acme corp", "/home/sam/two  spaces ", "/home/sam/sam's", "/home/sam/a&b;c(d)*?[e]",
		"/home/sam/a~b#c", "/home/sam/cost $5 $HOME ${HOME}", "/home/sam/new!", "/home/sam/a`id`b", "/home/sam/$(id)",
		`/home/sam/a\b c`, `/home/sam/the "one"`, "/home/sam/sam's $5", "/home/sam/caf\u00e9 \u00fcber", "/home/sam/-n",
	} {
		out, err := exec.Command(sh, "-c", `printf '%s\n' `+commandLine(dir, "apply")).Output()
		if want := "jsm-ops-migrator\n--workspace\n" + dir + "\napply\n"; err != nil || string(out) != want {
			t.Errorf("%s: the shell read %q, %v; want %q", commandLine(dir, "apply"), out, err, want)
		}
	}
}

// The commands of a sentence are found as commandLine wrote them, whatever
// quotes the folder needed, and a command without the folder is found
// beside them.
func TestSuggested(t *testing.T) {
	approve := "plan approve-mappings --version 1 --csv reviewed.csv"
	for _, ws := range []string{"", "/home/sam/acme", "/home/sam/acme corp", "/home/sam/sam's corp", "/home/sam/cost $5", "/home/sam/sam's $5"} {
		one, two := commandLine(ws, "resume"), commandLine(ws, approve)
		for _, c := range []struct {
			text string
			want []string
		}{
			{"run '" + one + "' to continue where it stopped", []string{one}},
			{"it's ready; run '" + one + "'", []string{one}},
			{"run '" + one + "' to go on, or '" + two + "', where reviewed.csv is your copy", []string{one, two}},
			{"pass item key \"teams/PT1\" to 'jsm-ops-migrator resume --skip-create' after 10:42, then run '" + one + "'",
				[]string{"jsm-ops-migrator resume --skip-create", one}},
			{"see ~/jsm-ops-migrator/artifacts, which 'jsm-ops-migrator' wrote", nil},
			{"run 'jsm-ops-migrator plan", nil},
		} {
			if got := suggested(c.text, ws); !slices.Equal(got, c.want) {
				t.Errorf("folder %q, %q: got %q, want %q", ws, c.text, got, c.want)
			}
		}
	}
}

// A hint that fits its terminal is one line, as it always was. One that
// does not has its command on a line of its own, which only the terminal
// wraps, and its words before and after it.
func TestHintLine(t *testing.T) {
	look := tui.NewTheme(true, false)
	s := MenuState{Exists: true, Site: "acme.atlassian.net", Workspace: "/c d/w",
		Plan: &PlanStatus{Version: 3, Dir: "/c d/w/artifacts/plans/v3"}, Run: &RunStatus{PlanVersion: 3, State: RunPaused}}
	_, hint := nextStep(s)
	command := `jsm-ops-migrator --workspace "/c d/w" resume`
	for _, width := range []int{0, 120} {
		if got, want := hintLine(look, hint, s.Workspace, width), "→ Next: run '"+command+"' to continue where it stopped"; got != want {
			t.Errorf("%d columns: got %q, want %q", width, got, want)
		}
	}
	want := "→ Next: run\n    " + command + "\n  to continue where it stopped"
	for _, width := range []int{40, 80} {
		if got := hintLine(look, hint, s.Workspace, width); got != want {
			t.Errorf("%d columns: got %q, want %q", width, got, want)
		}
	}
	// Without a screen, as in accessible mode, the hint is a plain line.
	if got, want := hintLine(tui.Theme{}, hint, s.Workspace, 80), "Next: "+hint; got != want {
		t.Errorf("without a screen: got %q, want %q", got, want)
	}
}

// The hint for a plan whose mappings need a review names two commands. Where
// it wraps, each has a line of its own.
func TestTheHintForAReviewKeepsBothItsCommandsWhole(t *testing.T) {
	look := tui.NewTheme(true, false)
	s := MenuState{Exists: true, Site: "acme.atlassian.net", Workspace: "/c d/w",
		Plan: &PlanStatus{Version: 3, NeedsMappingApproval: true, Dir: "/c d/w/artifacts/plans/v3"}}
	_, hint := nextStep(s)
	review := `jsm-ops-migrator --workspace "/c d/w" plan review-mappings`
	approve := `jsm-ops-migrator --workspace "/c d/w" plan approve-mappings`
	if got := suggested(hint, s.Workspace); !slices.Equal(got, []string{review, approve}) {
		t.Fatalf("the commands of %q: %q", hint, got)
	}
	want := "→ Next: run\n    " + review + "\n  to review the user mappings here, or edit " +
		displayPath("/c d/w/artifacts/plans/v3/mapping.csv") + " and run\n    " + approve
	if got := hintLine(look, hint, s.Workspace, 120); got != want {
		t.Errorf("120 columns: got %q, want %q", got, want)
	}
	if got, want := hintLine(look, hint, s.Workspace, 0), "→ Next: "+hint; got != want {
		t.Errorf("no width: got %q, want %q", got, want)
	}
}

// Whatever tells the operator what to run, printed as a terminal of any
// width shows it, has each command whole: a line break in a command that is
// pasted runs its first half alone. A hint wraps, so there each command has
// a line of its own unless the hint is one line. An error and pause's lines
// are printed a line each, for the terminal to wrap.
func TestASuggestedCommandIsNotBrokenAtAnyWidth(t *testing.T) {
	look := tui.NewTheme(true, false)
	for _, ws := range []string{"", "/home/sam/acme", "/home/sam/acme corp", "/home/sam/sam's corp", "/home/sam/cost $5 corp", "/home/sam/sam's $5"} {
		dir := ws
		if dir == "" {
			dir = "/home/sam/jsm-ops-migrator"
		}
		plans := filepath.Join(dir, "artifacts", "plans", "v3")
		base := MenuState{Exists: true, Site: "acme.atlassian.net", OrgID: "o1", Workspace: ws}
		with := func(f func(*MenuState)) MenuState { s := base; f(&s); return s }
		ready := &PlanStatus{Version: 3, Changes: 228, Warnings: 6, Dir: plans}
		hints := map[string]MenuState{
			"after login":         base,
			"plan with blockers":  with(func(s *MenuState) { s.Plan = &PlanStatus{Version: 3, Blockers: 1, Dir: plans} }),
			"plan ready":          with(func(s *MenuState) { s.Plan = ready }),
			"apply paused":        with(func(s *MenuState) { s.Plan, s.Run = ready, &RunStatus{PlanVersion: 3, State: RunPaused} }),
			"an old export":       with(func(s *MenuState) { s.Plan = &PlanStatus{Version: 3, LegacyMappingExport: true} }),
			"mappings to approve": with(func(s *MenuState) { s.Plan = &PlanStatus{Version: 3, NeedsMappingApproval: true, Dir: plans} }),
		}
		env := &Env{flagWorkspace: ws}
		e := &engine.Engine{Command: env.command}
		resume := env.command("resume")
		paused := &pausedRun{ID: "20261201-101500-ab12cd", PlanVersion: 3, State: review.Paused, Written: 1, Total: 3}
		printed := map[string][]string{
			"an unfinished run":     errorLines(e.UnfinishedError(&engine.RunInfo{ID: paused.ID, PlanVersion: 3, State: review.Paused})),
			"a run that was paused": errorLines(runError(&runOutput{ID: paused.ID, State: review.Paused, Counts: &runCounts{Total: 3, Done: 1, Pending: 2}}, resume)),
			"a run with unknowns":   errorLines(runError(&runOutput{ID: paused.ID, State: review.Interrupted, Counts: &runCounts{Total: 3, Done: 2, Unknown: 1}}, resume)),
			"pause, asked":          pauseLines(pauseOutput{Running: true, Requested: true, Run: paused}, resume),
			"pause, nothing to do":  pauseLines(pauseOutput{Run: paused}, resume),
		}
		for _, width := range []int{40, 60, 80, 100, 120, 200} {
			whole := func(kind, text, shown string) []string {
				t.Helper()
				commands := suggested(text, ws)
				if len(commands) == 0 {
					t.Errorf("%s, folder %q: no command found in %q", kind, ws, text)
				}
				for _, c := range commands {
					if !strings.Contains(shown, c) {
						t.Errorf("%s, folder %q, %d columns: %s is broken:\n%s", kind, ws, width, c, shown)
					}
				}
				return commands
			}
			for kind, s := range hints {
				_, hint := nextStep(s)
				shown := hintLine(look, hint, ws, width)
				commands := whole(kind, hint, shown)
				lines := strings.Split(shown, "\n")
				for _, l := range lines {
					own := slices.Contains(commands, strings.TrimSpace(l))
					if len(lines) > 1 && !own && slices.ContainsFunc(commands, func(c string) bool { return strings.Contains(l, c) }) {
						t.Errorf("%s, folder %q, %d columns: a command shares a line of a hint that wraps:\n%s", kind, ws, width, shown)
					}
					if !own && len([]rune(l)) > width {
						t.Errorf("%s, folder %q, %d columns: a line of words is longer than the terminal:\n%s", kind, ws, width, shown)
					}
				}
				if got := hintLine(tui.Theme{}, hint, ws, width); got != "Next: "+hint {
					t.Errorf("%s, folder %q, %d columns, no screen: %q", kind, ws, width, got)
				}
			}
			for kind, lines := range printed {
				var b bytes.Buffer
				if strings.HasPrefix(kind, "pause") {
					b.WriteString(strings.Join(lines, "\n") + "\n")
				} else {
					writeError(&b, look, lines)
				}
				whole(kind, strings.Join(lines, "\n"), b.String())
			}
		}
	}
}

// What the operator copies from a hint that wraps is the line its command
// has to itself. A POSIX shell reads that line as the same four words.
func TestACommandOnItsOwnLineIsReadBackByAShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if runtime.GOOS == "windows" || err != nil {
		t.Skip("needs a POSIX shell")
	}
	look := tui.NewTheme(true, false)
	for _, dir := range []string{
		"/home/sam/acme", "/home/sam/acme corp", "/home/sam/two  spaces ", "/home/sam/sam's", "/home/sam/a&b;c(d)*?[e]",
		"/home/sam/a~b#c", "/home/sam/cost $5 $HOME ${HOME}", "/home/sam/new!", "/home/sam/a`id`b", "/home/sam/$(id)",
		`/home/sam/a\b c`, `/home/sam/the "one"`, "/home/sam/sam's $5", "/home/sam/caf\u00e9 \u00fcber", "/home/sam/-n",
	} {
		s := MenuState{Exists: true, Site: "acme.atlassian.net", Workspace: dir,
			Plan: &PlanStatus{Version: 3, Dir: filepath.Join(dir, "artifacts", "plans", "v3")}}
		_, hint := nextStep(s)
		shown := hintLine(look, hint, dir, 60)
		var copied []string
		for _, l := range strings.Split(shown, "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "jsm-ops-migrator ") {
				copied = append(copied, l)
			}
		}
		if len(copied) != 1 {
			t.Errorf("%s: want one line with the command in:\n%s", dir, shown)
			continue
		}
		out, err := exec.Command(sh, "-c", `printf '%s\n' `+copied[0]).Output()
		if want := "jsm-ops-migrator\n--workspace\n" + dir + "\napply\n"; err != nil || string(out) != want {
			t.Errorf("%q: the shell read %q, %v; want %q", copied[0], out, err, want)
		}
	}
}
