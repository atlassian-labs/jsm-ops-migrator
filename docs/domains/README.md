# Migration domains

Use this table to decide what you can move with this build. A full plan covers the migration steps implemented in the CLI. The `plan --only` flag selects which system to read.

To read a domain guide in your terminal, run `jsm-ops-migrator docs users`, `jsm-ops-migrator docs account-roles`, `jsm-ops-migrator docs teams`, `jsm-ops-migrator docs services` or `jsm-ops-migrator docs user-notifications`. Run `jsm-ops-migrator docs --help` to list all available guides.

| Domain | What the CLI does today |
| --- | --- |
| [Users](users.md) | Reads PagerDuty users, proposes identity mappings and exports them for approval. With a provisioning policy, it can verify existing JSM access or send approved invitations and check Operations readiness. |
| [Account roles](account-roles.md) | Reports which PagerDuty roles need more than the User role in JSM Operations. With `--account-roles assign`, it gives the Admin role to each PagerDuty Account Owner and Global Admin whose account an earlier run verified. |
| [Teams](teams.md) | Reads PagerDuty teams and members and proposes an Atlassian team for each. With a user provisioning policy, it creates or links teams, adds verified members and turns on Operations. The default schedule and escalation of a new team are left as Operations creates them. |
| Schedules | Lists PagerDuty layer-based (v2) and shift-based (v3) schedules and existing JSM schedules. Layer-based schedules also have a one-year rotation preview. All schedule rows are read-only. |
| Escalation policies | Policy and escalation rule migration is planned. Preflight reports the global escalations API as unavailable in this build. |
| [Services](services.md) | Reads PagerDuty services and proposes a JSM service for each: created as a Software Service of Tier 3, or linked to the one the site already has. `apply` creates them and sets the owner team of each service whose team an earlier run migrated and that has Operations. A service that has a PagerDuty team waits for that run, so it takes a second plan. Services need no user provisioning policy. |
| [User notifications](user-notifications.md) | Create or reuse contacts for verified users. On paid tiers, stage urgency and handoff rules disabled, then activate the reviewed settings. On Free, preview and update the existing Schedule Start and Schedule End rules at activation. |

Integrations, alert and notification policies, maintenance windows, routing rules, and alert and incident history are outside the migration scope. Account for these separately when planning your move.

### Reading the schedule inventory

Run a full `plan` after upgrading to create snapshots that include schedules. In the review, `schedules/<PagerDuty ID>` identifies the same source schedule across plans. For a layer-based (v2) schedule, the first layer ID wins wherever layers overlap. PagerDuty's web editor shows the layers in reverse order, with the highest precedence at the bottom. A shift-based (v3) schedule lists rotation IDs. Both show owner team IDs and any returned escalation policy IDs. `schedules/existing/<JSM ID>` identifies a destination schedule with its current owner, enabled state and rotation IDs. Similar names do not establish a mapping.

These rows use the `skip` action during apply. The inventory covers schedules visible to the credentials used for the read. A plan restriction on one PagerDuty schedule model appears in the review. An access error or a partial list marks the read incomplete. Use `plan --only pagerduty` or `plan --only jsm` to refresh that side after correcting the cause.

A refresh that changes even one schedule row creates a new plan version. Apply uses the latest version. If your plan requires reviewed user mappings, review and approve the new version's mapping export before applying, even when the user mappings themselves are identical.

Open `artifacts/schedule-preview.md` for the latest layer-based (v2) coverage check. It covers one calendar year from discovery in the schedule's time zone. Refreshing the preview window or its override list alone preserves the plan version and approved mappings.

The tool replays PagerDuty's layers and resolved overrides, then compares the modeled JSM rotations with PagerDuty's base and final responders at each boundary, including gaps. JSM advances to the next participant only on a turn that includes on-call time. The proposal repeats or reorders PagerDuty user IDs where needed to preserve who is on call. The report lists each rotation's participant order, UTC anchor, local restriction windows and required overrides.

When verification fails, the report shows the missing input, unsupported restriction or first differing interval and responders. A render-only failure is reported alongside the schedule's inventory. A successful simulation covers the dates shown in the report. Checking a created schedule against JSM's live timeline is a separate cutover step.

A PagerDuty owner ID refers to the source team reviewed by the Teams step. A team that gains Operations during apply can acquire a default schedule after the inventory was taken. Refresh JSM to see it. An inventory row does not establish a destination schedule for an escalation policy.

[Command reference](../commands.md) (`docs commands`) · [Review and approve user mappings](../review-user-mappings.md) (`docs review-user-mappings`)
