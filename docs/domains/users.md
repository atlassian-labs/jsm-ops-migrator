# Users

A user migration answers three questions for each PagerDuty login. Which Atlassian account owns the email? Does it have JSM access on the destination site? Can Operations use that account? The plan proposes answers to the first two. A provisioning run verifies the third before it records the final PagerDuty ID → Atlassian account ID mapping.

## Choose who provisions access

SCIM (System for Cross-domain Identity Management) is a standard identity providers use to provision users and groups. Pick the policy based on **who grants JSM access on this site**. Set it before `plan`. [SCIM protocol](https://www.rfc-editor.org/rfc/rfc7644)

For example, if Sam needs access, choose `scim` when an identity administrator assigns Sam to a group that grants JSM. The CLI flags Sam for that administrator to provision. Run a fresh plan after the assignment takes effect. Choose `non-scim` when the organization allows the migration admin to invite Sam directly. In that flow the CLI proposes the grant, checks seats, and can send an email during an approved apply. In either mode, users who already have access can be verified without an invitation.

| `--user-provisioning` | Active exact match with target JSM access | Active exact match missing access | No match in the organization's directory |
| --- | --- | --- | --- |
| Omitted (review only) | Propose `map_existing` for review. | Propose `propose_access` for review. | `review_directory_miss`. Confirm the login. |
| `scim` | Verify an accepted `map_existing` mapping. | `identity_provider`. Have the provider grant access, then plan again. | `identity_provider`. Have the provider provision the user, then plan again. |
| `non-scim` | Verify an accepted `map_existing` mapping. | `propose_access`. Acceptance authorizes an emailed invitation to grant the matched account JSM access. | `propose_invite`. Acceptance authorizes an emailed invitation to the exact login, which may belong to an account outside the organization. |

Use `scim` when your identity provider manages the people in scope. For a mixed directory using `non-scim`, defer managed logins and have the provider provision them. In review-only mode, an accepted decision is kept in the approval receipt. To act on it, generate and review a plan with the intended provisioning policy.

For example, if the organization allows direct invitations, add the following setting to the workspace's existing `config.yaml` before running `plan`. This also supplies the policy if you return later to apply or resume the invitations. In a terminal, the review writes it for you: press `r` on its Overview, choose who grants JSM access and plan again.

```yaml
user_provisioning: non-scim
```

### Which endpoints does the CLI use?

Both policies use the same Atlassian endpoints to match a login and verify an approved account. The difference is who grants missing access. In `scim` mode, the identity provider handles provisioning outside the CLI. The CLI makes no SCIM request. In `non-scim` mode, the CLI can send an approved invitation through the organization Admin API.

| Policy | When the users step calls it | Method and path |
| --- | --- | --- |
| Both | Search the organization directory by email and read product access for the target site | `POST /admin/v2/orgs/{orgId}/directories/-/users/search` |
| Both | Check the mapped account's Jira application roles during verification | `GET /ex/jira/{cloudId}/rest/api/3/user?accountId={accountId}&expand=applicationRoles` |
| Both | Check that Operations recognizes the account once Jira access is active | `GET /jsm/ops/api/{cloudId}/v1/users/contacts?targetAccountId={accountId}` |
| `non-scim` | Read JSM agent seat capacity | `GET /ex/jira/{cloudId}/rest/api/3/applicationrole/jira-servicedesk` |
| `non-scim` | Find the target JSM workspace in the organization before inviting | `POST /admin/v2/orgs/{orgId}/workspaces` |
| `non-scim` | Send an approved invitation if the login still needs access | `POST /admin/v2/orgs/{orgId}/users/invite` |

The `/admin` calls use the organization API key. For a key created with scopes, Atlassian documents `read:workspaces:admin` for the workspace search and `read:orgs:admin` for the organization that `login` reads by its ID. It documents no scope for the directory user search or the invitation, and states that a call without a documented scope needs an API key without scopes. [Admin API scopes](https://developer.atlassian.com/cloud/admin/scopes/)

## What the CLI fills in

The plan exports one row per PagerDuty user, including exclusions. It reads the **user ID, login email, role and pending invitation state**. A pending PagerDuty invitation produces `exclude_pending`. The stakeholder roles `read_only_user` and `read_only_limited_user` produce `exclude_stakeholder` by default. To include specific stakeholders, supply their PagerDuty IDs, for example `plan --include-stakeholders P1,P2`. This makes them candidates for **standard JSM access**, which can consume an agent seat. An unmatched stakeholder ID is a plan warning.

PagerDuty roles guide eligibility. Even a PagerDuty owner or admin selected for a grant receives the standard JSM product role. The Admin role in JSM Operations is a separate step. [Account roles](account-roles.md) An unrecognized role, missing invitation state, or invalid or withheld email produces a `review` row. When pagination caps a user export, the CLI tries to recover distinct users through team and name searches. An incomplete export blocks apply.

For each eligible login, the CLI searches the organization's directories for an exact, case-insensitive email match and checks JSM product access for the **specific destination site**. It fills in `proposed_account_id` and `target_jsm_access` when it can confirm them, then sets `proposed_action` and explains it in `reason`. A blank access cell means unknown. Keep these fields as exported. The operator fills in **only `review_decision`**.

| Other proposal | What the reviewer should do |
| --- | --- |
| `review_ambiguous`, `review_incomplete` | Resolve conflicting or incomplete directory records, then refresh the plan. |
| `review_inactive`, `review_access` | Check whether the account and organization membership are active and whether the site grants JSM access. |
| `refresh_lookup` | Refresh the destination read with `plan --only jsm` or run a full plan. A prior snapshot may lack a lookup for a new or changed email. |
| `review`, `exclude_pending`, `exclude_stakeholder` | Read the row's reason. Correct the source data or stakeholder selection and plan again if the person should be included. |

## What the admin approves

Enter `accept` only when offered in the row. Use `defer` for a decision to revisit or `skip` to exclude that user from this plan. Both leave the user's access and verification actions out of this run. Import every row, including exclusions, using `plan approve-mappings`. Changing a proposed email or account ID requires correcting the source or directory data and planning again. For a worked example, run `jsm-ops-migrator docs review-user-mappings`. [CSV walkthrough and approval receipt](../review-user-mappings.md)

For example, suppose `P7` is missing from the directory in a non-SCIM plan. The reviewer confirms the exact login and accepts `propose_invite`. Apply can now execute `users/access/P7` to send the invitation. The dependent item `users/P7` uses the returned account ID to check readiness. If the person already has JSM access at planning time, an accepted `map_existing` needs only the readiness check.

## What apply sends and verifies

An invitation requires a paid subscription and can consume one JSM agent seat. The Jira credential needs **Browse users and groups** and, for scoped tokens, `read:jira-user`. Reading seat capacity requires **Administer Jira** and `manage:jira-configuration` for scoped tokens. Reading another user's Operations contacts requires Jira admin or Operations admin access. The org key needs directory search and, for invitations, workspace discovery and invite access. [Organization invitations API](https://developer.atlassian.com/cloud/admin/organization/rest/api-group-users/) · [Jira application roles](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-application-roles/)

1. **Check the approved batch.** The non-SCIM plan shows the maximum seats needed if every proposed grant is accepted. If the CLI cannot read capacity, it writes a blocker to the plan. A possible shortfall produces a warning. Apply checks the approved invitations against current identities, the target workspace and remaining capacity. If the approved grants exceed available seats, it stops before sending invitations.
2. **Grant access if still needed.** The CLI rechecks the individual login. For a grant, it sends one invitation to the reviewed email, selects the destination JSM site, requests the `atlassian/user` product role and enables email notification. It records the returned account ID. An existing matched account that acquired access in the meantime can proceed to verification without another invitation. A changed identity needs fresh review.
3. **Verify the account.** The CLI checks Jira access and whether Operations recognizes the account through its contacts endpoint. An empty contacts list can pass this check. Only a ready user is recorded in the run's `mapping.csv`. The plan's `mapping.csv` still holds the original proposals.

## Resume user access

Run `jsm-ops-migrator resume` to check pending users once and continue eligible work. Keep `user_provisioning: non-scim` set while the run has approved invitations left to send.

| Message in the run report | Next action |
| --- | --- |
| `invitation_pending` | Ask the person to accept the invitation, then run `resume`. |
| `ops_user_pending` | JSM access is active. Run `resume` after Operations has had time to provision the user. |
| `identity_changed` | Verify the current login and access, then review a fresh plan. |
| `access_unavailable` | Inspect the invitation's journal entry in the run report. Its dependent readiness check had no established account to verify. |

Use the exact item key from `run.md`. For example, these two items for the same person have different effects.

| Command | When to use it |
| --- | --- |
| `jsm-ops-migrator resume --skip-create users/access/P7` | Leave P7's unsent invitation for a future plan. Its dependent check cannot establish a mapping. If the invitation was already attempted, follow the checks for an uncertain create before skipping it. |
| `jsm-ops-migrator resume --skip-verify users/P7` | Stop waiting for P7's pending readiness check. P7 gets no verified mapping in this run. Review any access already granted because it may still consume a seat. |

For the shared resume flags, run `jsm-ops-migrator docs commands`. [Requirements for uncertain creates](../commands.md#resume)
