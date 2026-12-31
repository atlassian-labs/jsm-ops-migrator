# jsm-ops-migrator

[![Atlassian license](https://img.shields.io/badge/license-Apache%202.0-blue.svg?style=flat-square)](LICENSE) [![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg?style=flat-square)](CONTRIBUTING.md)

jsm-ops-migrator is a command-line tool that moves a PagerDuty on-call setup to [Jira Service Management Operations](https://www.atlassian.com/software/jira/service-management) through public, documented APIs.

Users are the first supported migration domain. The CLI matches PagerDuty users to Atlassian accounts and shows an org admin which logins already have access to the destination site. The admin can review mappings only, leave provisioning to an identity provider, or approve emailed invitations for JSM access.

Teams are the second domain. Teams follow the users: once a provisioning policy is chosen, the plan creates the missing Atlassian teams, adds the members whose accounts the same run verifies and turns on Operations for each team. Without a policy the plan only lists what it would do, and `--teams review` holds teams back while users are provisioned.

With a user provisioning policy, the CLI can create JSM escalations that notify verified users and active schedules. After a schedule is enabled and verified, run a fresh plan to verify live coverage before creating dependent policies. A policy goes to its mapped team, a global escalation or a team you choose. The plan explains any policy that needs manual setup. See [Escalation policies](docs/domains/escalation-policies.md).

Once user access is verified, an admin can migrate contact methods and review when responders will be notified. On paid JSM tiers, the admin can stage rules disabled, edit them in JSM and choose when to activate them. On Free, the admin can preview and apply changes to the existing on-call handoff rules.

Services come next. The CLI plans a JSM service for each PagerDuty service: it links the ones the site already has, and `apply` creates the others once the admin has reviewed the plan. A service is created with its PagerDuty team as its owner, so one whose team is not migrated yet waits for a later plan.

> **Status:** early development. Install from source or try an [unsigned development snapshot](docs/releases.md). The project follows [semantic versioning](https://semver.org/) and stays below 1.0 while it is in Labs.

## Start a migration

From a source checkout, install once with the Go version listed in [go.mod](go.mod).
Repeat this step only when you want to pick up source changes.

```sh
go install ./cmd/jsm-ops-migrator
```

With Go's binary directory on your `PATH`, run the installed command from any directory.
Keep the same workspace when returning to a migration.

```sh
export JSM_OPS_MIGRATOR_WORKSPACE="$HOME/jsm-migration"
jsm-ops-migrator login
jsm-ops-migrator plan
```

With the default settings, the plan is review-only for users, teams and escalation policies. It still proposes JSM services, which `apply` creates: one for each PagerDuty service that has no team. A service that has a team waits until that team is migrated. In a terminal, `plan` ends in the review of that plan: read it there, decide its user mappings and accept its warnings, without opening a file. `jsm-ops-migrator review` opens the same screen again. To provision users, choose a provisioning policy, generate the plan with that policy, and review its user mappings before applying. Without a terminal, the plan's files are in the directory `plan` prints. Use a separate workspace for each source account and destination.

Read the guides offline with `jsm-ops-migrator docs`. For example, `jsm-ops-migrator docs users` explains user mapping and provisioning. These commands work before login.

| What do you want to do? | Guide |
| --- | --- |
| Sign in, build a plan, approve mappings, apply changes, pause or resume | [Command reference](docs/commands.md) |
| Check coverage for users, teams, schedules, escalation policies, services, and user notifications (contact methods and rules) | [Migration domains](docs/domains/README.md) |
| Understand how a user's login, role, target access and seat requirement affect the plan | [How users migrate](docs/domains/users.md) |
| See what each PagerDuty role becomes, and report or assign the Admin role | [Account roles](docs/domains/account-roles.md) |
| Create or link teams, choose the Atlassian team for each PagerDuty team, add members and turn on Operations | [How teams migrate](docs/domains/teams.md) |
| Create JSM escalations from PagerDuty escalation policies, and see why a policy is left for manual setup | [How escalation policies migrate](docs/domains/escalation-policies.md) |
| See how a PagerDuty service becomes a JSM service, name its owner team and learn what stays in PagerDuty | [Services](docs/domains/services.md) |
| Migrate contact methods, stage notification rules and activate delivery | [User notifications](docs/domains/user-notifications.md) |
| Review user mappings in the terminal or in the review CSV, and verify the approval receipt | [Review and approve user mappings](docs/review-user-mappings.md) |

In a terminal, each check and result has a mark and a color beside its status, a spinner shows that checks and reads are under way, with the step that is reading and how much it has read, and `apply` draws a bar for each step. An error is marked the same way, and a command that worked ends with the next step to run. The words are the same everywhere: a pipe, a file and `--non-interactive` get them as plain lines, and `--output json` gets one JSON document. `--no-color` or a `NO_COLOR` environment variable keeps the marks and drops the colors. Set `ACCESSIBLE=1` for a screen reader: prompts are then asked one line at a time, and nothing is redrawn.

## Tests

`go test ./...` runs the tests. On every pull request, every push to `main` and nightly, CI builds and
tests the CLI on Linux, macOS and Windows, cross-builds the six release targets, and runs the race
detector, the fuzz targets, the linter, vulnerability and license checks, and a scan of the test data.

## Contributions

Contributions to jsm-ops-migrator are welcome! Please see [CONTRIBUTING.md](CONTRIBUTING.md) for details.

## License

Copyright (c) 2026 Atlassian US., Inc.
Apache 2.0 licensed, see [LICENSE](LICENSE) file.

<br/>

[![With ❤️ from Atlassian](https://raw.githubusercontent.com/atlassian-internal/oss-assets/master/banner-cheers.png)](https://www.atlassian.com)
