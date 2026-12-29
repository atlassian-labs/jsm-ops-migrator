package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
)

type globalFlags struct {
	workspace      string
	nonInteractive bool
	output         string
	logLevel       string
	noColor        bool
}

// LoginFlags are the login command's own flags.
type LoginFlags struct {
	Clear bool
	// Stdin reads the credentials as NAME=value lines from standard input.
	Stdin bool
}

// PlanFlags are the plan command's own flags.
type PlanFlags struct {
	ReviewDefaults    bool
	Only              string
	Contacts          bool
	NotificationRules bool
	ActivateRules     bool
}

func (f PlanFlags) contactDomainFlag() string {
	switch {
	case f.Contacts:
		return "--contacts"
	case f.NotificationRules:
		return "--notification-rules"
	case f.ActivateRules:
		return "--activate-notification-rules"
	default:
		return ""
	}
}

// ApplyFlags are the apply command's own flags.
type ApplyFlags struct {
	// Version pins the latest plan and confirms it when apply cannot prompt.
	Version int
	// AcceptFile overrides the acceptance file in the latest plan's directory.
	AcceptFile string
}

// PauseFlags are the pause command's own flags.
type PauseFlags struct{}

// ResumeFlags are the resume command's own flags.
type ResumeFlags struct{ SkipCreates, SkipVerifies []string }

// bodies are the command implementations. Login and pre-flight replaces login,
// and the Run engine replaces the others; tests substitute their own.
type bodies struct {
	login  func(ctx context.Context, env *Env, f LoginFlags) error
	plan   func(ctx context.Context, env *Env, f PlanFlags) error
	review func(ctx context.Context, env *Env, f ReviewFlags) error
	apply  func(ctx context.Context, env *Env, f ApplyFlags) error
	pause  func(ctx context.Context, env *Env, f PauseFlags) error
	resume func(ctx context.Context, env *Env, f ResumeFlags) error
}

func defaultBodies() bodies {
	return bodies{login: runLogin, plan: runPlan, review: runReview, apply: runApply, pause: runPause, resume: runResume}
}

var (
	outputValues   = []string{string(OutputText), string(OutputJSON)}
	logLevelValues = []string{"debug", "info", "warn", "error"}
	onlyValues     = []string{"", "pagerduty", "jsm"}
)

func (r *runner) newRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "jsm-ops-migrator",
		Short: "Migrate a PagerDuty configuration into JSM Operations",
		Long: "Migrate a PagerDuty configuration into JSM Operations.\n\n" +
			"Run jsm-ops-migrator without a command to choose from a menu. Your files are kept in\n" +
			"~/jsm-ops-migrator unless you give another folder with --workspace.\n\n" +
			"Start with login, then plan. In a terminal, plan ends in the review of what it\n" +
			"planned: read the plan there, decide its user mappings and accept its warnings,\n" +
			"then confirm the run with apply. Without a terminal, the plan's review files and\n" +
			"plan approve-mappings do the same.",
		SilenceErrors: true,
		SilenceUsage:  true,
		// Without a command: the menu in a terminal, the help everywhere else,
		// so scripts and CI never wait for input.
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !r.interactive() || r.global.output == string(OutputJSON) {
				return cmd.Help()
			}
			r.wantMenu = true
			r.flags = cmd.Flags()
			return nil
		},
		// No Args here: cobra's default check for the root is what reports an
		// unknown command instead of printing the help.
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
		PersistentPreRunE: func(*cobra.Command, []string) error {
			if err := oneOf("--output", r.global.output, outputValues); err != nil {
				return err
			}
			return oneOf("--log-level", r.global.logLevel, logLevelValues)
		},
	}

	pf := root.PersistentFlags()
	pf.StringVar(&r.global.workspace, "workspace", "", "folder for your files (default: $JSM_OPS_MIGRATOR_WORKSPACE, then ~/jsm-ops-migrator)")
	pf.BoolVar(&r.global.nonInteractive, "non-interactive", false, "never prompt; take every answer from flags or environment variables")
	pf.StringVar(&r.global.output, "output", string(OutputText), "output format: text or json")
	pf.StringVar(&r.global.logLevel, "log-level", "warn", "log level: debug, info, warn or error")
	pf.BoolVar(&r.global.noColor, "no-color", false, "disable colored output (also off when NO_COLOR is set)")
	for _, k := range configKeys {
		// Consent to one plan is a flag of plan alone. A flag of the root
		// would be given again to every command the menu or a review runs.
		if k.key == activateSchedulesKey {
			continue
		}
		pf.String(k.flag, "", k.usage)
	}

	login := &cobra.Command{
		Use:   "login",
		Short: "Store the credentials and the site and organization to migrate into",
		Long: "Store the credentials and the site and organization to migrate into.\n\n" +
			"In a terminal, login asks for each credential with a masked prompt. Scripts set\n" +
			"them in the environment, or pipe them as NAME=value lines with --stdin:\n\n" +
			envVarHelp() + "\n\n" +
			"Each credential is checked before it is stored in the OS keychain. On a machine\n" +
			"without one, the workspace is protected by a passphrase (" + PassphraseEnvVar + ")\n" +
			"and the credentials are kept in an encrypted file. Login also discovers the\n" +
			"PagerDuty region and the site's cloud ID. Use --clear to remove stored credentials.",
		Example: "  jsm-ops-migrator login --site example.atlassian.net",
		Args:    cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error {
			if r.login.Clear && r.login.Stdin {
				return errors.New("--clear and --stdin cannot be used together")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			spec := specLogin
			if r.login.Clear {
				spec = specLoginClear
			}
			return r.wrap(spec, func(ctx context.Context, env *Env) error {
				return r.bodies.login(ctx, env, r.login)
			})(cmd, args)
		},
	}
	login.Flags().BoolVar(&r.login.Clear, "clear", false, "remove the stored credentials")
	login.Flags().BoolVar(&r.login.Stdin, "stdin", false, "read the credentials as NAME=value lines from standard input")

	plan := &cobra.Command{
		Use:   "plan",
		Short: "Read PagerDuty and JSM and save a migration plan for review",
		Long: "Read both accounts and save a plan of the proposed actions. Planning makes no\n" +
			"changes to either account.\n\n" +
			"In a terminal, plan ends in the review of the plan it made: read it there, decide\n" +
			"its user mappings and accept its warnings. See review. The plan's files are under\n" +
			"artifacts/plans/v<N>/ for everything else: plan.md for actions, risk-queue.md for\n" +
			"blockers and warnings, and mapping.csv for user decisions without a terminal.\n\n" +
			"By default, users and teams are for review only. Choose --user-provisioning scim for\n" +
			"access managed by an identity provider, or non-scim to propose direct invitations.\n" +
			"Services are planned whatever the policy, and apply creates the ones the plan proposes\n" +
			"to create.\n" +
			"Use --only to refresh one side when the workspace has a compatible read of the other.",
		Example: "  jsm-ops-migrator plan\n  jsm-ops-migrator plan --only jsm",
		Args:    cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error {
			return oneOf("--only", r.plan.Only, onlyValues)
		},
		RunE: r.wrap(specPlan, func(ctx context.Context, env *Env) error {
			// A plan of the contacts or of the notification rules has no
			// schedules step, so nothing would say the choice went unused.
			if kind := r.plan.contactDomainFlag(); env.Config.ActivateSchedules != "" && kind != "" {
				return fmt.Errorf("--activate-schedules applies to a plan of the migration: plan without %s to enable schedules", kind)
			}
			return r.bodies.plan(ctx, env, r.plan)
		}),
	}
	plan.Flags().BoolVar(&r.plan.Contacts, "contacts", false, "plan contact creation and preview notification rules for users with verified mappings")
	plan.Flags().StringVar(&r.plan.Only, "only", "", "re-read just one side: pagerduty or jsm")
	plan.Flags().BoolVar(&r.plan.ReviewDefaults, "review-defaults", false, "choose and confirm team default replacements for this full plan in a terminal")
	plan.MarkFlagsMutuallyExclusive("review-defaults", "only")
	for _, k := range configKeys {
		if k.key == activateSchedulesKey {
			plan.Flags().String(k.flag, "", k.usage)
		}
	}

	plan.Flags().BoolVar(&r.plan.NotificationRules, "notification-rules", false, "plan disabled notification rules for previously mapped contacts")
	plan.Flags().BoolVar(&r.plan.ActivateRules, "activate-notification-rules", false, "review activation of previously staged notification rules")
	plan.MarkFlagsMutuallyExclusive("contacts", "notification-rules", "activate-notification-rules", "review-defaults")

	var mappingFile string
	var version int
	approve := &cobra.Command{
		Use:   "approve-mappings",
		Short: "Record reviewed user mappings for the latest plan",
		Long: "Edit review_decision for every user in the latest plan's mapping.csv.\n" +
			"Run this command as an active organization admin to record the decisions\n" +
			"in mapping-approval.json beside the plan. Apply executes the approved actions.",
		Example: "  jsm-ops-migrator plan approve-mappings",
		Args:    cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("version") && version < 1 {
				return errors.New("--version must be a positive plan version")
			}
			if cmd.Flags().Changed("csv") && mappingFile == "" {
				return errors.New("--csv requires a file path")
			}
			return nil
		},
		RunE: r.wrap(commandSpec{name: "approve-mappings", lock: true}, func(ctx context.Context, env *Env) error {
			return runApproveMappings(ctx, env, version, mappingFile)
		}),
	}
	approve.Flags().IntVar(&version, "version", 0, "require this version to be the latest plan in the workspace")
	approve.Flags().StringVar(&mappingFile, "csv", "", "reviewed CSV to import (default: the latest plan's mapping.csv)")
	reviewMappings := &cobra.Command{
		Use:   "review-mappings",
		Short: "Review the latest plan's user mappings in the terminal and approve them",
		Long: "Review the latest plan's user mappings in the terminal and approve them.\n\n" +
			"The command opens review on the plan's users, the last section of that screen.\n" +
			"The review lists every PagerDuty user with the proposed action and its reason. For a\n" +
			"login email that matched more than one directory record, it shows each record for you\n" +
			"to choose from. Saving records your decisions for this plan version in the workspace,\n" +
			"as plan approve-mappings does for a reviewed CSV, and changes nothing in Atlassian.\n" +
			"Without a terminal, edit mapping.csv and run plan approve-mappings.",
		Args: cobra.NoArgs,
		RunE: r.wrap(specReviewMappings, func(ctx context.Context, env *Env) error {
			return runReviewMappings(ctx, env)
		}),
	}
	var teamsImport, teamsExport string
	reviewTeams := &cobra.Command{
		Use:   "review-teams",
		Short: "Choose the Atlassian team for each PagerDuty team of the latest plan",
		Long: "Choose the Atlassian team for each PagerDuty team of the latest plan.\n\n" +
			"The review lists every PagerDuty team with what the plan proposes. For each team you\n" +
			"can accept the proposal, link the team to an existing Atlassian team from a list, create\n" +
			"a new team even though the name is taken, or leave the team out. Saving writes the\n" +
			"choices to team_decisions in config.yaml and builds a new plan that follows them. It\n" +
			"changes nothing in Atlassian. The plan is built with this command's settings: pass\n" +
			"the flags you pass to plan, such as --user-provisioning, or keep them in config.yaml.\n\n" +
			"Without a terminal, write the teams to a CSV with --export, fill in its decision\n" +
			"column and read it back with --csv. With --output json the choices are saved and no\n" +
			"plan is built.",
		Example: "  jsm-ops-migrator plan review-teams\n" +
			"  jsm-ops-migrator plan review-teams --user-provisioning scim\n" +
			"  jsm-ops-migrator plan review-teams --export teams.csv\n" +
			"  jsm-ops-migrator plan review-teams --csv teams.csv",
		Args: cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			switch {
			case cmd.Flags().Changed("csv") && teamsImport == "":
				return errors.New("--csv requires a file path")
			case cmd.Flags().Changed("export") && teamsExport == "":
				return errors.New("--export requires a file path")
			case teamsImport != "" && teamsExport != "":
				return errors.New("--csv and --export cannot be used together")
			}
			return nil
		},
		RunE: r.wrap(specReviewTeams, func(ctx context.Context, env *Env) error {
			replan, err := runReviewTeams(ctx, env, teamsImport, teamsExport)
			if err != nil || !replan {
				return err
			}
			if err := r.bodies.plan(ctx, env, PlanFlags{}); err != nil {
				return err
			}
			// The new plan's state names the next step, as after plan.
			r.ownNext = false
			return nil
		}),
	}
	reviewTeams.Flags().StringVar(&teamsImport, "csv", "", "reviewed CSV to read the choices from")
	reviewTeams.Flags().StringVar(&teamsExport, "export", "", "write the teams and their proposals to this CSV, to fill in")
	plan.AddCommand(approve, reviewMappings, reviewTeams)

	review := &cobra.Command{
		Use:   "review",
		Short: "Read a plan in the terminal, decide its user mappings and accept its warnings",
		Long: "Review the latest plan in the terminal, without opening its review files.\n\n" +
			"The front page says what stands between the plan and apply, and Enter on a line\n" +
			"opens what clears it. Three lists follow: every item in the order apply takes\n" +
			"them, with what it does, what it sends and what it waits for; every message, the\n" +
			"most urgent first; and what changed since the version before. Press d to read\n" +
			"the entry under the cursor in full. A plan with user mappings has them as its\n" +
			"last section: decide them there and save, as an active organization admin.\n" +
			"Accept a warning among the messages with a and a reason: apply reads it from\n" +
			"the plan's acceptance file and does not ask again. Saving changes only the\n" +
			"workspace.\n\n" +
			"Once nothing stands before apply, Enter on its line leaves the review for apply,\n" +
			"which asks before the first call. Press r on the front page to plan again: a form\n" +
			"asks who grants JSM access, which stakeholders to include, which side to read and\n" +
			"whether to plan the migration or the users' contacts, as plan's flags do.\n\n" +
			"Review does not upgrade a workspace that an earlier jsm-ops-migrator wrote\n" +
			"last. Use --version to open another plan version than the one shown last.\n" +
			"Decisions are taken only for the plan apply would run next: an earlier version\n" +
			"shows what it held. The command needs a terminal: without one, read the review\n" +
			"files under artifacts/plans/v<N>/ and record the user mappings with plan\n" +
			"approve-mappings.",
		Example: "  jsm-ops-migrator review\n  jsm-ops-migrator review --version 2",
		Args:    cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("version") && r.review.Version < 1 {
				return errors.New("--version must be a positive plan version")
			}
			return nil
		},
		RunE: r.wrap(specReview, func(ctx context.Context, env *Env) error {
			return r.bodies.review(ctx, env, r.review)
		}),
	}
	review.Flags().IntVar(&r.review.Version, "version", 0, "show this plan version (default: the one shown last, as apply takes it)")

	apply := &cobra.Command{
		Use:   "apply",
		Short: "Confirm the latest plan and run its approved actions",
		Long: "Apply the latest unblocked plan after the user mappings have been approved.\n" +
			"Accept its warnings in review, fill in the plan's acceptance-template.yaml, or use\n" +
			"--accept-file for another file.\n" +
			"In a terminal, supply any remaining reasons and confirm the destination.\n" +
			"Without a terminal, confirm the reviewed plan with --version N or --accept-file PATH.\n" +
			"Read artifacts/runs/<run-id>/run.md for results and pending work.",
		Example: "  jsm-ops-migrator apply\n  jsm-ops-migrator apply --non-interactive --version 3",
		Args:    cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("version") && r.apply.Version < 1 {
				return errors.New("--version must be a positive plan version")
			}
			if cmd.Flags().Changed("accept-file") && r.apply.AcceptFile == "" {
				return errors.New("--accept-file requires a file path")
			}
			return nil
		},
		RunE: r.wrap(specApply, func(ctx context.Context, env *Env) error {
			return r.bodies.apply(ctx, env, r.apply)
		}),
	}
	apply.Flags().IntVar(&r.apply.Version, "version", 0, "require this plan version and confirm it when running without a prompt")
	apply.Flags().StringVar(&r.apply.AcceptFile, "accept-file", "",
		"use this acceptance file (default: the latest plan's acceptance-template.yaml)")
	pause := &cobra.Command{
		Use:   "pause",
		Short: "Ask an active apply or resume to pause after its current call",
		Long: "Run pause from another terminal against the same workspace. The active run\n" +
			"finishes its current call and saves progress. Continue it with resume.",
		Example: "  jsm-ops-migrator pause",
		Args:    cobra.NoArgs,
		RunE: r.wrap(specPause, func(ctx context.Context, env *Env) error {
			return r.bodies.pause(ctx, env, r.pause)
		}),
	}
	resume := &cobra.Command{
		Use:   "resume",
		Short: "Continue a paused or interrupted apply",
		Long: "Continue the unfinished run in this workspace with the account that confirmed it.\n" +
			"Resume looks up uncertain creates and retries pending readiness checks.\n" +
			"Use item keys from run.md to skip an eligible create or pending check.",
		Example: "  jsm-ops-migrator resume",
		Args:    cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error {
			if slices.Contains(r.resume.SkipCreates, "") {
				return errors.New("--skip-create requires the item key")
			}
			return nil
		},
		RunE: r.wrap(specResume, func(ctx context.Context, env *Env) error {
			return r.bodies.resume(ctx, env, r.resume)
		}),
	}
	resume.Flags().StringArrayVar(&r.resume.SkipCreates, "skip-create", nil,
		"skip an eligible unsent create, or an attempted create that JSM did not acknowledge, once its lookup allows it (item key, repeatable)")
	resume.Flags().StringArrayVar(&r.resume.SkipVerifies, "skip-verify", nil,
		"decline a pending readiness check (item key, repeatable)")
	root.AddCommand(login, plan, review, apply, pause, resume, r.newDocsCommand())

	return root
}

func oneOf(flag, value string, allowed []string) error {
	if slices.Contains(allowed, value) {
		return nil
	}
	var named []string
	for _, a := range allowed {
		if a != "" {
			named = append(named, a)
		}
	}
	return fmt.Errorf("invalid value %q for %s: want one of %v", value, flag, named)
}

func envVarHelp() string {
	lines := make([]string, len(credentials.Kinds))
	for i, k := range credentials.Kinds {
		lines[i] = fmt.Sprintf("  %-34s %s", k.EnvVar(), k.Label())
	}
	return strings.Join(lines, "\n")
}

func notImplemented(command string) error { return fmt.Errorf("%s is %w", command, ErrNotImplemented) }
