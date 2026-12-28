package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
)

// The operator's choices about services are settings like the others: each
// is read from config.yaml, from its environment variable and from its
// flag, and reaches the command under its own name.
func TestTheServiceChoicesAreSettings(t *testing.T) {
	dir := inTempDir(t)
	if err := os.WriteFile(filepath.Join(dir, store.ConfigFile),
		[]byte("service_owners: PSVC5=PT2\nexclude_services: PSVC1\ndefer_services: PSVC2\ncreate_services: PSVC3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got Config
	b := defaultBodies()
	b.plan = func(_ context.Context, env *Env, _ PlanFlags) error { got = env.Config; return nil }

	if r := run(t, b, Options{}, "plan"); r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if want := (Config{ServiceOwners: "PSVC5=PT2", ExcludeServices: "PSVC1", DeferServices: "PSVC2", CreateServices: "PSVC3", Schedules: "auto"}); got != want {
		t.Errorf("from the file: %+v, want %+v", got, want)
	}

	t.Setenv("JSM_OPS_MIGRATOR_SERVICE_OWNERS", "PSVC5=PT1")
	t.Setenv("JSM_OPS_MIGRATOR_EXCLUDE_SERVICES", "PSVC6")
	t.Setenv("JSM_OPS_MIGRATOR_DEFER_SERVICES", "PSVC7")
	t.Setenv("JSM_OPS_MIGRATOR_CREATE_SERVICES", "PSVC8")
	if r := run(t, b, Options{}, "plan", "--defer-services", "PSVC9", "--create-services", "PSVC10"); r.code != ExitOK {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if want := (Config{ServiceOwners: "PSVC5=PT1", ExcludeServices: "PSVC6", DeferServices: "PSVC9", CreateServices: "PSVC10", Schedules: "auto"}); got != want {
		t.Errorf("from the environment and the flags: %+v, want %+v", got, want)
	}
}
