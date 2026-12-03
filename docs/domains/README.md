# Migration domains

Use this table to decide what you can move with this build. A full plan covers the migration steps implemented in the CLI. The `plan --only` flag selects which system to read.

To read a domain guide in your terminal, run `jsm-ops-migrator docs users`, `jsm-ops-migrator docs teams` or `jsm-ops-migrator docs user-notifications`. Run `jsm-ops-migrator docs --help` to list all available guides.

| Domain | What the CLI does today |
| --- | --- |
| [Users](users.md) | Reads PagerDuty users, proposes identity mappings and exports them for approval. With a provisioning policy, it can verify existing JSM access or send approved invitations and check Operations readiness. |
| [Teams](teams.md) | Reads PagerDuty teams and members and proposes an Atlassian team for each. With a user provisioning policy, it creates or links teams, adds verified members and turns on Operations. The default schedule and escalation of a new team are left as Operations creates them. |
| Schedules | Schedule, rotation and override migration is planned. The CLI produces no schedule items. |
| Escalation policies | Policy and escalation rule migration is planned. Preflight reports the global escalations API as unavailable in this build. |
| Services | Service migration is planned. Preflight reports the services API as unavailable in this build. |
| [User notifications](user-notifications.md) | Contact methods and the notification rules that use them are planned together. This build checks Operations user readiness through a contacts lookup and produces no migration items for either resource. |

Integrations, alert and notification policies, maintenance windows, routing rules, and alert and incident history are outside the migration scope. Account for these separately when planning your move.

[Command reference](../commands.md) (`docs commands`) · [Review and approve user mappings](../review-user-mappings.md) (`docs review-user-mappings`)
