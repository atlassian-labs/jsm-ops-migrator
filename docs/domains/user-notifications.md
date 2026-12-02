# User notifications

This domain covers how and when a responder is contacted. A **contact method** identifies a way to reach the user, such as a phone number for SMS. A **notification rule** chooses when to use a method, for example sending an SMS five minutes after a high-urgency incident is assigned. Review the rule together with the method it references. [PagerDuty user profile](https://docs.pagerduty.com/account-admin/user-profile)

## What this build supports

During user access verification, the CLI reads the Operations contacts endpoint to check whether the target account is ready. An empty contacts list can pass that check. The CLI does not copy contact values, create notification rules, or produce plan or resume items for user notifications in this build. Preflight reports the API for managing another user's notification settings as unavailable.

If a run is waiting for the Operations account, follow the recovery instructions in `jsm-ops-migrator docs users`. [Resume user access](users.md#resume-user-access)
