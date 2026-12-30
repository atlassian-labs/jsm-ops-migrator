# Migration domains

Use this table to decide what you can move with this build. A full plan covers the migration steps implemented in the CLI. The `plan --only` flag selects which system to read.

To read a domain guide in your terminal, run `jsm-ops-migrator docs users`, `jsm-ops-migrator docs account-roles`, `jsm-ops-migrator docs teams`, `jsm-ops-migrator docs escalation-policies`, `jsm-ops-migrator docs services`, `jsm-ops-migrator docs schedules` or `jsm-ops-migrator docs user-notifications`. Run `jsm-ops-migrator docs --help` to list all available guides.

| Domain | What the CLI does today |
| --- | --- |
| [Users](users.md) | Reads PagerDuty users, proposes identity mappings and exports them for approval. With a provisioning policy, it can verify existing JSM access or send approved invitations and check Operations readiness. |
| [Account roles](account-roles.md) | Reports which PagerDuty roles need more than the User role in JSM Operations. With `--account-roles assign`, it gives the Admin role to each PagerDuty Account Owner and Global Admin whose account an earlier run verified. |
| [Teams](teams.md) | Reads PagerDuty teams and members and proposes an Atlassian team for each. With a user provisioning policy, it creates or links teams, adds verified members and turns on Operations. The default schedule and escalation of a new team are left as Operations creates them. |
| [Schedules](schedules.md) | Preview one year of v2 and v3 coverage. With a user provisioning policy, each plan stages eligible schedules disabled with rotations and future overrides, then verifies each fully staged one, and enables only the schedules you choose. Activation checks projected coverage, enables the schedule, then writes any ongoing overrides and verifies both timelines. Keep routing on PagerDuty until the enabled schedule passes live verification. Review dependent policies in a fresh plan. `--schedules stage`, `verify` and `activate` run one pass for every schedule. |
| [Escalation policies](escalation-policies.md) | With a user provisioning policy, create one escalation per eligible policy. Rules can notify verified users and previously activated schedules that pass a fresh timeline check. A policy goes to its mapped team, a global escalation or a team you choose. Unsupported policies and those with missing recipients or teams stay manual. |
| [Services](services.md) | Reads PagerDuty services and proposes a JSM service for each: created as a Software Service of Tier 3, or linked to the one the site already has. `apply` creates them and sets the owner team of each service whose team an earlier run migrated and that has Operations. A service that has a PagerDuty team waits for that run, so it takes a second plan. Services need no user provisioning policy. |
| [User notifications](user-notifications.md) | Create or reuse contacts for verified users. On paid tiers, stage urgency and handoff rules disabled, then activate the reviewed settings. On Free, preview and update the existing Schedule Start and Schedule End rules at activation. |

Integrations, alert and notification policies, maintenance windows, routing rules, and alert and incident history are outside the migration scope. Account for these separately when planning your move.

One [optional cleanup](escalation-policies.md#review-the-team-default) can change where an existing default routing rule sends alerts. The CLI creates no routing rules.
