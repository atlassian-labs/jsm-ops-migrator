# Command reference

Run `jsm-ops-migrator` in a terminal to see the workspace status and choose an action. With no command, a non-interactive session or `--output json` prints help. For help on any command, use `jsm-ops-migrator help plan approve-mappings` or append `--help` (`-h`) to the command. From a source checkout, use `./jsm-ops-migrator` after building the binary.

The examples below use one workspace throughout.

```sh
export JSM_OPS_MIGRATOR_WORKSPACE="$HOME/jsm-migration"
```

| Command | When to use it |
| --- | --- |
| [`docs`](#docs) | Read the migration domain guides and command reference offline. |
| [`login`](#login) | Check credentials and select the source and destination. |
| [`plan`](#plan) | Preview changes, then review them in the terminal. |
| [`plan approve-mappings`](#plan-approve-mappings) | Record an admin's decisions for one plan version. |
| [`plan review-mappings`](#plan-review-mappings) | Go through the user mappings in the terminal and record the decisions. |
| [`plan review-teams`](#plan-review-teams) | Choose the Atlassian team for each PagerDuty team, in the terminal or in a CSV. |
| [`review`](#review) | Read a plan in the terminal instead of opening its review files, and decide its user mappings there. |
| [`apply`](#apply) | Confirm the plan and execute its approved actions. |
| [`pause`](#pause) | Ask an active run to stop after its current call. |
| [`resume`](#resume) | Continue an unfinished run and check pending outcomes. |

## docs

Run `jsm-ops-migrator docs` for the domain coverage index or `jsm-ops-migrator docs --help` to list topics. Choose `docs users` for provisioning and recovery, `docs account-roles` for the Admin role, `docs teams` for team creation, linking and Operations, `docs escalation-policies` for escalations and the policies left for manual setup, `docs services` for services and their owners, `docs schedules` for schedule staging and recovery, `docs user-notifications` for contact methods and rules, `docs review-user-mappings` for the CSV walkthrough, or `docs commands` for this reference.

The binary prints Markdown to standard output, so you can pipe a long guide to a pager. Use `--output json` for an object with `topic` and `markdown` fields. The guides work without credentials, a workspace or a network connection.

```sh
jsm-ops-migrator docs users | less
```

## login

```sh
jsm-ops-migrator login --site example.atlassian.net
```

Supply a read-only PagerDuty API key, the Atlassian account email and its personal API token, and the organization API key. Login checks the PagerDuty key and discovers its US or EU region. It resolves the site's cloud ID, tests the personal token on the site and checks which organizations the org key can manage. If there are several, choose the one that owns the site or supply `--org-id`.

The Admin API lists no organization for an organization API key created with scopes, so supply `--org-id` with such a key. Login then reads that organization by its ID, for which Atlassian documents the `read:orgs:admin` scope. Login also searches the organization's directory for your account. Atlassian documents no scope for that search and states that a call without a documented scope needs an API key without scopes. A key that is refused the search is not stored, and a key stored before stays. [Org key scopes for the users step](domains/users.md#which-endpoints-does-the-cli-use) · [Admin API scopes](https://developer.atlassian.com/cloud/admin/scopes/)

Secrets go into masked prompts, environment variables, or standard input. For scripts, `login --stdin` reads one `NAME=value` line per credential from a secret provider. Use the names below. Values supplied on stdin take precedence over the same variables in the environment. Supply the site and, if needed, organization through flags or settings.

| Variable | Value |
| --- | --- |
| `JSM_OPS_MIGRATOR_PAGERDUTY_API_KEY` | Read-only PagerDuty key |
| `JSM_OPS_MIGRATOR_ATLASSIAN_EMAIL` | Atlassian login for the personal token |
| `JSM_OPS_MIGRATOR_ATLASSIAN_API_TOKEN` | Personal Atlassian API token |
| `JSM_OPS_MIGRATOR_ORG_API_KEY` | Organization Admin API key |

Login stores verified credentials in the OS keychain or, on a machine without one, in an encrypted credentials file protected by the workspace passphrase. Scripts can supply the passphrase with `JSM_OPS_MIGRATOR_PASSPHRASE`. Read the login result to see which credentials and settings were saved if any checks failed. Rerun `login` to rotate credentials. `login --clear` removes the stored credentials for this workspace. Environment credentials can still be used. Choose either `--stdin` or `--clear` per invocation.

## plan

```sh
jsm-ops-migrator plan
```

The first full plan checks both systems, reads PagerDuty first, then looks up the source users in the destination directory. It saves snapshots and review files locally. Planning makes no changes to either account. Supply the site's actual JSM tier when prompted, or set `--jsm-plan` for a script. Finish any outstanding write run with `resume` before planning again.

After migrating team escalations, use `jsm-ops-migrator plan --review-defaults` to [choose a new default for each team](domains/escalation-policies.md#review-the-team-default). This requires a full plan in an interactive terminal with text output. Each confirmation adds one routing update and two conditional deletions to that plan. Without this option, planning always keeps the JSM defaults.

Choose the [user provisioning policy](domains/users.md#choose-who-provisions-access) before planning. By default, users, teams and escalation policies are for review only. For example, `plan --user-provisioning scim` prepares mappings for a site where an identity provider grants access. In a terminal you can also choose it after a first plan: press `r` in its [review](#review) and plan again with the policy, the stakeholders and the side to read that you pick there. With a provisioning policy, the same plan also proposes one JSM escalation for each PagerDuty escalation policy it can migrate. [Escalation policies](domains/escalation-policies.md)

The plan also proposes JSM services, whatever the policy: `apply` creates a service for each PagerDuty service that has no team, and links the ones the site already has once you accept that. A service that has a PagerDuty team waits until a run has migrated the team, which takes a provisioning policy. A service that has several PagerDuty teams is a blocker until you name its owner, for example `plan --service-owners PSVC5=PT2`, or leave it out. [Services](domains/services.md)

Use `plan --only pagerduty` or `plan --only jsm` to refresh one side and reuse the other side's latest compatible snapshot. A full plan establishes both snapshots. The output shows which read was reused and when it was taken. If new or changed source logins lack a matching directory lookup, refresh JSM. After a run that migrated teams or created services, refresh JSM too: a JSM snapshot from before that run does not show what the run made, and the plan names each service it cannot plan from it. A JSM plan stated with `--jsm-plan` is checked for `plan --only pagerduty` as well, because it decides what is planned for services. When a credential is missing, plan can save the available side and ask for the missing input.

After a run that enabled a schedule, omit `--only` on the next plan. [Schedule recovery](domains/schedules.md#recover-an-enabled-schedule-after-a-failed-check) and checks for dependent escalation policies need snapshots of both systems taken after the activation run. If you upgraded a workspace with earlier activations, refresh both sides once after the upgrade too.

In a terminal, `plan` ends in the [review](#review) of the plan it made: read the plan there, decide its user mappings and accept its warnings. `plan` exits as it would without the screen, so a plan with a blocker still ends with exit code 3 once you have read why, and a save that failed in the review is reported without changing how `plan` ends. An unchanged plan can reuse the same version. Each new version needs its own review.

Without a terminal, with `--non-interactive` or with `--output json`, `plan` opens no screen. The plan's files in the printed `artifacts/plans/v<N>/` directory hold the same.

| File | What to do with it |
| --- | --- |
| `plan.md`, `plan.json` | Read the proposed actions and dependencies. Keep the generated JSON intact so the CLI can verify its hash. |
| `diff.md` | Check what changed since the preceding version in the same history. |
| `risk-queue.md` | Resolve blockers and plan again. Review warnings before accepting them. |
| `mapping.csv` | For a user mapping plan, edit `review_decision` for each user. In an executable notification plan, this file contains only plan metadata and column headers. |
| `acceptance-template.yaml` | Fill in one reason per warning, here or with `a` in `review`. Keep the generated version, hash and warning IDs. This is the file `apply` reads by default. |

A read-only notification preview writes only `plan.md`, `plan.json`, `diff.md` and `risk-queue.md`.

For verified user mappings, choose one notification flag per plan. The three flags share a version history separate from the user mapping plan. Apply each executable version before generating the next notification plan, which supersedes it. [User notifications walkthrough](domains/user-notifications.md)

| Plan flag | What applying that version does |
| --- | --- |
| `--contacts` | Records matching contacts and creates supported missing ones. Check the New Alert warning. A preview containing only manual and skipped items has nothing to apply. |
| `--notification-rules` | On paid tiers, creates disabled rules or updates delivery steps on previously staged rules. On Free, this is a preview only. |
| `--activate-notification-rules` | Enables reviewed paid-tier rules with their current JSM edits, or updates Free handoff defaults. Review the proposed changes to delivery and fallback rules first. |

## plan approve-mappings

Open `mapping.csv` in the directory printed by `plan`, enter one decision per user and save it. Then run the approval command in the same workspace.

```sh
jsm-ops-migrator plan approve-mappings
```

An active org admin approves the latest saved, unblocked plan. Use `--csv reviewed.csv` to import a separately reviewed file or `--version 3` to require v3 to still be current. Either override can be used on its own. The CLI validates the plan hash, the complete set of rows and every decision, then writes `mapping-approval.json` beside the plan. Approval records decisions locally. Invitations and access grants happen during the write run. [CSV walkthrough and receipt](review-user-mappings.md)

## plan review-mappings

In a terminal, go through the user mappings of the latest saved, unblocked plan on one screen.

```sh
jsm-ops-migrator plan review-mappings
```

The command opens [`review`](#review) on the Users section. It lists every PagerDuty user with the proposed action and a decision to change. For a login email that matched more than one directory record, it shows each record for you to choose from. Saving writes the same `mapping-approval.json` as `plan approve-mappings`, for the same active org admin, and changes only the workspace. The command is for deciding, so it stops before the screen opens when nothing can be decided for the plan, or when your account cannot approve. It needs a terminal: without one, use `plan approve-mappings`. [Review and approve user mappings](review-user-mappings.md) lists the keys.

## review

In a terminal, read the latest plan on one screen instead of opening its review files.

```sh
jsm-ops-migrator review
```

The screen has up to five sections. A number key opens one.

| Key | Section | What it shows |
| --- | --- | --- |
| `1` | Overview | When the plan was made and from which reads, what stands between it and `apply`, its counts by step and action, and what changed since the version before. |
| `2` | Items | Every item in the order `apply` takes them. The details show what the item's call sends, what it waits for, what waits for it and the messages about it. |
| `3` | Messages | Every blocker, warning, manual task and information message, the most urgent first, with what each asks of you. Accept a warning here. |
| `4` | Changes | Every item and message added, removed or changed since the version before, with how it changed. |
| `5` | Users | The plan's user mappings, to decide and save. A plan without user mappings has no such section. [Review and approve user mappings](review-user-mappings.md) lists its keys. |

The lists show a page at a time, with the details of the entry under the cursor below. A tall terminal gives the details more room, and `d` shows the entry in full on a screen of its own.

| Key | What it does |
| --- | --- |
| `↑` `↓`, `n` `b` | Move by an entry or by a page. |
| `enter` | On the Overview, open what clears the line. Once nothing stands before `apply`, `enter` on its line leaves the review and runs `apply`, which asks before the first call. On an item, open the user it is decided with. On a message, open its item. On a change, open the item or message as it is now. |
| `d` | Show the entry under the cursor in full, a line or a page at a time: everything the item sends, waits for and is waited for by. `esc` goes back to the list. |
| `a` | On a warning, type why it is acceptable and press `enter`. The reason goes into the plan's `acceptance-template.yaml`, which `apply` reads, so `apply` does not ask for it again. Press `a` again to change it. |
| `f` | Narrow the items to those that make a call, then to those new or changed. Narrow the messages to one class at a time. |
| `/` | Search item keys, actions, summaries and delivery details, including contact IDs and reminder times. Clear the search to show every item again. |
| `r` | On the Overview, plan again. A form asks with which settings first, and the new plan ends in its own review. |
| `q` | Leave. The screen asks first when a user decision is not saved. |

The form that `r` opens holds what `plan` otherwise takes as flags. `↑` `↓` move among the settings, `←` `→` change the one under the cursor, and `enter` plans. It starts from what the plan on screen was made with, flags included, so `enter` on an untouched form repeats that plan for the four settings below. Only a flag you give `review` itself comes first. The [choices for services](domains/services.md#your-choices) are not in the form, and the new plan repeats them by the same rule: the form names the ones that are set, and says when `config.yaml` or the environment sets a repeated one to another value. For schedules, `r` reuses the saved `--schedules` mode and `--schedule-owners` choices, even if the workspace now specifies different values. Where the plan on screen was made in the default schedule mode and only verifies staged schedules, the form adds **Schedules to enable**: `←` `→` move among them, `space` chooses one, and nothing is chosen until you do. An explicit flag on `review` overrides its corresponding saved value. A plan that predates saved schedule choices, or saved a blank mode, repeats as a preview of schedules. The plan's other settings, such as the choices for teams, are not in the form and are not repeated: the new plan takes them from `config.yaml`, from the environment, or from the flags of the command that opened the review. That is also where it takes the choices for services where the plan on screen recorded none, as a plan of the contacts or of the notification rules and a plan made by an earlier version of the tool. A plan made by an earlier version of the tool did not record its settings: the form then starts from the workspace's settings, and says so. Where such a plan is one of the contacts or of the notification rules, it did not record which either: the Plan setting then starts unset and offers each of them, and `enter` plans nothing until you choose.

| Setting | Flag it stands for |
| --- | --- |
| Who grants JSM access | `--user-provisioning`: nobody, which leaves users and teams for review only, the migration admin by invitation (`non-scim`), or the identity provider (`scim`). |
| Stakeholders to include | `--include-stakeholders`: PagerDuty IDs separated by commas, typed in the form. |
| Read | `--only`: both sides, PagerDuty only or JSM only. |
| Plan | `--contacts`: the migration, or the users' contacts, which creates or maps contact methods and previews notification rules. |

The first two are settings of the workspace: `apply` needs the same policy as the plan it runs. The form saves the ones you change in `config.yaml`, and gives both to the plan it starts. One you leave as it was is not saved, so a flag you gave for one run stays that run's. An environment variable for either still wins in the commands you type later, and the form says so when one is set. The form starts no plan of the notification rules: type `plan --notification-rules` or `plan --activate-notification-rules` for one. The review of such a plan is the exception: its form starts on that kind, so `enter` repeats it, and you turn the setting to plan the migration or the contacts in its place.

While a run is unfinished, `plan` refuses, so `r` opens no form and says to run `resume` first.

Anyone can read a plan. Saving the user mappings records them as `plan approve-mappings` does, for an active org admin, and changes only the workspace. The check of who approves runs when you save. If a save says that the decisions were recorded but that it did not finish, `apply` goes by them already, and the review shows them as saved: save again to write their receipt.

A reason is cleaned before it is saved, so a credential pasted into it never reaches the file. A reason the file already holds is cleaned the same way before it is shown. The review reads the file again before it saves a reason, so one you typed into the file meanwhile stays. A file that `apply` would refuse whatever reasons you add, with a warning listed twice or an ID the plan does not raise, accepts no warning in the review either: each warning says what is wrong with the file, and a reason saved from the review writes the file anew. `apply` needs the file for a plan without a warning too. Where it is missing, or one `apply` would refuse, the Overview has a line for it before the apply line, and `enter` on that line writes the file anew. Planning again would give a new version, which needs its user mappings decided again.

Decisions are taken only for the plan `apply` would run next: an earlier version, a contact preview and a plan with a blocker show their users and warnings and say why nothing can be decided. The user mappings of a plan made by an earlier version of the tool cannot be decided either: it is applied with the ones saved for it, or planned again.

Opening the review changes nothing. It does not upgrade a workspace either: one that an earlier jsm-ops-migrator wrote last is refused until a command that writes, such as `plan`, has upgraded it.

The title names the site the plan was made for, by the cloudId the plan holds. The Overview counts the calls `apply` will make: a call for a user that the saved user mappings defer or skip is left out, and its item says so. A decision you change on the screen counts once you save it. A plan whose read this version's steps cannot use says that a new plan is needed, as `apply` would.

`review` opens the plan that was shown last. Use `--version N` to open another: an earlier one, for which nothing can be decided, or the migration plan that is still to apply after `plan --contacts`. `apply` by itself takes the plan shown last, so the review names the version it shows: `enter` on the line of apply leaves for `apply --version N`.

`review` exits with an error when the last save of the user mappings or of a reason failed and you left without asking for anything else.

The command needs a terminal. Without one, read the files under `artifacts/plans/v<N>/` and use `plan approve-mappings`.

## plan review-teams

In a terminal, choose the Atlassian team that takes the place of each PagerDuty team of the latest plan. Do this before you review the user mappings: a choice makes a new plan, and user mappings are approved for each plan.

```sh
jsm-ops-migrator plan review-teams
```

The screen lists every PagerDuty team with what the plan proposes. Press Enter on a team to see the organization's teams, those with the same name first, and pick the one to link. You can also accept the proposal, create a new team even though the name is taken, or leave the team out. Saving writes your choices to `team_decisions` in `config.yaml` and builds a new plan that follows them. It changes nothing in Atlassian. In a terminal the new plan ends in its review, as `plan` does. The plan is built with this command's settings, so pass the flags you pass to `plan`, such as `--user-provisioning`, or keep them in `config.yaml`.

Without a terminal, use a CSV. `--export teams.csv` writes the teams with a `decision` column. Set it to `create`, `skip` or an Atlassian team ID, or leave it empty, then save the choices with `--csv teams.csv`, which builds the new plan too. With `--output json` the choices are saved and no plan is built. [How teams migrate](domains/teams.md#decide-a-team-yourself)

## apply

```sh
jsm-ops-migrator apply
```

Apply runs the latest plan once. It checks the plan file, mapping approval for any user rows, credentials and account binding. It reads `acceptance-template.yaml` from that plan's directory, which holds the reasons you gave in [`review`](#review) or typed into the file. In a terminal, the CLI asks for any reasons still blank in the default file, then asks you to confirm the site, version and account. A provisioning plan can send invitations and consume agent seats. [User actions and prerequisites](domains/users.md)

For unattended runs, pass the version you reviewed, for example `--version 3`. The CLI reads that plan's generated acceptance file and stops if a newer plan exists. Alternatively, `--accept-file PATH` explicitly confirms the plan identified by that file's version and hash. Both forms require a reason for every warning. Even a warning-free plan needs explicit confirmation when input or output is redirected or `--non-interactive` is set.

```sh
jsm-ops-migrator apply --non-interactive --version 3
```

Find `confirmation.md` beside the plan to see who confirmed the run and whether they used the terminal prompt, the version flag or an explicit acceptance file. Open `artifacts/runs/<run-id>/run.md` for item results, `run.json` for processing, and the run's `mapping.csv` for established mappings. Independent work can continue after an item fails. A completed run can include failures or declined items. For those, read the report, address the cause and plan again. For an unfinished run, use `resume`.

### How the CLI identifies its requests

Every request carries `User-Agent: jsm-ops-migrator`. A request to an Atlassian API that creates one of the resources below also carries the header `X-JSM-Ops-Migrator-Create`, whose value names the kind of resource. Atlassian uses it to count what the CLI created on a site.

| Value | Sent when the CLI creates |
| --- | --- |
| `team` | An Atlassian team |
| `schedule`, `schedule_rotation`, `schedule_override` | A schedule, one of its rotations or one of its overrides |
| `escalation_policy` | An escalation, global or in a team |
| `contact`, `notification_rule` | A user's contact method or notification rule |
| `service` | A JSM service |

The header holds one of these values and nothing else: no credential, site or account identifier, object ID, name or count. It is sent only with the create itself. Reads, searches, linked or reused objects, member batches, role assignments, invitations, enabling Operations, activations, updates, owner changes and deletes carry no such header, and neither does any request to PagerDuty. A create that is sent again after a rate limit carries it each time.

## pause

```sh
jsm-ops-migrator pause
```

Run this from another terminal against the same workspace as the active `apply` or `resume`. It requests a stop at the next item boundary. Let the active command finish the call in progress and record its result. The first Ctrl+C in the running command also requests a graceful stop during execution. With an existing workspace and no active run, `pause` reports that there is nothing to pause.

## resume

```sh
jsm-ops-migrator resume
```

Use the original workspace and the Atlassian account that confirmed the run. Resume rechecks credentials and target identity, keeps the original plan and confirmation, and looks up uncertain creates before continuing. With no unfinished run in the workspace, plain `resume` reports that and exits successfully.

Use item keys from `run.md`. Both skip flags are repeatable.

| Flag | Effect |
| --- | --- |
| `--skip-create ITEM_KEY` | Leave an eligible unsent create for a future plan. For an attempted create with an unknown outcome, run `resume` without this flag first. The item's entry in `run.md` then says what the lookup found and from when the create can be skipped, which is at least ten minutes after the recorded attempt. If the lookup found no match, verify in JSM that the object is absent. If it found matching objects and cannot tell whether the create made one of them, the entry says what to check in JSM. The skip makes its own fresh lookup and applies only when that lookup gives one of these two results. Otherwise the item stays unresolved. An attempted create that is skipped ends as failed and saves no mapping. After a skip that left matching objects, plan again without `--only` or with `--only jsm`: a plan that reuses an earlier JSM snapshot does not see them, and reports a blocker for that create. An acknowledged create must be reconciled to its object. |
| `--skip-verify ITEM_KEY` | Decline a pending readiness check in this run. Any change already made in the destination stays in effect. |

The domain guides list eligible item keys and explain what happens to dependent work. [User recovery examples](domains/users.md#resume-user-access) · [Team recovery](domains/teams.md#resume-a-team) · [Escalation recovery examples](domains/escalation-policies.md#resume-an-escalation) · [Service recovery](domains/services.md#resume-a-service) · [Contact and rule recovery examples](domains/user-notifications.md#verify-delivery-settings-and-recover)

Finish any unfinished write run created by a build that predates snapshot coverage with its original build before upgrading that workspace.

## Shared flags and settings

| Flag | Meaning or default |
| --- | --- |
| `--workspace DIR` | Workspace directory. Falls back to `JSM_OPS_MIGRATOR_WORKSPACE`, then `~/jsm-ops-migrator`. The first read of each side binds this workspace to the PagerDuty account host or to the site's cloud ID and organization ID. |
| `--non-interactive` | Suppress prompts. Supply the required inputs for the selected command. |
| `--output text\|json` | Defaults to `text`. For unattended structured output, use `--output json --non-interactive` together. |
| `--log-level LEVEL` | `debug`, `info`, `warn` (default), or `error`. |
| `--no-color` | Disable colored output. |

The following settings can also come from the workspace's `config.yaml` or an environment variable. Flags take precedence over environment variables, which take precedence over the file. Convert a flag name to underscores for YAML and prepend `JSM_OPS_MIGRATOR_` to the uppercase key for the environment. For example, `--user-provisioning`, `user_provisioning` and `JSM_OPS_MIGRATOR_USER_PROVISIONING` set the same policy. A policy passed only on the `plan` command line must be supplied again when sending invitations.

| Flag | Value or source |
| --- | --- |
| `--site`, `--cloud-id`, `--org-id` | Destination site, expected site cloud ID and owning organization. Login can resolve the cloud ID from the site. |
| `--pagerduty-region` | Region (`us` or `eu`). Login can discover the region. |
| `--pagerduty-subdomain` | Accepted as a configuration setting. This build identifies the source account from the API response to the supplied key. Changing this setting does not switch accounts. |
| `--jsm-plan` | Operator-stated site tier of `free`, `standard`, `premium` or `enterprise`. |
| `--escalation-owner-team` | ID of the Atlassian team that gets the escalation policies PagerDuty lists no team for, where they cannot be global escalations: on JSM Free, or on a site without global escalations. The team must have Operations. |
| `--user-provisioning` | Omit to leave users, teams and escalation policies for review only. Use `scim` for identity-provider provisioning or `non-scim` for direct invitations. |
| `--include-stakeholders` | Comma-separated PagerDuty stakeholder IDs to consider for standard JSM access. |
| `--account-roles` | Omit or use `report` to list who needs the Admin role. Use `assign` to have the plan propose it for verified PagerDuty admins, in a plan that also has `--user-provisioning`. Read when the plan is made. |
| `--teams` | Omit to migrate teams in a plan that has a user provisioning policy: create or link teams, add members and turn on Operations. Use `review` to only list what would be done. |
| `--schedules` | Defaults to `auto`: with a user provisioning policy the plan stages each eligible schedule, compares each fully staged one and enables only the ones you choose; without one it only previews. Use `review` to only preview. The explicit passes remain: `stage` creates eligible schedules disabled, `verify` compares staged base and final coverage with PagerDuty, and `activate` enables every staged schedule that passes a fresh comparison. After activation, a new full plan in `auto` or `activate` verifies live coverage for schedule recipients before creating dependent escalation policies. [Schedules](domains/schedules.md) |
| `--activate-schedules` | In the default schedule mode, the comma-separated PagerDuty IDs of fully staged schedules to enable in this plan, each only if its live timelines match PagerDuty. It is consent to one plan: a flag of `plan` only, which the menu, `review` and the other commands do not take, never saved, and not repeated by a plan made from `review`. It is refused together with `--schedules activate`, which enables every matching schedule. It is also refused with `--contacts`, `--notification-rules` and `--activate-notification-rules`, whose plans hold no schedules. [Schedules](domains/schedules.md#choose-schedules-to-enable) |
| `--schedule-owners` | In a plan that writes schedules, choose an owner for shared schedules and for teamless schedules on Free. Use comma-separated `SCHEDULE=TEAM` pairs of PagerDuty IDs. The plan warns about unused choices and lists unmatched schedule IDs. |
| `--widen-schedule-windows` | Select the same-hour widenings shown in the preview for a comma-separated list of PagerDuty schedule IDs. Repeat the choice on every plan that writes schedules. A plan that only previews them displays the proposal. |
| `--team-decisions` | Comma-separated choices for PagerDuty teams the plan does not settle: `<team ID>=<Atlassian team ID>`, `=create` or `=skip`. `plan review-teams` saves this setting for you. |
| `--service-owners` | Comma-separated `SERVICE=TEAM` pairs of PagerDuty IDs: the owner team of each service that has several teams. [Services](domains/services.md#your-choices) |
| `--exclude-services`, `--defer-services` | Comma-separated PagerDuty service IDs that are not migrated, or that are left for a later plan. |
| `--create-services` | Comma-separated entries, each a PagerDuty service ID or `ID=NAME`: the services to create and not to link by their name, and the name each one is created under. The plan creates no service under a name the site already has. [Services](domains/services.md#your-choices) |

## Exit codes

| Code | Meaning | Next action |
| --- | --- | --- |
| 0 | Command finished successfully | Inspect the command result or review files. |
| 1 | Operational error | Read the error and correct the reported cause. |
| 2 | Invalid command or usage | Consult the command's `--help`. |
| 3 | Plan has blockers | Read `risk-queue.md`, fix the blockers and plan again. |
| 4 | Input is missing | Supply the requested credential, decision or confirmation. |
| 5 | Validation failed | Check the version, file contents, target or setting named in the error. |
| 6 | Run partially complete | Read the run record. Resume unfinished work or plan again after addressing a completed run's failures. |
| 130 | Forced exit after repeated Ctrl+C | Use `resume` to reconcile an unfinished write run. |
