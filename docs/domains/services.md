# Services

A PagerDuty service becomes a JSM service with the same description and, unless you give it another, the same name. PagerDuty has neither a tier nor a kind of service to read, so every service is created as a **Software Service of Tier 3**. Adjust both in JSM afterward. The service's PagerDuty team becomes its **owner team** and its **responders**. A service the site already has is linked and stays as it is.

The CLI reads and writes services through the site's GraphQL API, with the Atlassian account email and API token. [Atlassian GraphQL API](https://developer.atlassian.com/platform/atlassian-graphql-api/graphql/)

## Before you plan

Services need no user provisioning policy. A plan made with the default settings proposes them, and `apply` creates the ones it proposes to create. `apply` still asks for the plan's user mappings to be reviewed first, as for any plan.

| Requirement | Why |
| --- | --- |
| An API token the GraphQL API accepts for services | The pre-flight check `Services API` makes the two reads the plan needs: the site's services, and its teams that have Operations. If it names a read that the credential is not allowed to make, and the API token has scopes, use one without. The API does not take OAuth credentials for these calls. The check does not stop the plan. A read the API refuses is then the blocker `services_jsm_read`. |
| A JSM plan that has services | No API reports a site's plan, so the CLI goes by the one you state with `--jsm-plan`. On a site stated as `free`, the check says that JSM Free has no services, the services step reads nothing from the site, and the plan creates nothing: it lists each PagerDuty service to create by hand. A plan that has calls for services, made while another plan was stated, is not applied on a site stated as `free`: `apply` stops before the run starts, and the review of its user mappings stops too. `resume` stops while the run has a call for services without a result, and goes on with a run that has none. `apply` also stops before the run starts when a plan that has services is stated and the site itself answers the check that its plan has none. `resume` and the review of the user mappings do not. See [What apply sends](#what-apply-sends). |
| The owner team migrated in this workspace, with Operations | A service's owner is found through the link from its PagerDuty team to an Atlassian team, which a run records when it [migrates the team](teams.md). A team that only exists in JSM is not enough. Only a team with Operations can own a service. Until both hold, the service waits. |

Teams are migrated only in a plan that has a [user provisioning policy](users.md#choose-who-provisions-access). So a migration with teams takes two plans. The first one migrates the teams, and creates the services that have no PagerDuty team. Apply it, then plan again without `--only pagerduty`, so that JSM is read again: that plan creates the services of the teams the run migrated, each with its owner. Until a run has migrated its team, a service that has a PagerDuty team keeps waiting: in a workspace that only plans with the default settings, and while the team is left out of the team migration. Once a run has migrated the team, a plan made with the default settings creates the service too.

## What the plan proposes

Run `jsm-ops-migrator plan`. Each PagerDuty service gets one item, `services/<PagerDuty ID>`. A service whose owner the run sets gets a second one, `services/owner/<PagerDuty ID>`, which runs after the first.

The plan follows the first line that fits a service, from the top. Two of your choices come before the lines. A service you name in `--create-services` is never linked by its name, so the three lines on a JSM service of the same name pass it over, and a name you give it there counts in place of its PagerDuty name. An owner you name that is not one of the service's PagerDuty teams is the blocker `owner_choice_invalid`, and a service the plan would create is then `manual`.

| PagerDuty service | Proposal |
| --- | --- |
| Excluded or deferred by you | `skip`. Your own choice needs no warning. |
| Disabled or in maintenance | `skip`. One warning, `skipped_by_status`, lists them. |
| A status this build does not know | `manual`, with the task `status_unknown`. |
| Any other service on a site stated as `free` | `manual`. One message, `free_plan`, says why. |
| The JSM read cannot say whether the site has the service | `manual`, with a blocker. See **Reads** below. |
| Linked to a JSM service by an earlier run | `map`. Nothing to accept. |
| No name, or a name the workspace cannot store | `manual`, with the task `name_missing` or `name_withheld`. |
| Same name as another PagerDuty service, by the name it has in PagerDuty or the one you gave it | `manual` for each of them, with the task `name_not_unique`. |
| Same name as one JSM service | `map`, with the warning `matched_by_name` to accept. The JSM service is not changed. |
| Same name as several JSM services | `manual`, with the blocker `several_services_match`. |
| Same name as a JSM service that stands for another PagerDuty service | `manual`, with the blocker `service_linked_elsewhere`. |
| A name over 255 characters that, cut to fit, another service has | `manual`. See **Names** below. |
| In `--create-services`, under a name a JSM service has | `manual`, with the blocker `create_name_in_use`. See **A name of its own** below. |
| No PagerDuty team | `create`, without an owner. |
| Several PagerDuty teams | `manual`, with the blocker `owner_choice_required`, until you name the owner. |
| Owner team not migrated, or without Operations | `skip` for now, with the task `owner_team_not_migrated` or `owner_team_without_operations`. Where the JSM read is older than the run that linked the team, the task is `owner_team_read_older_than_link`. |
| One PagerDuty team, or the one you named | `create`, then the owner. |

**Names.** Names are compared whole, without regard to letter case or to the spaces around them. A JSM service stands for the one PagerDuty service a run linked it to, so the plan links no other to it. A name longer than 255 characters is cut to fit when the service is created, and the plan says so with `name_truncated`. A cut name never links a service. Where a JSM service already has the cut name, the plan stops with the blocker `cut_name_in_use`, or with `create_name_in_use` for a service in `--create-services`. Where another PagerDuty service has it, the service whose name is cut is `manual`, with the task `cut_name_not_unique`.

**A name of its own.** Atlassian's guide for creating a service asks for a name that is unique in the site's schema. The plan therefore creates no service under a name the site already has, and no two services under one name, without regard to letter case. To create a service whose name is taken, give it a name of its own: `--create-services "PSVC4=Reports EU"` creates the JSM service `Reports EU` for the PagerDuty service `PSVC4`. Among the PagerDuty services, the service then counts under that name and not under its PagerDuty name, so two services of one name can be named apart. A service you list there without a name is not linked by its name and gets no other: where the site has its name, the plan stops with the blocker `create_name_in_use`, as it does for a name you gave that the site has.

A name you give is only the name of a create. It links nothing, and a service that a run has linked stays linked, whatever name the entry gives it. It does not stand in for a name that PagerDuty does not give or that the workspace cannot store: such a service stays `manual`. The run that creates the service records the link, and later plans of this workspace find the service by it, whatever its name. Another workspace has no such link and knows the service by its PagerDuty name alone, so it does not find a service that was created under another name. Exclude the service there, or rename it on one side until the names match and the plan offers the link.

**Linked services.** A linked service keeps what it has. Where its owner is not the team that owns the service in PagerDuty, the plan says so with `owner_differs` or `owner_not_set` and leaves it. A service that a run of this workspace created is the exception: while it has no owner team, the plan adds the owner item for its PagerDuty team, or says with the task `owner_outstanding` what the owner waits for. If the site no longer has the JSM service a run linked, the plan says `linked_service_gone` and treats the PagerDuty service as one no run has linked.

**Sensitive text.** The workspace stores no text that looks like it holds a phone number or a credential, so such a name or description is withheld. A service with such a name is `manual`. A service with such a description is created without it, and the task `description_withheld` asks you to add it in JSM by hand. A phone number counts with a country code, in the grouped forms people write it in without one, and as a run of digits after a word such as `phone`, `tel` or `mobile`. The check can err both ways. A name with several short groups of digits, such as `web-01-02-03-04-05`, is taken for a phone number. A grouped number of fewer than nine digits, such as a local number of seven, and a run of digits with no such word before it are kept: change such a text in PagerDuty before you plan if it must not be stored.

**Reads.** `plan --only pagerduty` builds on the latest JSM read. The plan does not create a service from a read that cannot hold what it needs, and says which read that is. The first three are blockers, and under `jsm_read_older_than_skip` the item stays `create`. The last one is a task, and its service waits:

| Message | The JSM read |
| --- | --- |
| `services_not_read` | Holds none of the site's services: it was made while the site was stated as `free`, or the site answered that its plan does not include services. |
| `jsm_read_older_than_link` | Is older than the run that linked the service and does not hold its JSM service, as with a service that run created. |
| `jsm_read_older_than_skip` | Is older than the run in which you skipped the create beside services of its name. |
| `owner_team_read_older_than_link` | Is older than the run that linked the service's owner team, so it cannot say whether the team has Operations by now. |

Plan again without `--only`, or with `--only jsm`. If the site answers again that its plan does not include services, see `services_not_read` under [Messages to act on](#messages-to-act-on).

One call is planned from such a read all the same: the owner of a service an earlier run created, for which the read lists none. Its item says that the read is from before the run that linked the service last. `apply` reads the service before the call, and sends nothing if the service has its owner by now (`owner_present`).

The site's stated plan is checked for `plan --only pagerduty` too, so `Free` is read as `free` and a value that is no plan stops the command. With no plan stated, such a plan goes by what the JSM read holds.

## Your choices

The plan cannot make these decisions, so you state them before it is made. Pass them to `plan`, or keep them in the workspace's `config.yaml`. A choice passed only on the command line applies to that command, and to a plan that repeats its plan from the review.

The form that `r` opens in the review does not ask for these choices. A plan started there repeats the ones the plan on screen was made with, flags included, and not what `config.yaml` or the environment say by then. The form names the choices the new plan is made with, and says when `config.yaml` or the environment sets a repeated choice to another value. To change one, give its flag to `review`, which comes first, or run `plan`, which reads `config.yaml` and the environment again. A flag you give `review` that cannot be read is named there without its value, and the plan started from the form stops at it, as `plan` does. A plan of the contacts or of the notification rules has no services step and records no choices, and a plan made by an earlier version of the tool did not record them either: a plan started from the review of one takes them from `config.yaml`, from the environment, or from the flags of the command that opened the review, and the form names none.

| Flag | Value |
| --- | --- |
| `--service-owners` | Comma-separated `SERVICE=TEAM` pairs of PagerDuty IDs: the owner of each service that has several teams. |
| `--exclude-services` | Comma-separated PagerDuty service IDs that are not migrated. |
| `--defer-services` | Comma-separated PagerDuty service IDs to leave for a later plan. |
| `--create-services` | Comma-separated entries, each a PagerDuty service ID or `ID=NAME`: the services to create and not to link by their name, and the name each one is created under. |

```yaml
service_owners: PSVC5=PT2
defer_services: PSVC7,PSVC8
create_services: PSVC4=Reports EU
```

A setting that cannot be read stops the command: a pair that is not `SERVICE=TEAM`, two owners for one service, a service in more than one of the three lists, or an ID that looks like it holds a phone number or a credential. In `--create-services`, so does a service listed twice, with two names or with and without one, and a name that is empty, longer than 255 characters, or that looks like it holds a phone number or a credential. A name is taken without the spaces around it. It cannot hold a comma, which separates the entries: what follows a comma is read as the next entry. The command stops where that cannot be read as an entry, or looks like it holds a phone number or a credential, alone or read with the name before it. An ID that matches no PagerDuty service is the warning `choice_unmatched`. An owner that is not one of the service's PagerDuty teams is the blocker `owner_choice_invalid`.

## What apply sends

| Item | Call | What it sends |
| --- | --- | --- |
| `services/<ID>` | `createDevOpsService` | Name, description, Tier 3, the Software Services type and the owner team as responders. |
| `services/owner/<ID>` | `createDevOpsServiceAndOpsgenieTeamRelationship` | The owner team. The API takes the owner only as a call of its own. |

A `map` item makes no call. The run records the link, and later plans go by it.

If the API refuses the owner of a service this run created, the CLI deletes that service with `deleteDevOpsService`, so that no service is left half made. It reads the service first and leaves one that has an owner after all.

A service that an earlier run created is never deleted. Before its owner call, the CLI reads the service, and sends the call only when the site still has the service without an owner. If the API refuses that call, the service stays as it is.

When the API's rate limit refuses a call, the CLI waits until the time the API names and sends the call again.

`apply` does not start a run of a plan that has calls for services in two cases. Nothing is written, and the plan stays to apply.

| The site | Next action |
| --- | --- |
| Is stated as `free` | State the plan the site has with `--jsm-plan`. |
| Answers the pre-flight check `Services API` that its plan has no services | Apply the plan once the site has services again. |

In both cases, a plan made while the site is stated as `free` lists each service to create by hand.

`resume` stops on a site stated as `free` while the run has a call for services without a result: one that was not sent yet, or one whose answer was lost. It sends nothing. State the plan the site has with `--jsm-plan`, and the run goes on. If that plan is JSM Free, see the next paragraph. A run whose calls for services all have a result goes on while the site is stated as `free`.

The site's own answer does not stop `resume`. A run that has started ends only by going on, and `plan` refuses until it has ended. The check shows its warning, and the run goes on. A call for services that the site refuses is recorded as failed with its item (`call_failed`), and the run carries on with the calls that do not depend on it. Once the run has ended, plan again. If the site is on JSM Free, state it with `--jsm-plan free`, and the plan lists each service to create by hand. While the run still has a call for services without a result, do not state it: `free` stops `resume` then, so resume with the JSM plan stated as it was for `apply`.

## Messages to act on

These are the messages of a plan. Its `risk-queue.md` lists each one with the item it is about.

| Message | Next action |
| --- | --- |
| `owner_choice_required` | Name the owner with `--service-owners SERVICE=TEAM`, or leave the service out with `--defer-services` or `--exclude-services`. |
| `owner_choice_invalid` | Correct `--service-owners`: the team it names is not one PagerDuty lists for the service. |
| `matched_by_name` | Accept the warning to link the two. To create a service of its own instead, give it a name the site does not have with `--create-services ID=NAME`. |
| `several_services_match`, `service_linked_elsewhere` | The plan links nothing. Create a service under a name the site does not have with `--create-services ID=NAME`, or leave the service out. |
| `cut_name_in_use` | If the two are the same service, shorten the name in PagerDuty to the JSM service's name, and the next plan offers the link. Otherwise give the service a name of its own with `--create-services ID=NAME`, or leave the service out. |
| `create_name_in_use` | The site already has a service of the name this one would be created under. Give the service a name of its own with `--create-services ID=NAME`. Where the message offers it, take the service out of `--create-services` to link the two. Or move it to `--defer-services` or `--exclude-services` to leave it out: a service is in one of the three lists alone. |
| `name_not_unique`, `cut_name_not_unique` | Rename or shorten the services in PagerDuty, give all but one of them a name of its own with `--create-services ID=NAME`, or leave all but one of them out. |
| `name_missing`, `name_withheld` | Name or rename the service in PagerDuty and plan again. Or create it in JSM by hand and exclude it with `--exclude-services`. |
| `description_withheld` | Add the description in JSM by hand. |
| `status_unknown` | Check the service in PagerDuty. One that is enabled there can be created in JSM by hand. |
| `owner_team_not_migrated`, `owner_team_without_operations` | Apply a plan that migrates the team: its run links the team and turns Operations on for it. Then plan again. The team's own item, `teams/<ID>`, says what a plan does with the team. |
| `owner_team_read_older_than_link` | Plan again without `--only`, or with `--only jsm`. |
| `owner_outstanding` | An earlier run created the service, and it has no owner team. Do what the message names, then plan again, or set the owner in JSM. |
| `skipped_by_status`, `choice_unmatched` | Accept the warning. For `choice_unmatched`, correct the IDs first if one is mistyped. In `--create-services`, such an ID can be what follows a comma inside a name. |
| `services_jsm_read`, `services_pagerduty_read` | A read failed. Fix the cause the message names, then plan again. Until then the plan is built from an incomplete read, so do not act on what its items say of the site. |
| `services_not_read` | Plan again without `--only`, or with `--only jsm`. If the site has no services, state its plan with `--jsm-plan free`. |
| `jsm_read_older_than_link`, `jsm_read_older_than_skip` | Plan again without `--only`, or with `--only jsm`. |
| `custom_fields_not_read`, `custom_fields_not_listed` | The plan could not list custom field values. Look them up in PagerDuty, or plan again. |

## Resume a service

A call whose answer was lost is not sent again. The CLI looks it up at once. If that does not settle it, the run ends unfinished, and `plan` refuses until the run is finished. Run `jsm-ops-migrator resume`, which looks the call up again. It does not look a call up while the site is stated as `free`. See [What apply sends](#what-apply-sends). While the site answers that its plan has no services, the lookup cannot read the site's services. The call then stays without a result, and the run unfinished, until the site has services again.

For an owner, the lookup reads the service. If the service has the planned owner, the item is done.

For a create, the lookup searches for services of the name the create used that the site did not have when the plan was made. The name is all that ties such a service to the create, so the lookup never takes one for the run's own. A create that lost its answer ends only when you skip it:

```sh
jsm-ops-migrator resume --skip-create services/PSVC1
```

After a resume, the item's entry in `run.md` says what the lookup found and from when the create can be skipped, at least ten minutes after the attempt. The skip looks the create up once more.

| Message in the run report | Next action |
| --- | --- |
| `call_failed` | The call was refused or could not be made. Read the reason beside it, fix the cause and plan again. |
| `call_failed` on `services/<ID>`, where the reason is that a service of the name exists | The JSM read the plan was built from held no service of that name. Plan again without `--only`, or with `--only jsm`, so that JSM is read again. The new plan offers to link the two by the name. It stops with `create_name_in_use` for a service in `--create-services`, and with `cut_name_in_use` for a name that was cut to fit. |
| `declined` | The item made no call, because the item it depends on did not end as done. Act on that one. |
| `rolled_back` | The owner could not be set, so the service this run created was deleted. Read the reason beside it, then plan again. |
| `rollback_not_made`, `rollback_failed` | The owner could not be set and the service is still there. Check it in JSM. While it has no owner team, the next plan sets the owner. |
| `owner_not_made` | The owner of a service an earlier run created could not be set. Read the reason beside it. Set the owner in JSM, or fix the cause and plan again. |
| `owner_taken` | Another team owns the service by now, so nothing was sent. Check its owner in JSM. |
| `service_gone` | The site no longer has the service. Plan again. |
| `owner_present`, `owner_not_sent` | No call was made: the service had the owner already, or the run was stopped before the call was sent. After `owner_not_sent`, plan again. |
| `outcome_unknown` after `apply` | The answer to the call was lost. Run `resume`, then read the entry again. |
| `create_unresolved` on `services/<ID>` | The site has no service of the name that it did not have before. Verify in JSM that the create made none, then pass the key to `resume --skip-create`. |
| `outcome_unknown` on `services/<ID>` after `resume` | The site has services of the name that it did not have before, and the entry lists them. Keep the one this run made, or delete it in JSM. Leave what someone else made. Then pass the key to `resume --skip-create`. For a service in `--create-services`, see below. |
| `create_unresolved` on `services/owner/<ID>` | The service does not have the planned owner. Check it in JSM, then pass the key to `resume --skip-create`. While the service has no owner team, the next plan sets the owner. |
| `outcome_unknown` on `services/owner/<ID>` after `resume` | The site says that the service has an owner and does not name it. Check the owner in JSM, then run `resume` again. |
| `create_skipped` | Plan again. The new plan goes by what the site has then. |
| `create_skipped_unattributed` | Plan again without `--only`, or with `--only jsm`. The plan offers to link a service you kept by its name, and creates the service again if you deleted it. For a service in `--create-services`, see below. |

A service that a plan links by its name is not the run's to change, so the CLI does not set its owner. After `create_skipped_unattributed`, set the owner in JSM once the service is linked. To have the CLI set it, delete the service in JSM before you plan.

A service in `--create-services` is not linked by a name. If its create lost its answer and the run made the service, delete that service in JSM, and the next plan creates it again. While the site has a service of that name, the next plan stops with `create_name_in_use`.

For the shared resume flags, run `jsm-ops-migrator docs commands`. [Requirements for uncertain creates](../commands.md#resume)

## What is not migrated

A JSM service has no place for these PagerDuty settings. Each item's summary names the ones its service uses, and `settings_not_migrated` counts them.

- Urgency rules that can make an incident low urgency, the acknowledgement timeout and auto-resolve. These change how PagerDuty escalates an incident.
- Scheduled actions, alert grouping, auto-pause of notifications, integrations, add-ons and response plays.

Custom fields are not migrated either. The plan reads their values and lists them with each service as `custom_fields_not_migrated`, each name and value in quotation marks. On an account that defines service custom fields, this takes one PagerDuty call for each service. A failed call never makes the read of the services incomplete: the plan says for which services it could not list the values. After five failed calls one after another, or one that PagerDuty answers as unauthorized, the read stops asking for them. Where the read stopped asking, or got the values of no service, the plan says for how many services it has no values, not for which.

A value is not stored, and the plan says so in its place, when it looks like it holds a phone number or a credential, or when the field's name says that it holds one, as a field named for a routing key or a phone does.

Service dependencies, business services, event rules, event orchestration and maintenance windows are not read. The plan says so once, with `related_data_not_migrated`.

JSM keeps an escalation with a team, not with a service. The escalation policy a PagerDuty service uses belongs with the service's owner team, which the escalation policy migration takes from this step. That migration is planned.
