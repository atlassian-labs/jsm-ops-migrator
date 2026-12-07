# Migration domains

Use this table to decide what you can move with this build. A full plan covers the migration steps implemented in the CLI. The `plan --only` flag selects which system to read.

To read a domain guide in your terminal, run `jsm-ops-migrator docs users`, `jsm-ops-migrator docs account-roles` or `jsm-ops-migrator docs user-notifications`. Run `jsm-ops-migrator docs --help` to list all available guides.

| Domain | What the CLI does today |
| --- | --- |
| [Users](users.md) | Reads PagerDuty users, proposes identity mappings and exports them for approval. With a provisioning policy, it can verify existing JSM access or send approved invitations and check Operations readiness. |
| [Account roles](account-roles.md) | Reports which PagerDuty roles need more than the User role in JSM Operations. With `--account-roles assign`, it gives the Admin role to each PagerDuty Account Owner and Global Admin whose account an earlier run verified. |
| Teams | Team IDs can help the CLI retrieve a large PagerDuty user list. Team creation and membership migration are planned. |
| Schedules | Schedule, rotation and override migration is planned. The CLI produces no schedule items. |
| Escalation policies | Policy and escalation rule migration is planned. Preflight reports the global escalations API as unavailable in this build. |
| Services | Service migration is planned. Preflight reports the services API as unavailable in this build. |
| [User notifications](user-notifications.md) | `plan --contacts` previews contact methods and notification rules for verified user mappings. Apply the reviewed plan to create supported contacts or record matching destinations. Notification rules remain proposals. |

Integrations, alert and notification policies, maintenance windows, routing rules, and alert and incident history are outside the migration scope. Account for these separately when planning your move.

[Command reference](../commands.md) (`docs commands`) · [Review and approve user mappings](../review-user-mappings.md) (`docs review-user-mappings`)
