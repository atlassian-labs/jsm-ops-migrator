package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
)

// commands runs the CLI in this process, each command with new fakes as a
// new process of a script gets them, and with a clock the test moves. A
// script cannot: a create is skipped no sooner than ten minutes after it
// was sent.
type commands struct {
	t    *testing.T
	home string
	now  time.Time
}

func newCommands(t *testing.T, env map[string]string) *commands {
	t.Helper()
	c := &commands{t: t, home: t.TempDir(), now: time.Now()}
	// A script starts from an empty environment, and so must this: what the
	// developer's shell sets for the CLI or for the fakes is not the test's.
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "JSM_OPS_MIGRATOR_") || strings.HasPrefix(name, "TEST_") {
			t.Setenv(name, "")
		}
	}
	for k, v := range map[string]string{
		"JSM_OPS_MIGRATOR_PAGERDUTY_API_KEY":   "pd-canary-0123456789",
		"JSM_OPS_MIGRATOR_ATLASSIAN_EMAIL":     "operator@example.com",
		"JSM_OPS_MIGRATOR_ATLASSIAN_API_TOKEN": "atl-canary-0123456789",
		"JSM_OPS_MIGRATOR_ORG_API_KEY":         "org-canary-0123456789",
		servicesSiteEnv:                        filepath.Join(c.home, "site.json"),
	} {
		t.Setenv(k, v)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	siteClock = func() time.Time { return c.now }
	t.Cleanup(func() { siteClock = nil })
	return c
}

func (c *commands) path(parts ...string) string {
	return filepath.Join(append([]string{c.home, "workspace"}, parts...)...)
}

// run runs one command and returns its exit code and what it wrote.
func (c *commands) run(args ...string) (int, string) {
	c.t.Helper()
	base := healthyAPIs()
	opts := cli.Options{Keychain: testkit.NewFileKeychain(filepath.Join(c.home, "keychain.json")), Now: func() time.Time { return c.now }}
	wire(&opts, &commandHTTP{base: base})
	var out bytes.Buffer
	code := cli.Execute(context.Background(), append([]string{"--workspace", c.path(), "--non-interactive"}, args...),
		strings.NewReader(""), &out, &out, opts)
	return code, out.String()
}

func (c *commands) ok(args ...string) string {
	c.t.Helper()
	code, out := c.run(args...)
	if code != 0 {
		c.t.Fatalf("%v: exit code %d\n%s", args, code, out)
	}
	return out
}

// approve defers every user of a plan version and accepts its warnings.
func (c *commands) approve(version string) {
	c.t.Helper()
	dir := c.path("artifacts", "plans", version)
	data, err := os.ReadFile(filepath.Join(dir, "mapping.csv"))
	if err != nil {
		c.t.Fatal(err)
	}
	records, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil {
		c.t.Fatal(err)
	}
	for _, r := range records[2:] {
		r[len(r)-1] = "defer"
	}
	var b bytes.Buffer
	if err := csv.NewWriter(&b).WriteAll(records); err != nil {
		c.t.Fatal(err)
	}
	reviewed := filepath.Join(c.home, "reviewed.csv")
	if err := os.WriteFile(reviewed, b.Bytes(), 0600); err != nil {
		c.t.Fatal(err)
	}
	c.ok("plan", "approve-mappings", "--csv", reviewed)
	accept := filepath.Join(dir, "acceptance-template.yaml")
	if data, err = os.ReadFile(accept); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(accept, bytes.ReplaceAll(data, []byte(`reason: ""`), []byte(`reason: "reviewed with the service owners"`)), 0600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *commands) file(parts ...string) string {
	c.t.Helper()
	data, err := os.ReadFile(c.path(parts...))
	if err != nil {
		c.t.Fatal(err)
	}
	return string(data)
}

func want(t *testing.T, where, got string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(got, text) {
			t.Errorf("%s does not say %q:\n%s", where, text, got)
		}
	}
}

// A create whose answer was lost, on a site that has a service of the name
// since, is ended by the operator's skip. The plan after it must read JSM
// again: one built from the read the run compared with is blocked, and one
// that reads JSM offers to link the service by its name.
func TestALostCreateEndsWithASkipAndANewJSMRead(t *testing.T) {
	c := newCommands(t, map[string]string{
		"JSM_OPS_MIGRATOR_JSM_PLAN": "premium", "JSM_OPS_MIGRATOR_DEFER_SERVICES": "PSVC5", servicesEnv: "1",
	})
	c.ok("login", "--site", "acme", "--org-id", "org-1")
	c.ok("plan")
	c.approve("v1")

	t.Setenv(servicesFaultEnv, "lose-create")
	code, out := c.run("apply", "--version", "1")
	want(t, "apply", out, "services/PSVC1/outcome_unknown", `The site has a JSM service ("ari:cloud:graph::service/cloud-1/checkout-api") of this name`)
	if code == 0 {
		t.Fatalf("apply ended well:\n%s", out)
	}
	t.Setenv(servicesFaultEnv, "")

	// Too soon: the create may still appear.
	code, out = c.run("resume", "--skip-create", "services/PSVC1")
	want(t, "the early skip", out, `before skipping create "services/PSVC1"`)
	if code == 0 {
		t.Fatalf("the early skip was taken:\n%s", out)
	}

	c.now = c.now.Add(11 * time.Minute)
	code, out = c.run("resume", "--skip-create", "services/PSVC1")
	want(t, "the skip", out, "services/PSVC1/create_skipped_unattributed", "without --only or with --only jsm", "11 of 12 items done; 1 failed")
	if code != 6 {
		t.Errorf("the skip: exit code %d, want 6\n%s", code, out)
	}

	// The read the run compared with does not hold the service the site
	// has by now, so a plan built from it must not create it again.
	code, out = c.run("plan", "--only", "pagerduty")
	want(t, "plan --only pagerduty", out, "services/PSVC1/jsm_read_older_than_skip")
	if code != 3 {
		t.Errorf("plan --only pagerduty: exit code %d, want 3\n%s", code, out)
	}

	c.ok("plan")
	v := "v3"
	want(t, "the plan", c.file("artifacts", "plans", v, "plan.md"),
		"`services/PSVC1` map (JSM `service ari:cloud:graph::service/cloud-1/checkout-api`): Link \"Checkout API\" to the JSM service of the same name")
	want(t, "the risk queue", c.file("artifacts", "plans", v, "risk-queue.md"), "services/PSVC1/matched_by_name")
}
