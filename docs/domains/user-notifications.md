# User notifications

This domain covers how and when a responder is contacted. A **contact method** identifies a way to reach the user, such as a phone number for SMS. A **notification rule** chooses when to use a method, for example sending an SMS five minutes after a high-urgency incident is assigned. Review the rule together with the method it references. [PagerDuty user profile](https://docs.pagerduty.com/account-admin/user-profile)

## What this build supports

During user access verification, the CLI reads the Operations contacts endpoint to check whether the target account is ready. An empty contacts list can pass that check. After applying the identity plan, use the same workspace to preview contacts for users whose Operations mappings were verified. A pending identity review keeps its version and approval. The preview uses the mappings verified by earlier runs.

```sh
jsm-ops-migrator plan --contacts --workspace "$WORKSPACE"
```

The preview reads PagerDuty and the mapped users’ JSM contacts and rules. Open `plan.md` in the printed directory to see which contacts can be reused or added and which notification rules can migrate. Contact rows identify the method and PagerDuty ID. Destinations and device details stay private. A failed user read produces a blocker and leaves the other users’ results available for review.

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

Open the version's `plan.md`. A paid plan groups the reviewed steps into High urgency and Low urgency rules, in that order. Each handoff produces a schedule-start rule, a schedule-end rule, or both. The review names the contact IDs, step delays and reminder times. A missing contact mapping requires another contact plan. Users with customized rules keep their settings.

On Free, the plan updates the existing Schedule Start and Schedule End defaults for the events present in PagerDuty. Each event gets the union of the mapped contacts and rounded advance times. Every listed contact receives every selected reminder. The default email and immediate reminder appear only when a source rule calls for them. Free reports High and Low urgency as skipped.

If JSM rejects an additional rule because of a plan limit, inspect the run for rules already written. Generate a fresh Free-tier plan to review handoff updates before applying it.

Apply the reviewed plan version to stage the rules disabled. On Free, review the warning before applying because updating an enabled handoff default pauses its notifications until cutover.

## Activate staged rules

Ask each user to verify their SMS and voice contacts in JSM. The contacts API reports whether delivery is enabled. Phone verification also needs confirmation from the user. On paid tiers, check whether central notifications override personal rules and whether High urgency needs a priority condition so lower priorities can reach Low urgency.

```sh
jsm-ops-migrator plan --activate-notification-rules --workspace "$WORKSPACE"
```

Open the new version’s `plan.md`. It lists the staged rules to enable, any matching paid-tier handoff defaults to disable, and any New Alert fallback to restore below the urgency rules. Activation preserves the reviewed rule conditions. Verify the final urgency and fallback order in JSM because the API can truncate reported positions. If a staged rule or a contact is missing, changed, or disabled for delivery, review that user's manual items before cutover.

Record a reason for each delivery warning in the version’s `acceptance-template.yaml`, then apply the version you reviewed using the same workspace and JSM tier.

```sh
jsm-ops-migrator apply --workspace "$WORKSPACE" --version "$VERSION"
```

If a run is interrupted, use `resume` in the same workspace. Check the user’s delivery settings and the run report before retrying or making a new plan. If cutover must be reversed, re-enable the previous defaults in JSM and disable the migrated rules. For a Free handoff default, restore its previous contact steps and reminder times as well.
