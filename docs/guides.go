// Package docs embeds the operator guides so the CLI ships the documentation for its version.
package docs

import _ "embed"

//go:embed domains/README.md
var Domains string

//go:embed domains/users.md
var Users string

//go:embed domains/teams.md
var Teams string

//go:embed domains/escalation-policies.md
var EscalationPolicies string

//go:embed domains/user-notifications.md
var UserNotifications string

//go:embed domains/account-roles.md
var AccountRoles string

//go:embed domains/services.md
var Services string

//go:embed domains/schedules.md
var Schedules string

//go:embed commands.md
var Commands string

//go:embed review-user-mappings.md
var ReviewUserMappings string
