# Account roles

PagerDuty gives every user a base role. JSM Operations has four built-in roles: Owner, Admin, User and Stakeholder. A migrated user gets User with their JSM access. Of the other three, the JSM Operations API can give only Admin, so this step decides who gets it.

By default the plan reports roles and changes none. With `--account-roles assign`, it proposes the Admin role for each PagerDuty Account Owner and Global Admin whose Atlassian account an earlier run has verified.

## How PagerDuty roles map

| PagerDuty role (API value) | In JSM Operations | What the plan does |
| --- | --- | --- |
| Account Owner (`owner`) | Admin. No API gives the Owner role, and Admin is the closest. | One item per user. |
| Global Admin (`admin`) | Admin. | One item per user. |
| Manager (`user`) | User. | One manual task for all of them. PagerDuty gives this role by default, so give Admin by hand only to people who manage account-wide configuration. |
| Responder (`limited_user`) | User. | Nothing. |
| Observer (`observer`) | User. No read-only role can be given through the API. | One note for all of them. User lets them act on alerts, and it lacks the account-wide read access an Observer has. |
| Restricted Access (`restricted_access`) | User, which is wider. | One note for all of them. PagerDuty does not report permissions on single objects, so none is carried over. |
| Stakeholders (`read_only_user`, `read_only_limited_user`) | Not migrated unless you include them, and then User. | Nothing. See [Users](users.md). |

A user whose PagerDuty invitation is still pending is not migrated, so the step leaves that user out.

`mapping.csv` lists the PagerDuty role of every user, so you can filter it for the roles above.

## What is carried over and what is not

Carried over:

- An Account Owner or Global Admin becomes Admin when you plan with `--account-roles assign`. Without it, the plan lists them for you to give the role.
- Every other migrated user is a User.

Not carried over:

- The Owner role. JSM Operations keeps the owner it has.
- Read-only access. An Observer becomes a User, who can act on alerts.
- The permissions a Restricted Access user has on single objects.
- A Manager's account-wide rights, unless you give that person Admin by hand.
- Custom roles in JSM Operations. The step creates none and assigns none.
- Team roles. They are migrated with the teams, not here. See [Teams](teams.md).
- The roles of users who are not migrated: those whose PagerDuty invitation is pending, and stakeholders you did not include.

The step only ever gives Admin. It never lowers or removes a role, so an account that is already Admin or Owner in JSM Operations stays as it is.

## Report or assign

Set the policy before `plan`, as a flag, in `config.yaml` or as `JSM_OPS_MIGRATOR_ACCOUNT_ROLES`.

```yaml
account_roles: assign
```

| `--account-roles` | Account Owner or Global Admin with a verified account | Without a verified account |
| --- | --- | --- |
| Omitted or `report` | A manual item. The plan lists who needs Admin, and you give the role by hand. | The same manual item. |
| `assign` | An `update` item that names the account. Apply gives that account the Admin role. | A manual item that asks you to verify the user first. |

An account is verified when a run of the users step has finished for that user: the mapping was accepted, the account has JSM access, and Operations recognizes it. So assigning takes two rounds. Apply the user plan and resume any pending users. Then plan again with `--account-roles assign`, review the accounts the plan names, and apply.

The policy is read when the plan is made. `apply` and `resume` run what the reviewed plan holds, so they do not need the flag again. A new plan started from `review` repeats the policy of the plan on screen, unless you give `review` the flag.

To give the role by hand, an Operations admin changes the user's role in the JSM Operations user role settings. An organization admin can instead make the person an admin of the Jira apps in Atlassian Administration, which covers more than Operations. Either way, keep the person's JSM access.

## What apply sends

For each `update` item, apply sends one request:

| Call | Method and path | Body |
| --- | --- | --- |
| Give the account the Admin role | `POST /jsm/ops/api/{cloudId}/v1/roles/assign` | `accountId` of the verified account, `roleId` of `Admin` |

The Atlassian API token must belong to an Operations admin, and the site's JSM plan must include custom user roles. Not every site takes the Admin role through this API yet. Where it does not, the item fails with `admin_not_assignable` and nothing is changed.

A run records the role it gave. The next plan shows that user as a `map` item and sends nothing for them. If the user is later matched to another account, the plan proposes the role for the new account.

JSM Operations has no call that reads a user's role. For that reason the plan cannot tell who is an admin already, and it proposes the role for every Account Owner and Global Admin. Assigning the role to someone who has it changes nothing.

## Messages in the run report

| Message | What happened | Next action |
| --- | --- | --- |
| `admin_already` | The account is an admin through Atlassian Administration, which makes it an Operations admin. Nothing was changed, and the item is done. | None. |
| `admin_not_assignable` | The site does not take the Admin role through the API. | Give the role by hand. |
| `roles_not_allowed` | The API token may not assign roles. | Check that the token's user is an Operations admin and that the site's JSM plan includes custom user roles, then plan again. Otherwise give the role by hand. |
| `operations_user_missing` | Operations has no user for the account. | Check that the account still has JSM access on the site, then plan again. |
| `outcome_unknown` | JSM did not answer the request. | Run `jsm-ops-migrator resume` ten minutes later or more. Because the role cannot be read, resume sends the assignment again, up to three times in all. |

For the shared resume flags, run `jsm-ops-migrator docs commands`. [Command reference](../commands.md#resume)
