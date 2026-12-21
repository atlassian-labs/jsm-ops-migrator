# Migration domains

Use this table to decide what you can move with this build. A full plan covers the migration steps implemented in the CLI. The `plan --only` flag selects which system to read.

To read a domain guide in your terminal, run `jsm-ops-migrator docs users`, `jsm-ops-migrator docs account-roles`, `jsm-ops-migrator docs teams`, `jsm-ops-migrator docs escalation-policies`, `jsm-ops-migrator docs services`, `jsm-ops-migrator docs schedules` or `jsm-ops-migrator docs user-notifications`. Run `jsm-ops-migrator docs --help` to list all available guides.

| Domain | What the CLI does today |
| --- | --- |
| [Users](users.md) | Reads PagerDuty users, proposes identity mappings and exports them for approval. With a provisioning policy, it can verify existing JSM access or send approved invitations and check Operations readiness. |
| [Account roles](account-roles.md) | Reports which PagerDuty roles need more than the User role in JSM Operations. With `--account-roles assign`, it gives the Admin role to each PagerDuty Account Owner and Global Admin whose account an earlier run verified. |
| [Teams](teams.md) | Reads PagerDuty teams and members and proposes an Atlassian team for each. With a user provisioning policy, it creates or links teams, adds verified members and turns on Operations. The default schedule and escalation of a new team are left as Operations creates them. |
| [Schedules](schedules.md) | Preview one year of coverage for layer-based (v2) and shift-based (v3) PagerDuty schedules. With `--schedules stage`, create eligible schedules disabled, then add rotations and overrides. Verify live base and final coverage before enabling a staged schedule with a separate activation plan. |
| [Escalation policies](escalation-policies.md) | Reads PagerDuty escalation policies and proposes one JSM escalation for each. With a user provisioning policy, it creates the escalations whose rules notify only users the run verifies. A policy with a PagerDuty team goes to the Atlassian team the same plan creates or links for that team, and one without a team becomes a global escalation or goes to a team you name. A policy with a schedule target or another part JSM cannot hold is reported with the reason and left for manual setup. So is a policy whose team the plan does not migrate. |
| [Services](services.md) | Reads PagerDuty services and proposes a JSM service for each: created as a Software Service of Tier 3, or linked to the one the site already has. `apply` creates them and sets the owner team of each service whose team an earlier run migrated and that has Operations. A service that has a PagerDuty team waits for that run, so it takes a second plan. Services need no user provisioning policy. |
| [User notifications](user-notifications.md) | Create or reuse contacts for verified users. On paid tiers, stage urgency and handoff rules disabled, then activate the reviewed settings. On Free, preview and update the existing Schedule Start and Schedule End rules at activation. |

Integrations, alert and notification policies, maintenance windows, routing rules, and alert and incident history are outside the migration scope. Account for these separately when planning your move.
