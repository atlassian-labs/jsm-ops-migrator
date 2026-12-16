# Schedules

## Reading the schedule inventory

Run a full `plan` after upgrading to create snapshots that include schedules. In the review, `schedules/<PagerDuty ID>` identifies the same source schedule across plans. For a layer-based (v2) schedule, the first layer ID wins wherever layers overlap. PagerDuty's web editor shows the layers in reverse order, with the highest precedence at the bottom. A shift-based (v3) schedule lists rotation IDs. Both show owner team IDs and any returned escalation policy IDs. `schedules/existing/<JSM ID>` identifies a destination schedule with its current owner, enabled state and rotation IDs. Similar names do not establish a mapping.

By default, these rows use the `skip` action during apply. The inventory covers schedules visible to the credentials used for the read. A plan restriction on one PagerDuty schedule model appears in the review. An access error or a partial list marks the read incomplete. Use `plan --only pagerduty` or `plan --only jsm` to refresh that side after correcting the cause.

A refresh that changes even one schedule row creates a new plan version. Apply uses the latest version. If your plan requires reviewed user mappings, review and approve the new version's mapping export before applying, even when the user mappings themselves are identical.

Open `artifacts/schedule-preview.md` for the latest coverage check for both schedule models. It covers one calendar year from discovery in the schedule's time zone. In review mode, refreshing the preview window or its override list alone preserves the plan version and approved mappings. In staging mode, a change to the proposed writes requires a new review.

For layer-based schedules, the tool replays PagerDuty's layers and resolved overrides, then compares the modeled JSM rotations with PagerDuty's base and final responders at each boundary, including gaps. JSM advances to the next participant only on a turn that includes on-call time. The proposal repeats or reorders PagerDuty user IDs where needed to preserve who is on call. The report lists each rotation's participant order, UTC anchor, local restriction windows and required overrides.

For shift-based schedules, each recurring event becomes a rotation. Events in the same source rotation can share effective dates when their on-call intervals are disjoint. Custom shifts add a separate rotation with a start and end. Empty rotations add no coverage. If an entire schedule has no active or upcoming shifts, review the coverage of any policy that uses it. The preview checks each source rotation and custom shift against PagerDuty's computed final assignments at every handoff. This catches a missing shift even when the same person is also on call elsewhere.

The converter supports rotating members on daily, weekly and hourly patterns that fit JSM's time grid and limits. It counts active shifts for each member, keeps empty turns as `noone` and converts local windows into the schedule's time zone. Check the participant order and end dates, especially for weekday restrictions, skipped weeks and finite recurrences.

Monthly events, all-members-on-call assignments, exception dates (`EXDATE` or `RDATE`) and changes in the time difference between the event and schedule zones require manual review. An override that spans several shifts is split at the affected member’s on-call boundaries. For example, a whole-day override on a 09:00–17:00 shift covers only those eight hours. If splitting would require coverage beyond the preview, or two assignments overlap within a source rotation, the schedule requires manual review.

When verification fails, the report shows the missing input, unsupported restriction or first differing interval and responders. A render-only failure is reported alongside the schedule's inventory. A successful simulation covers the dates shown in the report. Checking a created schedule against JSM's live timeline is a separate cutover step.

A PagerDuty owner ID refers to the source team reviewed by the Teams step. A team that gains Operations during apply can acquire a default schedule after the inventory was taken. Refresh JSM to see it. An inventory row does not establish a destination schedule for an escalation policy.

## Staging schedules

Include `--schedules stage` in a full migration plan. Use your site's [user provisioning policy](users.md). For example, on a SCIM site where schedule PS1 is shared and team PT2 will own it, run

```sh
jsm-ops-migrator plan --user-provisioning scim --schedules stage --schedule-owners PS1=PT2
```

This plan includes the other migration domains. Check all proposed changes and approve the user mappings before running `apply`.

- A schedule with one team follows that team's Operations mapping. For several teams, choose one of the listed PagerDuty teams. A teamless schedule is global on Standard, Premium and Enterprise. On Free, choose a team with `--schedule-owners`.
- Resolve name collisions before staging. If a name needs redaction or other cleaning, choose a safe name in PagerDuty and refresh discovery. The CLI leaves existing schedules and team defaults in place. A failed coverage check or a conversion exceeding 500 rotations, 1,000 participants overall or 300 per rotation leaves the schedule for manual review.
- Every unexpired participant in a layer, event or custom shift needs an approved, Operations-ready account. Pending checks wait for `resume`. A skipped participant prevents the schedule from being staged. A missing override responder leaves that override for manual review.
- Apply creates a disabled schedule, records its rotation IDs, then stages overrides. A temporary no-one assignment applies only to its rotation. Layer-based overrides apply across the whole schedule, including gaps. A shift-based override affects only its event or custom shift, leaving other concurrent responders on call. An ongoing override starts at apply time. An override crossing the end of the preview keeps its original end.

If a create loses its response, use `resume`. The journal checks the disabled schedule and looks up the affected object. For an ongoing override it checks scope, responder and end time. A future override must also match its start. Inspect any ambiguous result before taking further action.

An expired override needs no further write. If the response was lost, the journal records that the interval ended and leaves the historical outcome unconfirmed. It saves no new link and never resends the create. A later override can proceed once the temporary no-one assignment ends.

Use `plan --only jsm --schedules stage` with the same provisioning and ownership settings to check the staged objects against the saved source read. A new PagerDuty read moves the preview window. For shift-based schedules, the rotation and event IDs or the custom shift ID identify each rotation across reads. For layer-based schedules, the CLI uses the layer ID, restriction group number and segment end. When a layer segment, finite event or custom shift ends, the planner recognizes the retained rotation by its journaled ID and checks its end date in JSM. An open or still-upcoming destination rotation whose source disappeared requires review. A new read can also drop elapsed weekday windows from bounded rotations. If a rotation no longer matches the proposal, apply leaves it unchanged and declines dependent overrides for review.

Refresh both sides after canceling a PagerDuty override. If its recorded JSM alias still has time remaining, review it in JSM before proceeding. An enabled schedule with a missing or changed unexpired alias also requires review. Ended rotations that remain in JSM count toward the schedule’s rotation and participant limits.

Keep the schedule disabled until you have verified the live timeline. A `staged_schedule` mapping records the destination for recovery. It does not authorize cutover or make the schedule available to escalation policies. This command leaves default replacement and rollback to the operator. If you need to undo staging, use the run record to identify the created objects, check for team and escalation references, and remove only the staged objects after resolving those references.

After you enable a staged schedule, a new plan leaves it enabled and reports cutover when the recorded schedule, owner and child links still match the inventory. Verify live coverage separately. If a recorded schedule is missing, check your permissions and refresh JSM. Deleting a schedule leaves its recovery link in this workspace. To stage a replacement after confirming deletion, use a separate workspace.

[Command reference](../commands.md) (`docs commands`) · [Review and approve user mappings](../review-user-mappings.md) (`docs review-user-mappings`)
