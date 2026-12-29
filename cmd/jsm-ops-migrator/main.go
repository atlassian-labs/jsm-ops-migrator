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

	"github.com/atlassian-labs/jsm-ops-migrator/internal/accountroles"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/contacts"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/admin"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/jira"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	teamsapi "github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/teams"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/services"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/teamdefaults"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/teams"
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
		return steps(h, env.Config, env.ServicesNotInPlan)
	}
	// Without settings nothing can be wrong with them, and there is no
	// choice of the operator's to misread.
	named, _ := steps(nil, cli.Config{}, false)
	opts.StepFormats = engine.ReadFormats(named)
	opts.ContactStepFormats = engine.ReadFormats([]engine.Step{&contacts.Step{}})
}

// steps are the migration's steps, which make their calls through h. Their
// names and the formats they read in need no client. Users come first: the
// account roles step plans from the PagerDuty users that step reads, the
// teams step takes each member's account from the result of its users item,
// and an escalation each target's.
// Services come after the teams, whose links name each service's owner team.
// A setting that holds the operator's choices and cannot be read is an error:
// a typing mistake must not pass for a decision.
//
// servicesNotInPlan is what apply's pre-flight check learned from the site
// about its plan. Every other command passes false, resume too, whatever
// its own check learned (cli.Env.ServicesNotInPlan). It is no setting, so
// it comes beside them, and the services step gets it without a call of
// its own.
func steps(h *httpx.Client, cfg cli.Config, servicesNotInPlan bool) ([]engine.Step, error) {
	stakeholders := map[string]bool{}
	for _, id := range strings.Split(cfg.IncludeStakeholders, ",") {
		if id = strings.TrimSpace(id); id != "" {
			stakeholders[id] = true
		}
	}
	decisions, err := teams.ParseDecisions(cfg.TeamDecisions)
	if err != nil {
		return nil, err
	}
	choices, err := services.ParseChoices(cfg.ServiceOwners, cfg.ExcludeServices, cfg.DeferServices, cfg.CreateServices)
	if err != nil {
		// The setting is what is wrong, as with a team decision that cannot
		// be read, so the command ends as it does for that one.
		return nil, messages.ValidationFailed(err)
	}
	widen, err := schedules.ParseWiden(cfg.WidenScheduleWindows)
	if err != nil {
		return nil, messages.ValidationFailed(err)
	}
	owners, err := schedules.ParseOwners(cfg.ScheduleOwners)
	if err != nil {
		return nil, messages.ValidationFailed(err)
	}
	enable, err := schedules.ParseEnable(cfg.ActivateSchedules)
	if err != nil {
		return nil, messages.ValidationFailed(err)
	}
	// Teams follow the users: a plan that verifies users migrates teams too,
	// unless the operator holds them back. Asked for by name, they are
	// migrated or the plan says why it cannot.
	usersVerified := cfg.UserProvisioning != ""
	migrateTeams := cfg.Teams == "migrate" || (cfg.Teams == "" && usersVerified)
	cutover := ""
	if cfg.Schedules == "verify" || cfg.Schedules == "activate" {
		cutover = cfg.Schedules
	}
	operations := ops.New(h, cfg.CloudID)
	teamsStep := teams.Step{
		PD: pd.New(h), Teams: teamsapi.New(h, cfg.Site, cfg.OrgID, cfg.CloudID), Ops: operations,
		Operator: func(ctx context.Context) (string, error) {
			return jira.CurrentAccountID(ctx, h, cfg.CloudID, cfg.Site)
		},
		Migrate: migrateTeams, UsersVerified: usersVerified, Decisions: decisions,
	}
	// A policy goes to the team the plan gives its PagerDuty team, which
	// only the teams step knows. A plan that verifies no users writes
	// nothing, and shows each escalation as a plan that verifies them would
	// make it: so there the escalations are planned from what the teams
	// step does in such a plan, and not from the review it shows in this
	// one.
	teamsForEscalations := teamsStep
	if !usersVerified {
		teamsForEscalations.UsersVerified, teamsForEscalations.Migrate = true, cfg.Teams != "review"
	}
	servicesStep := services.Step{
		PD: pd.New(h), Graph: graphql.New(h, cfg.Site), CloudID: cfg.CloudID,
		// The step compares the plan as it is. A command that runs no
		// check of it, such as plan approve-mappings, hands the setting
		// on as it was typed, so it is put in the check's form here.
		JSMPlan: strings.ToLower(strings.TrimSpace(cfg.JSMPlan)), NotInPlan: servicesNotInPlan, Choices: choices,
	}
	return []engine.Step{
		users.Step{
			PD: pd.New(h), Admin: admin.New(h), Jira: jira.Gateway(h, cfg.CloudID), Ops: operations,
			OrgID: cfg.OrgID, CloudID: cfg.CloudID,
			Provisioning: cfg.UserProvisioning, IncludeStakeholders: stakeholders,
		},
		accountroles.Step{Ops: operations, Assign: cfg.AssignAccountRoles(), UsersVerified: usersVerified},
		teamsStep,
		schedules.Step{
			PolicyTargets: escalations.ScheduleTargets,
			PD:            pd.New(h), Ops: operations, Stage: cfg.Schedules == "stage", Cutover: cutover,
			Auto: cfg.Schedules == "auto", UsersVerified: usersVerified, Enable: enable,
			Owners: owners, Widen: widen, JSMPlan: strings.ToLower(strings.TrimSpace(cfg.JSMPlan)),
		},
		escalations.Step{
			PD: pd.New(h), Ops: operations,
			// A plan that reads PagerDuty alone runs no JSM plan check, so
			// the setting can arrive as the operator typed it.
			JSMPlan:   strings.ToLower(strings.TrimSpace(cfg.JSMPlan)),
			OwnerTeam: cfg.EscalationOwnerTeam,
			// Without a provisioning policy the users step verifies no
			// account, so an escalation has none to notify.
			UsersVerified: usersVerified,
			Teams:         teamsForEscalations,
		},
		servicesStep,
		teamdefaults.Step{Teams: teamsStep, Services: servicesStep},
	}, nil
}
