# User notifications

A contact method tells the service how to reach a responder. A notification rule chooses the contact and the time. For example, a responder can set a rule in their PagerDuty profile to send an SMS five minutes after a high-urgency incident is assigned. [PagerDuty user profile](https://docs.pagerduty.com/account-admin/user-profile)

Use the workspace where you applied the user mapping plan and verified the responders’ Operations access. An account can pass that check with an empty contact list. If a user is still waiting for access, follow the recovery steps in `jsm-ops-migrator docs users`. [Resume user access](users.md#resume-user-access)

## What changes at each step

All three `plan` commands read the accounts and write review files locally. The table shows what happens **when you apply** the version from each step.

| Plan | Standard, Premium and Enterprise | Free |
| --- | --- | --- |
| `--contacts` | Reuse or create email, SMS and voice contacts. Check whether the plan will disable New Alert. | Reuse or create email and SMS contacts. Voice is skipped. |
| `--notification-rules` | Stage High urgency, Low urgency and on-call handoff rules disabled. A later plan can restage a disabled rule. | Preview proposed changes to Schedule Start and Schedule End. There is nothing to apply in this step. |
| `--activate-notification-rules` | Enable the reviewed staged rules and adjust eligible defaults for each event. | Replace the contact steps and reminder times on each applicable handoff default and enable it in the same request. High and Low urgency are skipped. |

Set `WORKSPACE` to your existing workspace directory. Use the site’s actual JSM tier for planning, applying and resuming. If you supply `--jsm-plan` explicitly, use the same value throughout.

Apply each executable notification plan before planning the next step. All three steps share a history, and only its latest version can be applied. For example, if you review contacts in v3 and generate a staging plan in v4, you must plan contacts again to apply them. A pending user mapping plan keeps its own review and approval.

## Apply contact methods

```sh
jsm-ops-migrator plan --contacts --workspace "$WORKSPACE"
```

In a terminal, the plan opens the review automatically. Open **Items** and search for `contacts/<user-id>/` using the responder’s PagerDuty ID. Rows under `contact/` show the method, source ID and proposed action. Rows under `rule/` show how the source rules would translate. Destinations and device details stay private.

To reopen the review, run `jsm-ops-migrator review --workspace "$WORKSPACE"`. Without a terminal, read `plan.md` in the printed `artifacts/plans/v<N>/` directory. For all three steps, `diff.md` compares the version with the preceding notification plan. An unchanged preview can reuse its version.

- `map` records a matching JSM contact. `create` adds a missing contact after checking both systems again. If two PagerDuty contacts share a destination, a `verify` row can reuse the JSM contact created for the first row.
- `skip` explains why the CLI omits an item, such as a device-bound push contact. `manual` identifies a proposal or a decision for you to review. A preview containing only these actions is read-only. A failed read for one user adds a blocker to `risk-queue.md`. To refresh one side, add `--only pagerduty` or `--only jsm` to the plan command.
- An `update` row named `contacts/<user-id>/disable-new-alert` turns off the untouched New Alert default before creating contacts. Arrange another way for the user to receive alerts until you restore the rule.

Check `risk-queue.md` for `default_contact_step` when creating an email or voice contact. It means JSM may immediately add that contact to New Alert. This can happen on Free and on paid sites, including for a user with untouched defaults. If New Alert is enabled, the new step can start delivering alerts immediately.

For each executable plan in this guide, check **Items** and **Messages** (or `plan.md` and `risk-queue.md`), then set `VERSION` to the number you just reviewed (for example, `VERSION=3` for `v3`). Run the following command separately for that version.

```sh
jsm-ops-migrator apply --workspace "$WORKSPACE" --version "$VERSION"
```

Each warning needs a short reason so a reviewer can see why you accepted the risk. You can enter it in the Messages section of `review` or in the version’s `acceptance-template.yaml`. If `apply` prompts for a missing reason, Enter submits the note and a separate prompt asks whether to apply. Press Ctrl+C at the warning prompt to stop. On confirmation, the CLI saves the reasons in `confirmation.md` beside the plan. For unattended runs, see `jsm-ops-migrator docs commands`. [Apply command and unattended runs](../commands.md#apply)

After apply, check the per-user results in `artifacts/runs/<run-id>/run.md` and the contacts in JSM. If the CLI disabled New Alert, check delivery even when some contacts were created successfully. The report adds `check_new_alert_delivery` only when none of that user’s dependent contact creates is confirmed. Re-enable New Alert in JSM if the user needs it before activation.

## Stage notification rules

After applying the contact plan, use the same workspace to plan rules for the mapped contacts.

```sh
jsm-ops-migrator plan --notification-rules --workspace "$WORKSPACE"
```

Only users whose JSM rules were empty or untouched qualify for rule migration. The workspace checks the snapshot reviewed before its first contact or rule write for that user. Even renaming the default Acknowledged Alert counts as customization. All three plans skip rule migration for users who started with customized rules. Their contacts can still migrate. For eligible users, later changes to a default can send that event to manual review. If a rule is waiting on a contact mapping, its row names the contact to resolve.

Open **Items** in the staging review, or read the same proposals in `plan.md`. Delivery steps identify mapped contacts by their JSM contact ID so you can follow the same recipient across current and proposed settings.

**Paid tiers.** Review the contact and delay of each High urgency and Low urgency step. For handoffs, the planner rounds the PagerDuty advance to the nearest supported time before the shift starts or ends (just before, 15 minutes, one hour or one day). The plan shows the original time when it rounds. Reminders for the same event, contact and rounded time share a rule. Apply this staging version, then check in JSM that the new rules are disabled.

**Free.** Select the Schedule Start or Schedule End item in `review`, or open `plan.md`. Both the preview and the activation plan list each reminder with all the contacts that receive it. For example, suppose PagerDuty sends an email one hour before shift start and an SMS 20 minutes before. JSM would send both email and SMS at one hour and again at 15 minutes. If that delivery pattern is acceptable, continue to the activation plan. The preview leaves current handoff delivery in place.

### Keep JSM edits or restage from PagerDuty

On paid tiers, you can edit a staged rule in JSM while it is disabled. Choose the next plan according to the settings you want to use.

| What you want | Next plan |
| --- | --- |
| Keep the JSM delivery steps, such as a push step the responder added after setting up the mobile app | Generate the activation plan. It uses the staged rule’s current JSM steps, name and conditions. |
| Use the steps or reminders from PagerDuty | Generate a fresh staging plan. Select the rule in `review` to see which steps are added, removed or retimed and the proposed delivery order. Applying it replaces delivery on the disabled rule and preserves its current JSM name, conditions and rule order. |
| Recover a deleted staged rule | Generate a fresh staging plan and review the proposed disabled replacement. |

Restaging skips a rule whose delivery already matches. If an active rule has different delivery settings, the plan asks you to review it in JSM.

## Activate staged rules

Before planning activation, ask responders to verify the SMS and voice contacts used by their rules in JSM. The CLI can check whether JSM reports a contact as enabled. The responder confirms phone verification.

On paid tiers, check whether central notifications override personal rules. High urgency and Low urgency both start with match-all conditions. When choosing the JSM priority condition for High urgency, review the `contacts/services/<id>` rows in **Items** or `plan.md`. They flag PagerDuty services that can create low-urgency incidents and policies that need a closer look, such as support-hours settings. When both rules exist, lower priorities need to get past High urgency to reach Low urgency.

```sh
jsm-ops-migrator plan --activate-notification-rules --workspace "$WORKSPACE"
```

Open **Items** in the activation review, or read the same events in the new version’s `plan.md`.

- **Paid tiers.** Check which staged rules will be enabled. A disabled contact or delivery step can leave a rule for manual review. The CLI can disable the untouched Schedule Start or Schedule End default only after it confirms that event’s replacements are active.
- **Free.** Check the combined contacts and reminder times for each handoff default. A disabled contact, or an SMS contact whose enabled status JSM did not report, puts the whole affected default in manual review. Check the contact in JSM, have the responder complete any required phone verification and generate a fresh activation plan. Before applying, record the default’s current steps, times and enabled state if you may need to restore them.
- **New Alert.** If the workspace disabled this rule, the plan can restore it even when no urgency replacement is ready.

When you want the reviewed delivery to take effect, set `VERSION` to the **activation** version and apply it.

```sh
jsm-ops-migrator apply --workspace "$WORKSPACE" --version "$VERSION"
```

## Verify delivery settings and recover

Compare the item results in `artifacts/runs/<run-id>/run.md` with the responder’s notification settings in JSM.

- **Paid tiers.** Check the enabled rules, their steps and priority conditions, and which handoff defaults are still enabled. Verify that New Alert sits below the migrated urgency rules when configured as a fallback. The API can truncate reported positions.
- **Free.** Check the enabled state, contact steps and reminder times on each updated handoff default.

For an interrupted run, start with `jsm-ops-migrator resume --workspace "$WORKSPACE"`. It looks up creates whose outcome is unknown. If JSM acknowledged a create, resume must reconcile it with the object in JSM. If a create is still unresolved and unacknowledged, you can defer it to a future plan. First wait at least ten minutes from the recorded attempt and verify in JSM that the object is absent. The CLI also requires its own fresh lookup to find no match.

Use the exact item key from `run.md` in place of these examples.

| What you want to defer | Example command |
| --- | --- |
| An unresolved contact create | `jsm-ops-migrator resume --workspace "$WORKSPACE" --skip-create contacts/P1/contact/C1` |
| An unresolved create for a disabled High urgency rule | `jsm-ops-migrator resume --workspace "$WORKSPACE" --skip-create contacts/P1/notification-rule/high` |

If the New Alert update fails, the run declines contact creates that depend on it. If a rule create fails or you skip it, the run declines that user’s later rule creates that depend on it. After the run finishes, check the successful writes in JSM and plan again for the remaining items. If settings changed since review or JSM rejected a rule because of a tier limit, address the cause before generating the new plan.

To reverse a cutover, restore the previous defaults in JSM and disable the migrated rules. On Free, restore the prior contacts, reminder times and enabled state on each changed default.
