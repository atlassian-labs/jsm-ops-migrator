// Command jsm-ops-migrator migrates a PagerDuty configuration into JSM Operations.
package main

import (
	"context"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"

	// Embedded so time zone handling is identical on Windows, where the
	// system may not provide a time zone database.
	_ "time/tzdata"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/contacts"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/admin"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/jira"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/users"
)

// commandHTTP reuses the rate limiter between preflight and discovery. Login
// can retry in another region or with new credentials in the same command.
type commandHTTP struct {
	base    httpx.Config
	env     *cli.Env
	creds   credentials.Set
	region  httpx.Region
	staging bool
	client  *httpx.Client
}

func (c *commandHTTP) apiClients(env *cli.Env, creds credentials.Set) (preflight.Clients, error) {
	h, err := c.get(env, creds)
	if err != nil {
		return preflight.Clients{}, err
	}
	atlassian := jsm.New(h)
	return preflight.Clients{PagerDuty: pd.New(h), Atlassian: atlassian, Admin: atlassian}, nil
}

func (c *commandHTTP) get(env *cli.Env, creds credentials.Set) (*httpx.Client, error) {
	cfg := c.base
	cfg.Credentials = creds
	cfg.PagerDutyRegion = httpx.Region(env.Config.PagerDutyRegion)
	cfg.Staging = httpx.IsStagingSite(env.Config.Site)
	cfg.Logger = env.Logger
	if c.client != nil && c.env == env && c.region == cfg.PagerDutyRegion && c.staging == cfg.Staging && c.creds.Equal(creds) {
		return c.client, nil
	}
	h, err := httpx.New(cfg)
	if err != nil {
		return nil, err
	}
	c.env, c.region, c.staging, c.creds, c.client = env, cfg.PagerDutyRegion, cfg.Staging, creds, h
	return h, nil
}

func main() { os.Exit(run(credentials.OSKeychain(), &httpx.Config{})) }

// run is main with the keychain and the API clients as parameters, so the
// binary's tests can give it ones that are not the operator's.
func run(kc credentials.Keychain, base *httpx.Config) int {
	// Libraries that log through the standard log package would print around
	// the redactor; everything the CLI logs goes through its own slog logger.
	log.SetOutput(io.Discard)

	// The CLI handles Ctrl+C itself, so apply can finish the write it is
	// making instead of being killed halfway through.
	interrupts := make(chan os.Signal, 2)
	signal.Notify(interrupts, os.Interrupt)

	opts := cli.Options{
		Keychain:   kc,
		Interrupts: interrupts,
		// The Ctrl+C after the command was canceled: the operator wants out.
		ForceExit: func() { os.Exit(130) },
	}
	if base != nil {
		wire(&opts, &commandHTTP{base: *base})
	}
	return cli.Execute(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr, opts)
}

// wire gives opts the API clients and the migration's steps, and names the
// steps' formats for the menu's status, which builds no step.
func wire(opts *cli.Options, clients *commandHTTP) {
	opts.NewClients = clients.apiClients
	opts.NewContactPlan = func(ctx context.Context, env *cli.Env, creds credentials.Set, st *store.Store, flags cli.PlanFlags) (engine.Step, error) {
		h, err := clients.get(env, creds)
		if err != nil {
			return nil, err
		}
		return contacts.New(ctx, st, pd.New(h), ops.New(h, env.Config.CloudID), env.Config.JSMPlan, flags.NotificationRules, flags.ActivateRules)
	}
	opts.NewSteps = func(env *cli.Env, creds credentials.Set) ([]engine.Step, error) {
		h, err := clients.get(env, creds)
		if err != nil {
			return nil, err
		}
		return steps(h, env.Config), nil
	}
	opts.StepFormats = engine.ReadFormats(steps(nil, cli.Config{}))
	opts.ContactStepFormats = engine.ReadFormats([]engine.Step{&contacts.Step{}})
}

// steps are the migration's steps, which make their calls through h. Their
// names and the formats they read in need no client. Users come first: an
// escalation takes each target's account from the result of its users item.
func steps(h *httpx.Client, cfg cli.Config) []engine.Step {
	stakeholders := map[string]bool{}
	for _, id := range strings.Split(cfg.IncludeStakeholders, ",") {
		if id = strings.TrimSpace(id); id != "" {
			stakeholders[id] = true
		}
	}
	operations := ops.New(h, cfg.CloudID)
	return []engine.Step{
		users.Step{
			PD: pd.New(h), Admin: admin.New(h), Jira: jira.Gateway(h, cfg.CloudID), Ops: operations,
			OrgID: cfg.OrgID, CloudID: cfg.CloudID,
			Provisioning: cfg.UserProvisioning, IncludeStakeholders: stakeholders,
		},
		escalations.Step{
			PD: pd.New(h), Ops: operations,
			// A plan that reads PagerDuty alone runs no JSM plan check, so
			// the setting can arrive as the operator typed it.
			JSMPlan:   strings.ToLower(strings.TrimSpace(cfg.JSMPlan)),
			OwnerTeam: cfg.EscalationOwnerTeam,
			// Without a provisioning policy the users step verifies no
			// account, so an escalation has none to notify.
			UsersVerified: cfg.UserProvisioning != "",
		},
	}
}
