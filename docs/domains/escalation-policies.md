# Escalation policies

The CLI creates one JSM escalation per eligible PagerDuty policy. Each rule can notify users, schedules, or both. If the run cannot verify every recipient, it leaves the whole policy for review. A partial escalation could miss a page during an incident.

## Choose whether the plan writes

Choose a [user provisioning policy](users.md#choose-who-provisions-access) to allow escalation creation. Without one, the plan is for review only. For example, a site that uses SCIM can set the following in `config.yaml`.

```yaml
user_provisioning: scim
```

A policy with a PagerDuty team also follows its team. The same plan [migrates the teams](teams.md), and the policy's escalation is created in the Atlassian team that the plan creates or links for the policy's PagerDuty team. While teams are held back with `--teams review`, such a policy has no team to go to and is not migrated.

The plan also needs the site's JSM plan, which decides where a policy without a team goes and whether an escalation can repeat. A full `plan` asks for it or takes it from `--jsm-plan`. A plan that reads only PagerDuty (`plan --only pagerduty`) does not ask. If no JSM plan is saved or passed, that plan decides nothing for escalation policies and reports `escalations_need_jsm_plan`.

### Which endpoints does the CLI use?

Planning reads both accounts without changing them. Apply reads each schedule recipient again and sends one create request for each eligible escalation. PagerDuty access stays read-only.

| When the escalations step calls it | Method and path |
| --- | --- |
| Read the PagerDuty policies with each rule's assignment strategy | `GET /escalation_policies?include[]=escalation_rule_assignment_strategies` |
| Read the PagerDuty services that use the policies | `GET /services` |
| Read the site's global escalations | `GET /jsm/ops/api/{cloudId}/v1/escalations` |
| Read which teams have Operations | `GET /jsm/ops/api/{cloudId}/v1/teams` |
| Read the escalations of each team that has Operations | `GET /jsm/ops/api/{cloudId}/v1/teams/{teamId}/escalations` |
| Confirm each schedule is still enabled and matches the reviewed destination | `GET /jsm/ops/api/{cloudId}/v1/schedules/{scheduleId}` |
| Create a global escalation | `POST /jsm/ops/api/{cloudId}/v1/escalations` |
| Create an escalation in a team | `POST /jsm/ops/api/{cloudId}/v1/teams/{teamId}/escalations` |

Preflight makes one more read. Its global escalations check lists one global escalation and reports the API as not available when the site answers 404 or 402. The plan reads the same two answers as a site without global escalations. A JSM Free site can answer that list and still refuse to create a global escalation, so on a site stated as `free` the check makes no read and says that JSM Free has no global escalations.

## What the CLI fills in

The plan reads each policy's **name, description, escalation rules with their delays and targets, repeat count and teams**. It reads which policy each service uses. On the destination site it reads the global escalations, the teams that have Operations and the escalations of each of those teams, so that a name it chooses is free.

| In PagerDuty | In the JSM escalation |
| --- | --- |
| Escalation rule that notifies users | One rule per user. Each rule notifies that user's verified Atlassian account if the alert is not acknowledged. A user that two rules notify at the same minute gets one rule. |
| Escalation rule that notifies schedules | One rule per verified JSM schedule at that delay. JSM notifies whoever is on call when the rule fires. A user and a schedule on the same level receive separate rules at the same delay. If the level has a delayed successor, its recipients must cover the reviewed window. |
| Delay of each escalation rule | PagerDuty counts a delay from the rule before it. JSM counts every delay from the start of the escalation. A JSM rule therefore gets the sum of the delays of the rules before it, and the first rule gets 0. For delays of 5, 10 and 15 minutes, the three rules notify at 0, 5 and 15 minutes. |
| Name | Kept, up to 100 characters. If an escalation on the site or an earlier policy in the plan has the name, or JSM reserves it (`recipients`, `owner`), the policy ID is added, as in `Platform on-call (PABC123)`. The same goes for the name of the escalation JSM gives a team the plan turns Operations on for. The plan reports `name_changed`. A name that the report filter reads as sensitive, such as `Basic Escalation`, is kept for the escalation: the reports show a placeholder in its place, and `plan.json` holds the name. |
| Description | Kept, up to 200 characters. A longer one is cut and reported as `description_cut`. One that reads as holding sensitive data, such as a phone number or a credential, is left out and reported as `description_withheld`. |
| The escalation itself | Created enabled. |

The name is fixed when the plan is made. Apply sends that name, and a lookup after an unanswered create finds the escalation by it.

### Where an escalation goes

| Policy | Destination |
| --- | --- |
| No PagerDuty team, the JSM plan is not Free and the site lists global escalations | A global escalation of the site. |
| No PagerDuty team, on JSM Free or on a site without global escalations | The Atlassian team you name in `escalation_owner_team`. |
| One or more PagerDuty teams | The Atlassian team of the policy's first PagerDuty team: the one this plan creates or links for it. |

The plan reports how many policies have no PagerDuty team and where they go as `escalations_teamless`.

A policy follows what the plan does for its PagerDuty team.

| The plan's item for the PagerDuty team (`teams/<team ID>`) | The policy's escalation |
| --- | --- |
| `create` | Created in the new team, after the team exists and Operations is on for it. |
| `map` to a team that has Operations | Created in that team. |
| `map` to a team without Operations | Created in that team, after the plan turns Operations on for it. |
| `manual`, for example a team that waits for your choice in `plan review-teams`, or teams held back with `--teams review` | Not migrated, with `team_not_migrated`. The team's item says why. |
| `skip` | Not migrated, with `team_not_migrated`. |
| No item, because PagerDuty no longer lists the team | Created in the Atlassian team an earlier run linked the team to, if that team has Operations. Otherwise not migrated. |

What the plan decides for a team also decides for its policies. A policy whose team is not migrated is never moved to another team or made global. A link that an earlier run made does not change this: a team you now leave out, or one the plan can no longer link, gets no escalation.

A plan without a provisioning policy writes nothing. It shows each policy as a plan with a provisioning policy would create it, in its team.

Turning Operations on gives a team an escalation of its own. The team's default routing rule sends alerts to that escalation until you change its target. The plan reserves the name `<team name>_escalation` for JSM. If a migrated policy needs the same name, the plan appends its policy ID and reports `name_changed`. If a sensitive team name prevented the plan from anticipating the collision, `apply` reports `name_taken`. Plan again to use the policy ID suffix.

### Review the team default

After migrating the escalations, run a full plan in the same workspace with team migration and user verification enabled. Look for `team_defaults/<PagerDuty team ID>` in `plan.md`. A regular plan shows `skip` and keeps the defaults. To choose a new target, run the following command in a terminal with your usual migration options.

```sh
jsm-ops-migrator plan --review-defaults
```

Only teams whose original defaults the CLI recorded when it enabled Operations qualify. Keep the workspace that recorded the replacement policy's creation, too. If the policy uses schedules, [activate them](schedules.md#verify-and-activate-staged-schedules) in an earlier run and use the default schedule mode or `--schedules activate` so this plan can verify them again.

If the recorded configuration still matches, the plan lists the current default and the enabled escalations that this workspace migrated to that JSM team. Each count includes distinct PagerDuty services with that team as their resolved owner. Excluded, deferred, disabled and maintenance services do not count.

The plan recommends the only eligible policy or the one used by the most services. A tie, including all zero counts across several candidates, gives no recommendation. If the defaults changed, a check failed or no replacement is available, the plan explains why it keeps the defaults.

For example, if eight Payments services use Primary and three use Database, the CLI recommends Primary. You can select Database instead. **Keep JSM defaults** is the initial choice. Even with one candidate, you must select a policy and then explicitly confirm the routing change and deletions. The confirmation defaults to **No**. Skipping, canceling or approving the overall run alone leaves that team unchanged.

The selection applies only to the reviewed plan version. Check the three items below, review the rest of the plan and run `apply --version <version>` with your usual approvals. This changes where the team's default alerts go. The CLI creates no routing rules and does not reproduce PagerDuty's per-service routing.

| Item | What happens during apply |
|---|---|
| `team_defaults/<team ID>` | Check the original configuration, the selected team escalation and its recipients. Update only the existing default rule's notification target and read it back. |
| `team_defaults/<team ID>/escalation` | Check the site for other references. Delete the recorded, unchanged escalation by ID and verify its removal. |
| `team_defaults/<team ID>/schedule` | Confirm the escalation is gone. Check references and the schedule again. Remove the original schedule only if unchanged and unused, even for a policy that pages only users. |

Use an Operations admin account with site-wide visibility. The CLI checks routing rules, escalations, schedules, rotations, overrides, policies, maintenance windows, integrations, syncs and their actions. A missing permission, an unavailable API or an unresolved reference can leave the generated objects in place after routing changes. Avoid editing these settings during cleanup. JSM processes the requests separately and the CLI cannot lock configuration between checks and writes.

Check each item in `artifacts/runs/<run-id>/run.md`. Run `resume` for an interrupted run. It looks up an uncertain change without sending it again. A dependent deletion waits for verification. If the run finishes with `team_defaults_preserved` or a later plan shows `team_defaults_partial`, check the current rule target and any remaining objects in JSM. The CLI leaves the verified routing change in place. Deleted defaults cannot be restored by the CLI.

### Provisional rules

Two mappings are **provisional** and may change in a later build. Check the escalations they produce before you rely on them.

| In PagerDuty | In the JSM escalation (provisional) |
| --- | --- |
| Round robin rule with more than one target | PagerDuty assigns the incident to one target in turn. A JSM rule notifies its one recipient, so the escalation notifies **every** target of the rule. Each such policy has a `round_robin` note with the rule numbers, and the plan raises the warning `escalations_round_robin`. A round robin rule with one target is carried over exactly. |
| Repeat | The escalation repeats as many times as the policy does. It waits as long as the delay of the policy's last rule before it starts again. It does not reset acknowledged and seen states between repeats, and it does not close the alert after the last one. |

## What you decide

**Which users an escalation can notify.** An escalation is created only when every user it notifies gets a verified account in the same run. Accept those users in the mapping review. [Review and approve user mappings](../review-user-mappings.md)

**Coverage gaps and delays.** [PagerDuty can skip the first level immediately](https://docs.pagerduty.com/incident-management/schedules/schedule-basics#schedule-restrictions) when nobody is on call. [JSM rules use configured delays](https://support.atlassian.com/jira-service-management-cloud/docs/what-are-escalation-policies/). To avoid a late page, the CLI checks every level with a delayed successor. A direct user covers that level. Otherwise the schedules together must cover the common preview window, including overrides. Each schedule contributes only the intervals covered in both its original and reviewed times. Widening a shift cannot hide a gap in PagerDuty. A gap leaves the whole policy for manual review. A last level or a level with an immediate successor needs no such check.

**Which schedules an escalation can notify.** First [activate the schedule](schedules.md#verify-and-activate-staged-schedules) in this workspace. The plan that enables a schedule leaves policies that need that schedule for a later run. Make a fresh full plan with the same owner and widening choices, in the default schedule mode or with `--schedules activate`. It plans one check per schedule that a policy not yet migrated needs, however many policies list it. Review each `schedules/<schedule ID>/verify-active` item and its dependent policies. A name match, a disabled schedule, or a schedule enabled by hand cannot satisfy this check.

**Where policies without a team go when they cannot be global.** Name one Atlassian team for all of them. The team must have Operations. Use the team's ID, which is at the end of its page address in the Teams directory. The full `ari:cloud:identity::team/<ID>` form works too.

```sh
jsm-ops-migrator plan --escalation-owner-team 7c1f2a9e-3b4d-4c5e-8f60-1a2b3c4d5e6f
```

The same setting is `escalation_owner_team` in `config.yaml` and `JSM_OPS_MIGRATOR_ESCALATION_OWNER_TEAM` in the environment. The plan uses it only for a policy that has no PagerDuty team and cannot be a global escalation. The team is fixed in the plan, so `apply` and `resume` do not need the setting. When `review` plans again, it uses the team of the plan on screen. Give `review` the flag to change the team.

**Whether more people may be notified.** A round robin rule with more than one target becomes an escalation that notifies all of them. A plan that creates such an escalation raises one warning, `escalations_round_robin`, which names the policies. `apply` runs only after you accept the warning with a reason, in `review` or in the plan's `acceptance-template.yaml`. To notify fewer people, change the escalation in JSM after the run.

**What to do with a policy that is not migrated.** Each one is a `manual` item with the reason in its summary and a manual task in `risk-queue.md`. Fix the cause and plan again, or create the escalation by hand in JSM.

## What is reported and not migrated

A policy with any of these is not migrated. The plan lists every reason that applies, not only the first.

| Message | Why the policy is not migrated | Next action |
| --- | --- | --- |
| `target_not_migrated` | A rule needs a schedule without a planned active check, a user PagerDuty no longer lists, or an unknown target type. | Review the listed schedule items and unsupported rules. Enable any missing schedules in this workspace, from the review's plan form or with `--activate-schedules`, apply, then plan again. |
| `schedule_coverage_gap` | One or more levels with a delayed successor have gaps. One task lists all affected rules and their delays. | Review the recipients of each listed rule. Fix the gaps and plan again or configure the escalation by hand. |
| `no_remaining_responders` | The policy targets only schedules and none has a current or upcoming responder in the reviewed window. | Check the last staffed shift and overrides. Restore coverage and plan again. |
| `delay_over_a_day` | A rule is reached more than 1440 minutes after the incident. A JSM rule waits at most 1440. | Create the escalation by hand with shorter delays. |
| `repeat_not_in_plan` | The policy repeats and the site is on JSM Free or JSM Standard, which have no repeat. The CLI never creates the escalation without its repeat. | Create it by hand, or plan again once the site is on JSM Premium or Enterprise, which have repeat. |
| `repeat_unsupported` | The policy repeats more than 20 times, or its last rule has a delay of 0. | Create the escalation by hand. |
| `too_many_rules` | The policy spreads into more than 50 JSM rules, one for each recipient a rule notifies. A JSM escalation holds at most 50. Users that an earlier run linked to the same Atlassian account count once. | Create the escalation by hand with fewer recipients, for example with a schedule or a team in place of single users. |
| `strategy_unknown` | A rule assigns incidents in a way the CLI does not know. | Create the escalation by hand. |
| `policy_unreadable` | PagerDuty gave no usable delay, repeat count, target or team ID. Nothing is put in its place. The plan still lists `target_not_migrated` and `strategy_unknown` where they apply. It cannot check the delays, the number of rules or the repeat of such a policy. | Check the policy in PagerDuty, then create the escalation by hand. |
| `name_unusable` | The name is empty or holds sensitive data, such as a phone number. | Create the escalation by hand under another name. |
| `owner_team_needed`, `owner_team_unusable` | The policy has no PagerDuty team, cannot be global, and no team with Operations is named for it. | Set `--escalation-owner-team` to a team that has Operations and plan again. |
| `team_full` | The Atlassian team already holds 300 escalations, with the ones this plan creates there before this one. A team holds at most 300. A team the plan creates is counted too, and so is the escalation JSM gives a team when Operations is turned on. | Make room in the team and plan again, or create the escalation by hand. For policies that have no PagerDuty team, you can also name another team with `--escalation-owner-team`. |
| `team_not_migrated` | The plan gives the policy's PagerDuty team no Atlassian team. The team waits for your choice, is left out, cannot be linked, or teams are held back. The team's own item says which. | Choose the team with `plan review-teams`, or plan without `--teams review`, and plan again. Or create the escalation by hand. |
| `team_without_operations` | PagerDuty no longer lists the policy's team, so the plan has no item for it. An earlier run linked the team to an Atlassian team, and that team has no Operations. | Turn on Operations for the team and plan again, or create the escalation by hand. |
| `link_gone` | An earlier run migrated the policy, and its escalation is not in the read of JSM this plan used. A plan that reads only PagerDuty uses an earlier read of JSM, which can be older than that run. | Plan again with a read of JSM first: a full `plan`, or `plan --only jsm`. Only if the escalation is still not found, create it by hand, or migrate the policy again from a separate workspace. |

When the read of JSM failed, the plan carries a blocker that names the cause. Every policy the plan would write says `JSM escalations were not read in full. Plan again.` Fix the cause and plan again.

The plan also notes what a created escalation does not carry over. These are information messages and need no action in the CLI.

| Message | What it tells you |
| --- | --- |
| `service_settings` | Services that use the policy have settings that change how an incident escalates: low urgency, urgency by severity, support hours, an acknowledgement timeout or auto-resolve. A JSM escalation holds none of them. |
| `services_other_team` | Services of another PagerDuty team use the policy. The escalation is created in the policy's team only. |
| `extra_teams` | PagerDuty lists more than one team for the policy. The escalation goes to the first. |
| `unused` | No PagerDuty service uses the policy. |
| `escalations_team_defaults_kept` | The run that enables Operations keeps the team's default routing. After migration, use `plan --review-defaults` to select and confirm a replacement. |
| `escalations_settings_not_migrated` | The on-call handoff notification setting and the tags of a policy are not migrated. |

## What apply sends

Each `escalations/<policy ID>` create depends on a verified account for every user and a successful live base and final timeline check for every schedule. Apply checks each distinct schedule’s ID, name, source, owner, time zone and enabled state again before sending the policy. For example, if a policy targets a user and a schedule and the schedule was disabled while the run was paused, the CLI sends no create request for that policy.

For a policy that targets only schedules, at least one verified final timeline must still have a current or upcoming responder when the CLI sends the create request. A later shift or an override can supply that coverage. An empty turn alone cannot.

An escalation that follows its PagerDuty team also comes after `teams/<team ID>`, which names the Atlassian team, and after `teams/<team ID>/operations` where the plan turns Operations on. A team that the run creates has no ID when the plan is made, so the escalation takes the team from that item's result.

| Message in the run report | Next action |
| --- | --- |
| `schedule_read_failed` | The pre-write schedule read failed. Refresh JSM and plan again. |
| `waiting_for_lookup` | Another create needs the same schedule check for a lookup. Check the named create in `run.md`. Once the lookup is resolved, resume again to recheck the schedule and process the waiting policy. |
| `no_remaining_responders` | No schedule has a current or upcoming responder in the verified window. Check the last staffed shift and overrides, then refresh both sides and plan again. |
| `escalation_not_sent` | The run stopped during the pre-write read. No create was sent. Make a fresh plan to try again. |
| `target_unavailable` | A user or schedule could not be verified. No escalation was created. Resolve the mapping or schedule check and refresh both sides before planning again. |
| `team_unavailable` | The run gave the policy's PagerDuty team no Atlassian team with Operations: the team was not created, or Operations was not turned on. No call was made. Check the team's items in `run.md`, then plan again. |
| `too_many_rules` | This run gave a user another Atlassian account than the one an earlier run linked, so the escalation takes more than 50 rules. No call was made. Plan again: the plan counts with the accounts of this run. |
| `name_taken` | JSM refused the escalation as a conflict with what the site holds, which is its answer to a name that is taken. Plan again to choose a free name, or create the escalation by hand under another name. |
| `repeat_refused` | The site's JSM plan has no repeat. State the site's actual plan with `--jsm-plan` and plan again. |
| `global_refused` | The site's JSM plan has no global escalations, which is the case on JSM Free only. State it with `--jsm-plan free`, set `--escalation-owner-team`, and plan again. The owner team alone is not enough: a Free site lists its global escalations, so a plan that is told another JSM plan sends the policy there again. |
| `global_unavailable` | The site does not take global escalations. Set `--escalation-owner-team` and plan again. |
| `team_without_operations` | Turn on Operations for the team and plan again. |

Use the same JSM plan for `plan`, `apply` and `resume`. Escalations planned for JSM Free are refused when the current plan is a paid one, and the reverse, because Free has neither global escalations nor repeat. An escalation that repeats is refused on JSM Standard too, which has no repeat.

## Verify the result

1. Open `artifacts/runs/<run-id>/run.md`. Each `escalations/<policy ID>` create that is done names the JSM escalation it made. The run's `mapping.csv` has one row for each, with the policy ID and the escalation ID.
2. Open each created escalation in JSM and compare it with the PagerDuty policy: who is notified, after how many minutes, and the repeat. Start with the policies that have a `round_robin` note or a repeat, because those rules are provisional.
3. Run `plan` again. Make the next plan after a run a full `plan`, because a plan that reads only PagerDuty reuses the earlier read of JSM. A migrated policy is now a `map` item with the ID of its escalation and makes no call. Renaming the escalation in JSM does not break the link. A later change to the PagerDuty policy is not carried over to the escalation.

The link is kept in the workspace. A plan from another workspace does not know the escalations this one created and proposes them again, with the policy ID added to each name.

If you [confirmed a team default](#review-the-team-default), verify that the existing default routing rule in JSM points to the chosen escalation. Otherwise, check the team's routing manually before relying on the migrated escalation.

## Roll back a policy

Use the IDs in the run report. Redirect any alert routing rules first. Remove or retarget each escalation that uses the schedule and confirm that no policy still references it before disabling or deleting the schedule. These are manual steps.

## Resume an escalation

An escalation waits for each user it notifies and each schedule’s `verify-active` check. For example, `escalations/PABC123` stays pending while `users/P7` waits for an invitation to be accepted. An escalation that follows its team also waits for the team to have Operations enabled.

On resume, the CLI repeats the live timeline check once per schedule needed by an unsent escalation or team default change, even if it passed before the pause. A temporary read error leaves the check pending. A change to the PagerDuty schedule’s time zone invalidates the plan. Refresh PagerDuty and plan again. A changed responder or an expired last shift can also block the change.

If a previous create using the same schedule got no answer, resume first uses the original check to look up that create. The waiting policy’s `waiting_for_lookup` message names the earlier create and the shared check. Once the lookup is resolved, resume again to recheck the schedule and process the waiting policies.

Use the exact item key from `run.md`.

| Command | When to use it |
| --- | --- |
| `jsm-ops-migrator resume` | A user is ready, a schedule read can be retried, or a create got no answer. Resume looks an unanswered create up and never sends it again. |
| `jsm-ops-migrator resume --skip-verify users/P7` | Stop waiting for P7. Every escalation that notifies P7 is then left out of this run with `target_unavailable`. The other escalations continue. A team that P7 is a member of continues without P7, and so do its escalations that do not notify P7. |
| `jsm-ops-migrator resume --skip-verify schedules/PS1/verify-active` | Stop retrying a pending schedule check. New policies that need this check are left out of this run. Other policies can proceed. |
| `jsm-ops-migrator resume --skip-create escalations/PABC123` | A create got no answer and the lookup found no escalation (`create_unresolved`). Check in JSM that the escalation is absent and wait at least ten minutes from the attempt. The next plan proposes the policy again. |

If a create got no answer, resume looks the escalation up by its name among the escalations that were not in the read of JSM the plan was made from. An escalation with the name counts as the one the create made only if it is enabled and has the description, the rules and the repeat of the create, or no repeat where the create has none. Someone else can make an escalation with that name after the plan read the site. One that differs, or two with the same name, leaves the item unresolved until you check JSM. [Requirements for uncertain creates](../commands.md#resume)

No other item in this build depends on an escalation, so a policy that fails or is skipped holds nothing else back.

## Plans from an earlier build

This build reads escalation policies, which earlier builds did not. `apply` refuses a plan with calls that an earlier build made: run `plan` again and review the new version. Finish an unfinished run with the build that started it before you upgrade the workspace.
