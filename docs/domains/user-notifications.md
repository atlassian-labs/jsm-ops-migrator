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

Apply checks the mapped account, rereads the source destination and checks JSM for a match before creating a contact. After an interrupted create, run `resume` in the same workspace to look up that contact. Users complete any required phone verification in JSM. Notification-rule creation and activation are separate steps.

If a run is waiting for the Operations account, follow the recovery instructions in `jsm-ops-migrator docs users`. [Resume user access](users.md#resume-user-access)
