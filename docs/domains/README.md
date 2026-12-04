# Migration domains

Use this table to decide what you can move with this build. A full plan covers the migration steps implemented in the CLI. The `plan --only` flag selects which system to read.

To read a domain guide in your terminal, run `jsm-ops-migrator docs users`, `jsm-ops-migrator docs escalation-policies` or `jsm-ops-migrator docs user-notifications`. Run `jsm-ops-migrator docs --help` to list all available guides.

| Domain | What the CLI does today |
| --- | --- |
| [Users](users.md) | Reads PagerDuty users, proposes identity mappings and exports them for approval. With a provisioning policy, it can verify existing JSM access or send approved invitations and check Operations readiness. |
| Teams | Team IDs can help the CLI retrieve a large PagerDuty user list. Team creation and membership migration are planned. |
| Schedules | Schedule, rotation and override migration is planned. The CLI produces no schedule items. |
| [Escalation policies](escalation-policies.md) | Reads PagerDuty escalation policies and proposes one JSM escalation for each. With a user provisioning policy, it creates the escalations whose rules notify only users the run verifies, as global escalations or in a team you name. A policy with a schedule target or another part JSM cannot hold is reported with the reason and left for manual setup. So is a policy that belongs to a PagerDuty team, because no step links teams yet. |
| Services | Service migration is planned. Preflight reports the services API as unavailable in this build. |
| [User notifications](user-notifications.md) | `plan --contacts` previews contact methods and notification rules for verified user mappings. Apply the reviewed plan to create supported contacts or record matching destinations. Notification rules remain proposals. |

Integrations, alert and notification policies, maintenance windows, routing rules, and alert and incident history are outside the migration scope. Account for these separately when planning your move.

[Command reference](../commands.md) (`docs commands`) · [Review and approve user mappings](../review-user-mappings.md) (`docs review-user-mappings`)
