package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
)

// envPrefix starts every environment variable the CLI reads.
const envPrefix = "JSM_OPS_MIGRATOR"

// Config holds the workspace settings in config.yaml. None of them is secret,
// so the operator can read and edit the file; credentials never go here.
//
// A task that needs another setting adds the field here, with its key in
// configKeys, in the same change.
type Config struct {
	IncludeStakeholders string `mapstructure:"include_stakeholders" yaml:"include_stakeholders,omitempty"`
	UserProvisioning    string `mapstructure:"user_provisioning" yaml:"user_provisioning,omitempty"`
	// Teams holds teams back: review makes the plan only show what it
	// would do for them. Left out, teams are migrated in a plan that
	// verifies users, as users are once a provisioning policy is chosen.
	// TeamDecisions holds the operator's choice for a team the plan does
	// not settle by itself.
	Teams                string `mapstructure:"teams" yaml:"teams,omitempty"`
	TeamDecisions        string `mapstructure:"team_decisions" yaml:"team_decisions,omitempty"`
	Schedules            string `mapstructure:"schedules" yaml:"schedules,omitempty"`
	WidenScheduleWindows string `mapstructure:"widen_schedule_windows" yaml:"widen_schedule_windows,omitempty"`
	ScheduleOwners       string `mapstructure:"schedule_owners" yaml:"schedule_owners,omitempty"`
	// ActivateSchedules are the schedules to enable in the plan being
	// made. It is consent to one plan, so only a flag of that plan sets it.
	ActivateSchedules  string `mapstructure:"activate_schedules" yaml:"activate_schedules,omitempty"`
	Site               string `mapstructure:"site" yaml:"site,omitempty"`
	CloudID            string `mapstructure:"cloud_id" yaml:"cloud_id,omitempty"`
	OrgID              string `mapstructure:"org_id" yaml:"org_id,omitempty"`
	PagerDutySubdomain string `mapstructure:"pagerduty_subdomain" yaml:"pagerduty_subdomain,omitempty"`
	// PagerDutyRegion is where the PagerDuty account is hosted, us or eu. A
	// key works only in its account's region; login finds it and saves it
	// with the key.
	PagerDutyRegion string `mapstructure:"pagerduty_region" yaml:"pagerduty_region,omitempty"`
	// JSMPlan is the site's JSM plan as the operator states it; no API
	// reports it.
	JSMPlan string `mapstructure:"jsm_plan" yaml:"jsm_plan,omitempty"`
	// EscalationOwnerTeam is the Atlassian team that gets the escalation
	// policies PagerDuty lists no team for, where the site cannot hold them
	// as global escalations.
	EscalationOwnerTeam string `mapstructure:"escalation_owner_team" yaml:"escalation_owner_team,omitempty"`
	// AccountRoles says whether the plan proposes role assignments (assign)
	// or only lists who needs a role (report, the default).
	AccountRoles string `mapstructure:"account_roles" yaml:"account_roles,omitempty"`
	// The operator's choices about services, which the plan cannot make:
	// the owner team of a service that has several, and the services to
	// leave out or to create as services of their own, under which name.
	ServiceOwners   string `mapstructure:"service_owners" yaml:"service_owners,omitempty"`
	ExcludeServices string `mapstructure:"exclude_services" yaml:"exclude_services,omitempty"`
	DeferServices   string `mapstructure:"defer_services" yaml:"defer_services,omitempty"`
	CreateServices  string `mapstructure:"create_services" yaml:"create_services,omitempty"`
}

const activateSchedulesKey = "activate_schedules"

type configKey struct{ key, flag, usage string }

// configKeys bind each setting to JSM_OPS_MIGRATOR_<KEY> and to a flag.
var configKeys = []configKey{
	{"include_stakeholders", "include-stakeholders", "comma-separated PagerDuty stakeholder IDs to review for standard JSM user access"},
	{"user_provisioning", "user-provisioning", "identity provisioning policy: non-scim or scim (default: users and teams are for review only)"},
	{"teams", "teams", "team migration: review to only show what would be done (default: migrate teams in a plan that verifies users)"},
	{"team_decisions", "team-decisions", "comma-separated choices for PagerDuty teams: <team ID>=create, =skip or =<Atlassian team ID>"},
	{"schedules", "schedules", "auto to stage and then verify each schedule as far as it is ready, review to only preview, stage disabled, verify staged timelines, or activate matching schedules (default: auto, which only previews without a user provisioning policy)"},
	{"widen_schedule_windows", "widen-schedule-windows", "comma-separated PagerDuty schedule IDs whose listed same-hour windows may widen to the full hour"},
	{activateSchedulesKey, "activate-schedules", "in the default schedule mode: comma-separated PagerDuty schedule IDs to enable in this plan if their live timelines match (a flag only; never saved)"},
	{"schedule_owners", "schedule-owners", "comma-separated SCHEDULE=TEAM pairs of PagerDuty IDs for shared or teamless schedules"},
	{"site", "site", "Atlassian site, for example acme.atlassian.net (overrides the workspace config)"},
	{"cloud_id", "cloud-id", "cloudId of the site (overrides the workspace config)"},
	{"org_id", "org-id", "Atlassian organization ID (overrides the workspace config)"},
	{"pagerduty_subdomain", "pagerduty-subdomain", "PagerDuty subdomain (overrides the workspace config)"},
	{"pagerduty_region", "pagerduty-region", "where the PagerDuty account is hosted: us or eu (overrides the workspace config; login finds it when not given)"},
	{"jsm_plan", "jsm-plan", "the site's JSM plan: free, standard, premium or enterprise (overrides the workspace config)"},
	{"escalation_owner_team", "escalation-owner-team", "ID of the Atlassian team that gets the escalation policies PagerDuty lists no team for, where they cannot be global escalations"},
	{"account_roles", "account-roles", "what the plan does about account roles: report who needs the Admin role, or assign it (default: report)"},
	{"service_owners", "service-owners", "comma-separated SERVICE=TEAM pairs of PagerDuty IDs: the owner team of each service that has several teams"},
	{"exclude_services", "exclude-services", "comma-separated PagerDuty service IDs that are not migrated"},
	{"defer_services", "defer-services", "comma-separated PagerDuty service IDs to leave for a later plan"},
	{"create_services", "create-services", "comma-separated PagerDuty service IDs, each alone or as ID=NAME: services to create and not to link by their name, under NAME"},
}

// loadConfig resolves the settings: the file, then the environment, then the
// flags, later sources winning. An unknown key in the file is an error, so a
// typo is never silently ignored.
func loadConfig(ws *store.Workspace, flags *pflag.FlagSet) (Config, error) {
	// One viper instance per call, never the global one, so in-process runs
	// never see each other's settings.
	v := viper.New()
	v.SetConfigType("yaml")
	// The file goes through LoadConfigFile, so a site saved without its
	// cloudId is dropped here too.
	saved, err := LoadConfigFile(ws)
	if err != nil {
		return Config{}, err
	}
	data, err := yaml.Marshal(saved)
	if err != nil {
		return Config{}, err
	}
	if err := v.ReadConfig(bytes.NewReader(data)); err != nil {
		return Config{}, fmt.Errorf("reading %s: %w", ws.ConfigPath(), err)
	}
	for _, k := range configKeys {
		if err := v.BindEnv(k.key, envPrefix+"_"+strings.ToUpper(k.key)); err != nil {
			return Config{}, err
		}
		if f := flags.Lookup(k.flag); f != nil {
			if err := v.BindPFlag(k.key, f); err != nil {
				return Config{}, err
			}
		}
	}
	var c Config
	if err := v.UnmarshalExact(&c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", ws.ConfigPath(), err)
	}
	switch c.UserProvisioning {
	case "", "non-scim", "scim":
	default:
		return Config{}, errors.New("user-provisioning must be non-scim or scim")
	}
	switch c.AccountRoles {
	case "", accountRolesReport, accountRolesAssign:
	default:
		return Config{}, errors.New("account-roles must be report or assign")
	}
	switch c.Schedules {
	case "", "review", "auto", "stage", "verify", "activate":
	default:
		return Config{}, errors.New("schedules must be auto, review, stage, verify or activate")
	}
	// Only a setting nobody gave is the default. A blank one is what a plan
	// made before schedules advanced on their own recorded, and a plan
	// repeated from it passes that on as a flag: it stays a review.
	if !v.IsSet("schedules") {
		c.Schedules = "auto"
	}
	// The environment and config.yaml outlive the plan the operator
	// reviewed, and would enable the same schedules in every later one.
	if f := flags.Lookup("activate-schedules"); c.ActivateSchedules != "" && (f == nil || !f.Changed) {
		return Config{}, errors.New("activate-schedules is consent to one plan: give it as a flag of plan, not in config.yaml or the environment")
	}
	// The activate mode enables every schedule that matches. A list beside
	// it reads as a narrower request, which that mode would not honour.
	// An empty list is refused too: a script that passes the IDs it found
	// passes none when it found none, and would enable them all.
	if f := flags.Lookup("activate-schedules"); c.Schedules == "activate" && (c.ActivateSchedules != "" || f != nil && f.Changed) {
		return Config{}, errors.New("activate-schedules names the schedules to enable, and schedules is activate, which enables every matching schedule: plan with --schedules auto to enable only the named ones, or without --activate-schedules")
	}
	switch c.Teams {
	case "", "migrate", "review":
	default:
		return Config{}, errors.New("the teams setting takes review to hold teams back, or is left out to migrate them")
	}
	return c, nil
}

// givenSettings are the settings this run sets with a flag or an environment
// variable, as opposed to the saved ones. An empty variable counts as unset,
// as it does in loadConfig.
func givenSettings(flags *pflag.FlagSet) map[string]bool {
	out := map[string]bool{}
	for _, k := range configKeys {
		if os.Getenv(envPrefix+"_"+strings.ToUpper(k.key)) != "" {
			out[k.key] = true
		}
		if f := flags.Lookup(k.flag); f != nil && f.Changed {
			out[k.key] = true
		}
	}
	return out
}

// flaggedSettings are the settings this run sets with a flag: what the
// operator said on this very command, which the environment and the saved
// settings are not.
func flaggedSettings(flags *pflag.FlagSet) map[string]bool {
	out := map[string]bool{}
	for _, k := range configKeys {
		if f := flags.Lookup(k.flag); f != nil && f.Changed {
			out[k.key] = true
		}
	}
	return out
}

// What account_roles can say.
const (
	accountRolesReport = "report"
	accountRolesAssign = "assign"
)

// AssignAccountRoles reports whether the operator asked for the plan to
// propose role assignments.
func (c Config) AssignAccountRoles() bool { return c.AccountRoles == accountRolesAssign }

// PagerDuty regions, as pagerduty_region names them.
const (
	regionUS = "us"
	regionEU = "eu"
)

// pagerDutyRegion checks a pagerduty_region value and returns it in the form
// the clients take. Empty means us, PagerDuty's default.
func pagerDutyRegion(v string) (string, error) {
	switch r := strings.ToLower(strings.TrimSpace(v)); r {
	case "", regionUS:
		return regionUS, nil
	case regionEU:
		return regionEU, nil
	}
	return "", fmt.Errorf("pagerduty_region %q: want %s or %s", v, regionUS, regionEU)
}

func otherRegion(r string) string {
	if r == regionEU {
		return regionUS
	}
	return regionEU
}

// LoadConfigFile returns only what config.yaml holds, without environment or
// flag overrides, for code that changes a setting and saves the file back.
//
// login saves a site only after it gave its cloudId, and saves both together.
// A site without one was never checked (typed into the file, or saved by an
// earlier version), so it counts as not saved: the menu does not show it and
// plan does not use it. The next save leaves it out of the file.
func LoadConfigFile(ws *store.Workspace) (Config, error) {
	data, err := os.ReadFile(ws.ConfigPath())
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, err
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("%s: %w", ws.ConfigPath(), err)
	}
	// A blank mode decodes like a missing one, which now means auto: a file
	// that asks for no schedule mode would have its schedules staged. Only
	// the operator knows which of the two was meant.
	var given map[string]any
	if err := yaml.Unmarshal(data, &given); err == nil {
		if mode, ok := given["schedules"]; ok && (mode == nil || mode == "") {
			return Config{}, fmt.Errorf("%s: schedules is blank: write \"schedules: review\" to only preview schedules, or remove the line for the default, auto", ws.ConfigPath())
		}
	}
	if c.CloudID == "" {
		c.Site = ""
	}
	return c, nil
}

// SaveConfig writes c to config.yaml atomically with mode 0600. It writes only
// the given values, never the current run's environment or flag overrides.
func SaveConfig(ws *store.Workspace, c Config) error {
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return ws.WriteFileAtomic(store.ConfigFile, data)
}
