# Teams

A team migration gives each PagerDuty team one Atlassian team, adds the members whose accounts the run verifies, and turns on Operations for the team. Atlassian teams belong to the whole organization, so the CLI never links a team by name alone: where a name is already taken, it waits for your decision.

## Choose whether the plan writes

Teams follow the users. A plan without a [user provisioning policy](users.md#choose-who-provisions-access) is review only for teams: it lists every PagerDuty team with what the CLI would do and makes no call for teams. Choose a policy and the same plan migrates teams, because members and team admins are taken from the user mappings that the run verifies.

```yaml
user_provisioning: scim
```

To provision users and hold teams back, plan with `--teams review`. The plan then lists the teams and makes no call for them.

```yaml
user_provisioning: scim
teams: review
```

## What the plan proposes

The plan reads each PagerDuty team's **name, description, privacy, parent and members with their team roles**. It reads every team of the Atlassian organization on the destination site and which of them already have Operations.

| PagerDuty team | Proposal |
| --- | --- |
| No Atlassian team has its name | `create`. The team is created invite-only, with the PagerDuty name and description. |
| An Atlassian team already has its name | `manual`, with the warning `team_match_undecided`. Decide with `plan review-teams`. |
| An earlier run in this workspace migrated it | `map` to the same Atlassian team. |
| Its name is empty or holds sensitive data | `manual`. Create the team by hand, then link it with `plan review-teams`. |

Names are compared without regard to letter case or surrounding spaces. Archived Atlassian teams are never proposed, because Operations cannot be turned on for them.

### Decide a team yourself

After a plan, choose in the terminal, or choose Teams in the menu that `jsm-ops-migrator` shows when it runs without a command:

```sh
jsm-ops-migrator plan review-teams
```

Choose teams before you review the user mappings. A choice changes which calls the plan makes, so saving builds a new plan, and the user mappings are approved for each plan. While a team waits for your choice, `plan` names the team review as the next step and says how to go on without the team.

The screen lists every PagerDuty team of the latest plan with its proposal. Move with the arrow keys. Left and right turn a team's decision between accept, defer and skip. Enter opens the organization's active teams to link instead, those with the same name first. Each one shows who manages its members and whether it already has Operations. Press `p` to check your choices and save them.

| Choice | Effect |
| --- | --- |
| Accept the proposal | The plan does what it proposed: create the team, or keep the link an earlier run made. |
| Pick an Atlassian team | Link to that team. Its name and description stay as they are. One Atlassian team takes the place of one PagerDuty team. |
| Pick `a new team` where the name is taken | Create a new team anyway. The plan warns that two teams will look the same. |
| Skip or defer | Leave the team out of the plan. A team whose name is taken and that you defer stays a warning. |

Saving writes the choices to `team_decisions` in `config.yaml` and builds a new plan that follows them. It changes nothing in Atlassian: `apply` confirms that plan. In a terminal the new plan ends in its review, as `plan` does. The plan is built with this command's settings, so pass the flags you pass to `plan`, such as `--user-provisioning`, or keep them in `config.yaml`. The review opens on the saved choices the next time.

Without a terminal, make the same choices in a spreadsheet:

```sh
jsm-ops-migrator plan review-teams --export teams.csv
jsm-ops-migrator plan review-teams --csv teams.csv
```

In the `decision` column enter `create`, `skip` or the ID of an Atlassian team, or leave the cell empty to leave the team as the plan has it. The `same_name_atlassian_teams` column lists the IDs of the teams that already have the name. The file has to hold every team of the latest plan. Reading it back builds the new plan, except with `--output json`, which only saves the choices.

You can also set the choices yourself. `--team-decisions`, or `team_decisions` in `config.yaml`, takes comma-separated choices, each a PagerDuty team ID with `create`, `skip` or the ID of the Atlassian team to link. The flag wins over the saved setting.

```sh
jsm-ops-migrator plan --team-decisions PABC123=2658b9a4-9415-4639-88c0-ab1b132bed3e,PDEF456=create,PGHI789=skip
```

Find a team's ID at the end of its page address in the Teams directory. A decision that names an unknown or archived team is a blocker.

## What changes for a migrated team

| In PagerDuty | In the Atlassian organization |
| --- | --- |
| Private team | Atlassian teams and their members are visible to the whole organization. The plan lists each private team as a visibility change. |
| Parent and child teams | Atlassian teams have no hierarchy. The teams are migrated side by side and the plan names the parent. |
| Description over 360 characters | Cut at 360 characters and reported. |
| Team Manager | Named team admin when Operations is turned on, if the person is a member with a verified account. |
| Team Responder, Team Observer | Plain member. A read-only team role needs a custom role, which this build does not create. |
| Tags and status update subscriptions | Not migrated. |

## What apply sends

Each call is its own item in the plan, so the run record shows exactly which ones were made.

1. **Create the team.** `teams/<id>` creates an invite-only team. The Teams API adds you, the caller, as its first member. This build does not remove you: leave the teams you do not belong to once each has another team admin.
2. **Add members.** `teams/<id>/members/<n>` adds up to 50 members per call, Team Managers first. Each member's account comes from that user's verified mapping in the same run. A member who was deferred, skipped, excluded or not yet ready is left out and listed. Members already in the team are not sent again.
3. **Turn on Operations.** `teams/<id>/operations` runs after every member batch. It names as team admins the Team Managers who are members with a verified account. If there are no eligible managers, it names you. Turning on Operations emails every member who has an Operations account, so the plan asks you to accept that as a warning first.

When the plan includes member batches, the CLI checks that all verified Team Managers appear together in the Teams directory before turning on Operations. New memberships can take time to appear. If a manager is missing after a successful or partly successful batch, the CLI checks membership up to six more times, waiting about 16 seconds in total plus the time for the reads. It never repeats the member add during these checks.

If any missing manager's batch was skipped, declined or failed without a partial success, the CLI stops waiting immediately. A failure in a different batch does not prevent a manager who is already a member from becoming an admin.

If managers are still missing, the CLI leaves Operations off and records the item as `declined`. Schedules and escalations that require this team's Operations are also recorded as `declined` in the same run. Resume does not retry declined items. Check the listed managers against the batch results. If the member add keeps failing, ask a team or organization admin to add the missing managers in the Teams directory. Then make and apply a fresh plan in the same workspace. The plan reuses the team, and apply skips members already present.

A linked team keeps what it has.

| Linked Atlassian team | What the CLI does |
| --- | --- |
| Already has Operations | Adds members only. The default schedule, escalation and routing rule stay as they are. The plan lists the Team Managers to make team admins by hand. |
| Managed in a group or identity provider | Adds no members. Add them where the team is managed. Only Team Managers who are already members become team admins. |
| Managed by organization admins | Adds the Team Managers only. |
| You may not add members | Adds no members and reports the team. |

When the CLI enables Operations, it checks the default routing rule, its escalation and the schedule that escalation uses. It saves their IDs and a configuration fingerprint with the successful request in the encrypted workspace. This lets a later plan detect edits even when an object keeps its name. An existing team mapping, an already enabled team or a request whose success was established only on resume provides no such evidence.

After migrating the policies, run `plan --review-defaults` in the same workspace to [review the team's default](escalation-policies.md#review-the-team-default). Choosing a policy and confirming it adds the routing change and conditional deletions to the plan. Only `apply` makes the changes. Teams that already had Operations when the migration began keep their original configuration.

## Messages to act on

| Message | Next action |
| --- | --- |
| `team_match_undecided` | Choose with `plan review-teams`, or accept the warning to leave the team out. |
| `team_defaults_unverified` | Operations is on, but the CLI could not identify the original defaults. Check the team's routing rule, escalation and schedule in JSM. The CLI will leave them in place. |
| `team_name_taken`, `team_name_repeated` | Rename one of the teams after the run so people can tell them apart. |
| `team_membership_locked`, `team_members_not_allowed` | Add the missing members where the team is managed. |
| `team_managers_missing` | Check the listed PagerDuty managers against the member batch results and the Teams directory. Fix any missing memberships and plan again. |
| `call_partial` on a member batch | Teams accepted some members and refused others. Check the directory and correct the missing memberships before planning again. |
| `members_not_sent`, `operations_not_sent` | The run stopped during a membership or account check, before the write. If the run is interrupted, run `jsm-ops-migrator resume` to finish it. Then make a fresh plan to retry the declined item. |
| `team_admins_manual`, `team_admins_missed`, `operations_already_on` | Make the listed Team Managers team admins in the team's Operations settings. |
| `operator_is_team_admin` | Make someone else team admin before you leave the team. |
| `team_without_admin` | Ask an Operations admin to name a team admin. |
| `members_dropped` | Resolve the user's mapping, then plan again. A later run adds the member. |

## Resume a team

Run `jsm-ops-migrator resume` after a pending user becomes ready. A team's member batch waits for every user in it, and Operations waits for every batch. To stop waiting for one user, pass that user's item key to `resume --skip-verify`. The team continues without that member.

If a create call got no answer, resume looks the team up by its name among the teams that did not exist when the plan was made. Two such teams with the same name cannot be told apart, so the item stays unresolved until you check the Teams directory. [Requirements for uncertain creates](../commands.md#resume)
