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
| [`plan`](#plan) | Preview changes and export review files. |
| [`plan approve-mappings`](#plan-approve-mappings) | Record an admin's decisions for one plan version. |
| [`plan review-mappings`](#plan-review-mappings) | Go through the user mappings in the terminal and record the decisions. |
| [`plan review-teams`](#plan-review-teams) | Choose the Atlassian team for each PagerDuty team, in the terminal or in a CSV. |
| [`apply`](#apply) | Confirm the plan and execute its approved actions. |
| [`pause`](#pause) | Ask an active run to stop after its current call. |
| [`resume`](#resume) | Continue an unfinished run and check pending outcomes. |

## docs

Run `jsm-ops-migrator docs` for the domain coverage index or `jsm-ops-migrator docs --help` to list topics. Choose `docs users` for provisioning and recovery, `docs teams` for team creation, linking and Operations, `docs user-notifications` for contact methods and rules, `docs review-user-mappings` for the CSV walkthrough, or `docs commands` for this reference.

The binary prints Markdown to standard output, so you can pipe a long guide to a pager. Use `--output json` for an object with `topic` and `markdown` fields. The guides work without credentials, a workspace or a network connection.

```sh
jsm-ops-migrator docs users | less
```

## login

```sh
jsm-ops-migrator login --site example.atlassian.net
```

Supply a read-only PagerDuty API key, the Atlassian account email and its personal API token, and the organization API key. Login checks the PagerDuty key and discovers its US or EU region. It resolves the site's cloud ID, tests the personal token on the site and checks which organizations the org key can manage. If there are several, choose the one that owns the site or supply `--org-id`.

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

Choose the [user provisioning policy](domains/users.md#choose-who-provisions-access) before planning. The default is review only. For example, `plan --user-provisioning scim` prepares mappings for a site where an identity provider grants access.

Use `plan --only pagerduty` or `plan --only jsm` to refresh one side and reuse the other side's latest compatible snapshot. A full plan establishes both snapshots. The output shows which read was reused and when it was taken. If new or changed source logins lack a matching directory lookup, refresh JSM. When a credential is missing, plan can save the available side and ask for the missing input.

Open the printed `artifacts/plans/v<N>/` directory. An unchanged plan can reuse the same version. Each new version needs its own review.

| File | What to do with it |
| --- | --- |
| `plan.md`, `plan.json` | Read the proposed actions and dependencies. Keep the generated JSON intact so the CLI can verify its hash. |
| `diff.md` | Check what changed since the preceding version. |
| `risk-queue.md` | Resolve blockers and plan again. Review warnings before accepting them. |
| `mapping.csv` | Edit `review_decision` in place for every user. |
| `acceptance-template.yaml` | Fill in one reason per warning. Keep the generated version, hash and warning IDs. This is the file `apply` reads by default. |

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

The screen lists every PagerDuty user with the proposed action and a decision to change. For a login email that matched more than one directory record, it shows each record for you to choose from. Saving writes the same `mapping-approval.json` as `plan approve-mappings`, for the same active org admin, and changes only the workspace. The command needs a terminal: without one, use `plan approve-mappings`. [Review and approve user mappings](review-user-mappings.md) lists the keys.

## plan review-teams

In a terminal, choose the Atlassian team that takes the place of each PagerDuty team of the latest plan. Do this before you review the user mappings: a choice makes a new plan, and user mappings are approved for each plan.

```sh
jsm-ops-migrator plan review-teams
```

The screen lists every PagerDuty team with what the plan proposes. Press Enter on a team to see the organization's teams, those with the same name first, and pick the one to link. You can also accept the proposal, create a new team even though the name is taken, or leave the team out. Saving writes your choices to `team_decisions` in `config.yaml` and builds a new plan that follows them. It changes nothing in Atlassian. The plan is built with this command's settings, so pass the flags you pass to `plan`, such as `--user-provisioning`, or keep them in `config.yaml`.

Without a terminal, use a CSV. `--export teams.csv` writes the teams with a `decision` column. Set it to `create`, `skip` or an Atlassian team ID, or leave it empty, then save the choices with `--csv teams.csv`, which builds the new plan too. With `--output json` the choices are saved and no plan is built. [How teams migrate](domains/teams.md#decide-a-team-yourself)

## apply

```sh
jsm-ops-migrator apply
```

Apply runs the latest plan once. It checks the plan file, mapping approval for any user rows, credentials and account binding. It reads `acceptance-template.yaml` from that plan's directory. In a terminal, the CLI asks for any reasons still blank in the default file, then asks you to confirm the site, version and account. A provisioning plan can send invitations and consume agent seats. [User actions and prerequisites](domains/users.md)

For unattended runs, pass the version you reviewed, for example `--version 3`. The CLI reads that plan's generated acceptance file and stops if a newer plan exists. Alternatively, `--accept-file PATH` explicitly confirms the plan identified by that file's version and hash. Both forms require a reason for every warning. Even a warning-free plan needs explicit confirmation when input or output is redirected or `--non-interactive` is set.

```sh
jsm-ops-migrator apply --non-interactive --version 3
```

Find `confirmation.md` beside the plan to see who confirmed the run and whether they used the terminal prompt, the version flag or an explicit acceptance file. Open `artifacts/runs/<run-id>/run.md` for item results, `run.json` for processing, and the run's `mapping.csv` for established mappings. Independent work can continue after an item fails. A completed run can include failures or declined items. For those, read the report, address the cause and plan again. For an unfinished run, use `resume`.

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
| `--skip-create ITEM_KEY` | Leave an eligible unsent create for a future plan. For an attempted create with an unknown outcome, verify in JSM that it is absent and wait at least ten minutes from the recorded attempt. The CLI also requires a fresh lookup to find no match. An acknowledged create must be reconciled to its object. |
| `--skip-verify ITEM_KEY` | Decline a pending readiness check in this run. Any change already made in the destination stays in effect. |

The domain guide identifies which items support these flags and what skipping means for dependent work. [User recovery examples](domains/users.md#resume-user-access)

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
| `--user-provisioning` | Omit for review only. Use `scim` for identity-provider provisioning or `non-scim` for direct invitations. |
| `--include-stakeholders` | Comma-separated PagerDuty stakeholder IDs to consider for standard JSM access. |
| `--teams` | Omit to migrate teams in a plan that has a user provisioning policy: create or link teams, add members and turn on Operations. Use `review` to only list what would be done. |
| `--team-decisions` | Comma-separated choices for PagerDuty teams the plan does not settle: `<team ID>=<Atlassian team ID>`, `=create` or `=skip`. `plan review-teams` saves this setting for you. |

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
