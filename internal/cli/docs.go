package cli

import (
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/atlassian-labs/jsm-ops-migrator/docs"
)

func (r *runner) newDocsCommand() *cobra.Command {
	index := &cobra.Command{
		Use:     "docs",
		Short:   "Read the migration domain guides offline",
		Long:    "Show migration coverage, or choose a topic to read its guide. The guides are bundled with this binary and can be read before login.",
		Example: "  jsm-ops-migrator docs\n  jsm-ops-migrator docs users",
		Args:    cobra.NoArgs,
		RunE:    r.showGuide("domains", docs.Domains),
	}
	for _, guide := range []struct{ name, summary, markdown string }{
		{"users", "Match users, grant access and verify accounts", docs.Users},
		{"teams", "Create or link teams, add members and turn on Operations", docs.Teams},
		{"escalation-policies", "Create escalations from policies and resolve what is not migrated", docs.EscalationPolicies},
		{"user-notifications", "Migrate contact methods, stage rules and activate notifications", docs.UserNotifications},
		{"schedules", "Preview on-call coverage and stage schedules", docs.Schedules},
		{"services", "Plan services, choose their owners and create them", docs.Services},
		{"account-roles", "Report or assign the Admin role for PagerDuty admins", docs.AccountRoles},
		{"commands", "Look up migration commands and flags", docs.Commands},
		{"review-user-mappings", "Review the mapping CSV and check the approval receipt", docs.ReviewUserMappings},
	} {
		index.AddCommand(&cobra.Command{
			Use:   guide.name,
			Short: guide.summary,
			Args:  cobra.NoArgs,
			RunE:  r.showGuide(guide.name, guide.markdown),
		})
	}
	return index
}

func (r *runner) showGuide(topic, source string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		r.started = true
		// Embedded Markdown inherits the build checkout's line endings.
		markdown := strings.ReplaceAll(source, "\r\n", "\n")
		if r.global.output == string(OutputJSON) {
			return writeJSON(cmd.OutOrStdout(), map[string]string{"topic": topic, "markdown": markdown})
		}
		_, err := io.WriteString(cmd.OutOrStdout(), markdown)
		return err
	}
}
