# User notifications

This domain covers how and when a responder is contacted. A **contact method** identifies a way to reach the user, such as a phone number for SMS. A **notification rule** chooses when to use a method, for example sending an SMS five minutes after a high-urgency incident is assigned. Review the rule together with the method it references. [PagerDuty user profile](https://docs.pagerduty.com/account-admin/user-profile)

## What this build supports

During user access verification, the CLI reads the Operations contacts endpoint to check whether the target account is ready. An empty contacts list can pass that check. After applying the identity plan, use the same workspace to preview contacts for users whose Operations mappings were verified. A pending identity review keeps its version and approval. The preview uses the mappings verified by earlier runs.

```sh
jsm-ops-migrator plan --contacts --workspace "$WORKSPACE"
```

The preview reads PagerDuty and the mapped users’ JSM contacts and rules. In a terminal it ends in the review of what it proposes, and `jsm-ops-migrator review` opens that again: its Items show which contacts can be reused or added and which notification rules can migrate. Without a terminal, `plan.md` in the printed directory holds the same. Contact rows identify the method and PagerDuty ID. Destinations and device details stay private. A failed user read produces a blocker and leaves the other users’ results available for review.

To refresh one side, add `--only pagerduty` or `--only jsm`. The current `--jsm-plan` determines which rules and contact methods the preview proposes, including when it reuses a saved JSM read. Planning reads both accounts without changing them. If every row is marked manual or skipped, the CLI reports a read-only preview.

Contact plans compare with the previous contact plan. An unchanged plan can reuse its version after an identity review. Read-only previews have no mapping CSV or acceptance file.

## Apply contact methods

Apply can reuse a matching contact or create a supported email, SMS or voice contact. Review the warnings in `risk-queue.md` before accepting the plan. When the plan includes disabling an untouched New Alert rule, **alert delivery through that rule stops until you re-enable it or activate replacement rules**. The CLI disables the rule before creating contacts and requests that JSM leave them out of the default rule. If the plan preserves the existing rules, adding email or voice may add an immediate notification step.

Set `VERSION` to the version you reviewed. Open that version’s `acceptance-template.yaml` and fill in a reason for each warning. Keep the plan hash and warning IDs. Apply reads the completed file from the plan directory. Use the same JSM tier for plan, apply and resume.

```sh
jsm-ops-migrator apply --workspace "$WORKSPACE" --version "$VERSION"
```

If all contact creates fail after the CLI disables New Alert, the run report identifies the affected user. Check the user’s alert delivery and re-enable New Alert in JSM if replacement rules are not ready.

Apply checks the mapped account, rereads the source destination and checks JSM for a match before creating a contact. After an interrupted create, run `resume` in the same workspace to look up that contact. Users complete any required phone verification in JSM. Plan notification rules after the contact mappings are recorded.

If a run is waiting for the Operations account, follow the recovery instructions in `jsm-ops-migrator docs users`. [Resume user access](users.md#resume-user-access)

## Stage notification rules

After applying the contact plan, use the same workspace to plan rules for the mapped contacts:

```sh
jsm-ops-migrator plan --notification-rules --workspace "$WORKSPACE"
```

Open the version’s `plan.md`. On paid tiers, the staging plan groups High urgency and Low urgency steps into separate rules. It shows the contact IDs, step delays and any rounding of handoff reminders. Handoffs with the same event, contact and rounded time share one rule.

Apply the reviewed version to stage paid-tier rules disabled. If PagerDuty changes, a new staging plan can update the delivery steps on a disabled rule or re-create a deleted rule. Restaging keeps the rule’s current JSM name and conditions and replaces its steps with those shown in the plan. To keep steps you added in JSM, review them in the activation plan.

If the user already has customized JSM rules when migration begins, the contact preview, staging plan and activation plan all skip rule migration for that user. Renaming even one default, such as Acknowledged Alert, counts as customization. The workspace uses the JSM snapshot reviewed before its first contact or rule write, so a step JSM adds during contact creation does not change that decision.

For users who started with empty or untouched rules, later edits are reviewed per event. On paid tiers, restaging shows the current delivery steps and reminders alongside their proposed replacements. Activation keeps the operator’s edits to staged rules. A skipped contact has an omission reason, and a rule waiting on a mapping names the contact to resolve.

On Free, staging previews changes to the existing Schedule Start and Schedule End defaults. Handoff delivery continues with its current settings until you apply the activation plan. Each event gets the union of the mapped contacts and rounded advance times. Every listed contact receives every selected reminder. Free skips High and Low urgency.

If JSM rejects an additional rule because of a plan limit, inspect the run for rules already written. Generate a fresh plan for the site’s actual tier before cutover.

## Activate staged rules

Ask each user to verify their SMS and voice contacts in JSM. The contacts API reports whether delivery is enabled. Phone verification also needs confirmation from the user. On paid tiers, check whether central notifications override personal rules and whether High urgency needs a priority condition so lower priorities can reach Low urgency.

```sh
jsm-ops-migrator plan --activate-notification-rules --workspace "$WORKSPACE"
```

Open the new version’s `plan.md`. On paid tiers, activation enables the staged rules with their reviewed JSM steps and conditions, including changes you made in JSM. When all replacements for a handoff event are ready and active, the CLI can disable that event’s untouched default. On Free, activation updates each applicable default’s steps and reminders and enables it in one request. A contact awaiting verification keeps the affected rule available for manual review.

If this workspace disabled New Alert during contact creation, the plan offers to restore it even when no urgency replacement is ready. With migrated urgency rules, verify their conditions and the final fallback order in JSM because the API can truncate reported positions.

Record a reason for each delivery warning in the version’s `acceptance-template.yaml`, then apply the version you reviewed using the same workspace and JSM tier.

```sh
jsm-ops-migrator apply --workspace "$WORKSPACE" --version "$VERSION"
```

If a run is interrupted, use `resume` in the same workspace. Check the user’s delivery settings and the run report before retrying or making a new plan. If cutover must be reversed, re-enable the previous defaults in JSM and disable the migrated rules. For a Free handoff default, restore its previous contact steps and reminder times as well.
