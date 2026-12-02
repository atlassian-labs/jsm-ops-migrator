# User notifications

This domain covers how and when a responder is contacted. A **contact method** identifies a way to reach the user, such as a phone number for SMS. A **notification rule** chooses when to use a method, for example sending an SMS five minutes after a high-urgency incident is assigned. Review the rule together with the method it references. [PagerDuty user profile](https://docs.pagerduty.com/account-admin/user-profile)

## What this build supports

During user access verification, the CLI reads the Operations contacts endpoint to check whether the target account is ready. An empty contacts list can pass that check. After applying the identity plan, use the same workspace to preview contacts for users whose Operations mappings were verified. A pending identity review keeps its version and approval. The preview uses the mappings verified by earlier runs.

```sh
jsm-ops-migrator plan --contacts --workspace "$WORKSPACE"
```

The preview reads PagerDuty and the mapped users’ JSM contacts and rules. Open `plan.md` in the printed directory to see which contacts can be reused or added and which notification rules can migrate. Contact rows identify the method and PagerDuty ID. Destinations and device details stay private. A failed user read produces a blocker and leaves the other users’ results available for review.

To refresh one side, add `--only pagerduty` or `--only jsm`. The current `--jsm-plan` determines which rules and contact methods the preview proposes, including when it reuses a saved JSM read. Preview versions are read-only. Their folder contains `plan.md`, `plan.json`, `risk-queue.md`, and `diff.md`. The diff compares with the previous contact preview. An unchanged preview reuses its version even after another identity plan. To apply a pending identity plan after viewing a preview, use its `--version N` or reviewed acceptance file.

If a run is waiting for the Operations account, follow the recovery instructions in `jsm-ops-migrator docs users`. [Resume user access](users.md#resume-user-access)
