# Escalation policies

> This guide describes a step that is not in the CLI yet. It is here so that the behavior can be reviewed before the code that implements it.

An escalation policy migration gives each PagerDuty escalation policy one JSM escalation. Each escalation rule becomes one JSM rule for every user it notifies. A policy is migrated whole or not at all. Where JSM cannot hold a part of a policy, such as a schedule target, the plan leaves the policy to you and states the reason. An escalation with a part missing would look migrated until an incident needs that part.

## Choose whether the plan writes

Escalations follow the users. A plan without a [user provisioning policy](users.md#choose-who-provisions-access) is review only. It lists every policy with what the CLI would do and makes no call for escalations. Choose a policy and the same plan proposes the creates, which `apply` then makes, because each rule notifies an account that the run verifies.

```yaml
user_provisioning: scim
```

A policy with a PagerDuty team also follows its team. The same plan [migrates the teams](teams.md), and the policy's escalation is created in the Atlassian team that the plan creates or links for the policy's PagerDuty team. While teams are held back with `--teams review`, such a policy has no team to go to and is not migrated.

The plan also needs the site's JSM plan, which decides where a policy without a team goes and whether an escalation can repeat. A full `plan` asks for it or takes it from `--jsm-plan`. A plan that reads only PagerDuty (`plan --only pagerduty`) does not ask. If no JSM plan is saved or passed, that plan decides nothing for escalation policies and reports `escalations_need_jsm_plan`.

### Which endpoints does the CLI use?

PagerDuty is only read. Planning reads both accounts without changing them. Apply makes one call per escalation.

| When the escalations step calls it | Method and path |
| --- | --- |
| Read the PagerDuty policies with each rule's assignment strategy | `GET /escalation_policies?include[]=escalation_rule_assignment_strategies` |
| Read the PagerDuty services that use the policies | `GET /services` |
| Read the site's global escalations | `GET /jsm/ops/api/{cloudId}/v1/escalations` |
| Read which teams have Operations | `GET /jsm/ops/api/{cloudId}/v1/teams` |
| Read the escalations of each team that has Operations | `GET /jsm/ops/api/{cloudId}/v1/teams/{teamId}/escalations` |
| Create a global escalation | `POST /jsm/ops/api/{cloudId}/v1/escalations` |
| Create an escalation in a team | `POST /jsm/ops/api/{cloudId}/v1/teams/{teamId}/escalations` |

Preflight makes one more read. Its global escalations check lists one global escalation and reports the API as not available when the site answers 404 or 402. The plan reads the same two answers as a site without global escalations. A JSM Free site can answer that list and still refuse to create a global escalation, so on a site stated as `free` the check makes no read and says that JSM Free has no global escalations.

## What the CLI fills in

The plan reads each policy's **name, description, escalation rules with their delays and targets, repeat count and teams**. It reads which policy each service uses. On the destination site it reads the global escalations, the teams that have Operations and the escalations of each of those teams, so that a name it chooses is free.

| In PagerDuty | In the JSM escalation |
| --- | --- |
| Escalation rule that notifies users | One rule per user. Each rule notifies that user's verified Atlassian account if the alert is not acknowledged. A user that two rules notify at the same minute gets one rule. |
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

Turning Operations on gives a team an escalation of its own, and the team's default routing rule sends alerts to that one. The CLI leaves both as they are. JSM names that escalation `<team name>_escalation` when Operations is turned on, which is after the plan chose its names. The plan keeps that name free on the site: a policy with the same name gets its policy ID added, and the plan reports `name_changed`. The plan does not know a team name that reads as sensitive. A policy that takes the name of such a team's escalation is refused at `apply` with `name_taken`: plan again, and the new plan adds the policy ID. The plan reports `escalations_team_defaults_kept` with the number of escalations that go to such a team: a migrated escalation there gets no alerts until a routing rule names it.

### Provisional rules

Two mappings are **provisional** and may change in a later build. Check the escalations they produce before you rely on them.

| In PagerDuty | In the JSM escalation (provisional) |
| --- | --- |
| Round robin rule with more than one target | PagerDuty assigns the incident to one target in turn. A JSM rule notifies its one recipient, so the escalation notifies **every** target of the rule. Each such policy has a `round_robin` note with the rule numbers, and the plan raises the warning `escalations_round_robin`. A round robin rule with one target is carried over exactly. |
| Repeat | The escalation repeats as many times as the policy does. It waits as long as the delay of the policy's last rule before it starts again. It does not reset acknowledged and seen states between repeats, and it does not close the alert after the last one. |

## What you decide

**Which users an escalation can notify.** An escalation is created only when every user it notifies gets a verified account in the same run. Accept those users in the mapping review. [Review and approve user mappings](../review-user-mappings.md)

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
| `target_not_migrated` | A rule notifies a schedule, a user PagerDuty no longer lists, or a target of an unknown type. The plan can stage the schedule itself with `--schedules stage`, as the [schedules guide](schedules.md) describes. This step cannot yet name a schedule as the recipient of a rule, also where the plan stages it. | Create the escalation by hand. For a schedule the plan stages, use the staged schedule in it. Do not create the schedule again. |
| `delay_over_a_day` | A rule is reached more than 1440 minutes after the incident. A JSM rule waits at most 1440. | Create the escalation by hand with shorter delays. |
| `repeat_not_in_plan` | The policy repeats and the site is on JSM Free or JSM Standard, which have no repeat. The CLI never creates the escalation without its repeat. | Create it by hand, or plan again once the site is on JSM Premium or Enterprise, which have repeat. |
| `repeat_unsupported` | The policy repeats more than 20 times, or its last rule has a delay of 0. | Create the escalation by hand. |
| `too_many_rules` | The policy spreads into more than 50 JSM rules, one for each user a rule notifies. A JSM escalation holds at most 50. Users that an earlier run linked to the same Atlassian account count once. | Create the escalation by hand with fewer recipients, for example with a schedule or a team in place of single users. |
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
| `escalations_team_defaults_kept` | Some escalations go to a team that the plan turns Operations on for. That team's own escalation and default routing rule stay as they are. |
| `escalations_settings_not_migrated` | The on-call handoff notification setting and the tags of a policy are not migrated. |

## What apply sends

Each escalation is one item, `escalations/<policy ID>`, and one call. The item comes after `users/<user ID>` for every user the escalation notifies and takes each account from that item's result. The escalation is created with all of its rules or not at all.

An escalation that follows its PagerDuty team also comes after `teams/<team ID>`, which names the Atlassian team, and after `teams/<team ID>/operations` where the plan turns Operations on. A team that the run creates has no ID when the plan is made, so the escalation takes the team from that item's result.

| Message in the run report | Next action |
| --- | --- |
| `target_unavailable` | A user the escalation notifies ended the run without a verified account. No call was made. Resolve the user's mapping, then plan again. |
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

The CLI points no routing rule or team default at a created escalation. A team's own default escalation stays as it is, also in a team the run turned Operations on for. Until a routing rule of the team names the migrated escalation, the team's alerts go to its default escalation.

## Resume an escalation

Run `jsm-ops-migrator resume` after a pending user becomes ready. An escalation waits for every user it notifies. For example, `escalations/PABC123` stays pending while `users/P7` waits for an invitation to be accepted. An escalation that follows its team also waits for the team: its members wait for their users, Operations waits for the members, and the escalation waits for Operations.

Use the exact item key from `run.md`.

| Command | When to use it |
| --- | --- |
| `jsm-ops-migrator resume` | A user the escalation waits for is ready, or a create got no answer. Resume looks an unanswered create up and never sends it again. |
| `jsm-ops-migrator resume --skip-verify users/P7` | Stop waiting for P7. Every escalation that notifies P7 is then left out of this run with `target_unavailable`. The other escalations continue. A team that P7 is a member of continues without P7, and so do its escalations that do not notify P7. |
| `jsm-ops-migrator resume --skip-create escalations/PABC123` | A create got no answer and the lookup found no escalation (`create_unresolved`). Check in JSM that the escalation is absent and wait at least ten minutes from the attempt. The next plan proposes the policy again. |

If a create got no answer, resume looks the escalation up by its name among the escalations that were not in the read of JSM the plan was made from. An escalation with the name counts as the one the create made only if it is enabled and has the description, the rules and the repeat of the create, or no repeat where the create has none. Someone else can make an escalation with that name after the plan read the site. One that differs, or two with the same name, leaves the item unresolved until you check JSM. [Requirements for uncertain creates](../commands.md#resume)

No other item in this build depends on an escalation, so a policy that fails or is skipped holds nothing else back.

## Plans from an earlier build

This build reads escalation policies, which earlier builds did not. `apply` refuses a plan with calls that an earlier build made: run `plan` again and review the new version. Finish an unfinished run with the build that started it before you upgrade the workspace.
