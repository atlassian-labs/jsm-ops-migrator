# Schedules

## Reading the schedule inventory

Run a full `plan` after upgrading to create snapshots that include schedules. In the review, `schedules/<PagerDuty ID>` identifies the same source schedule across plans. For a layer-based (v2) schedule, the first layer ID wins wherever layers overlap. PagerDuty's web editor shows the layers in reverse order, with the highest precedence at the bottom. A shift-based (v3) schedule lists rotation IDs. Both show owner team IDs and any returned escalation policy IDs. `schedules/existing/<JSM ID>` identifies a destination schedule with its current owner, enabled state and rotation IDs. Similar names do not establish a mapping.

Without a user provisioning policy, or with `--schedules review`, these rows use the `skip` action during apply. The inventory covers schedules visible to the credentials used for the read. A plan restriction on one PagerDuty schedule model appears in the review. An access error or a partial list marks the read incomplete. Use `plan --only pagerduty` or `plan --only jsm` to refresh that side after correcting the cause.

A refresh that changes even one schedule row creates a new plan version. Apply uses the latest version. If your plan requires reviewed user mappings, review and approve the new version's mapping export before applying, even when the user mappings themselves are identical.

Open `artifacts/schedule-preview.md` for the latest coverage check for both schedule models. It covers at least one calendar year from discovery in the schedule's time zone. In a plan that only previews schedules, refreshing the preview window or its override list alone preserves the plan version and approved mappings. In a plan that writes schedules, a change to the proposed writes requires a new review.

The tool uses the schedule's IANA time zone. For layer-based schedules it also recognizes legacy Active Support names. For example, the preview shows how `Eastern Time (US & Canada)` maps to `America/New_York`. If a zone is unknown, choose an IANA zone in PagerDuty and refresh discovery. JSM may return another IANA name. Its UTC offsets must agree throughout the reviewed window, including at daylight saving transitions.

For layer-based schedules, the tool replays PagerDuty's layers and resolved overrides, then compares the modeled JSM rotations with PagerDuty's base and final responders at each boundary, including gaps. JSM advances to the next participant only on a turn that includes on-call time. The proposal repeats or reorders PagerDuty user IDs where needed to preserve who is on call. The report lists each rotation's participant order, UTC anchor, local restriction windows and required overrides.

Discovery and live verification also read the v2 schedule's override list for the same window. If the render stops at the horizon while a listed override continues, discovery reads both endpoints again through the override end. This includes any handoff in the additional hours. If the last required JSM calendar month ends more than 730 days from the start of discovery, the preview identifies the responder and end time. Shorten or end that override in PagerDuty and refresh discovery, or set up the schedule manually in JSM. When overrides overlap, PagerDuty's rendered override layer determines who is on call. The list must account for each rendered assignment, including any dates carried past the window, and the rendered layer must cover every listed override within the window. An incomplete read or a disagreement requires a fresh read before staging or activation.

For shift-based schedules, each ordinary rotating-members event becomes a rotation. Events in the same source rotation can share effective dates when their on-call intervals are disjoint. Custom shifts add a separate rotation with a start and end. Empty rotations add no coverage. If an entire schedule has no active or upcoming shifts, review the coverage of any policy that uses it. The preview checks each source rotation and custom shift against PagerDuty's computed final assignments at every handoff. This catches a missing shift even when the same person is also on call elsewhere.

The converter supports rotating members on daily, weekly and hourly patterns that fit JSM's time grid and limits. It counts active shifts for each member, keeps empty turns as `noone` and converts local windows into the schedule's time zone. Check the participant order and end dates, especially for weekday restrictions, skipped weeks and finite recurrences.

An all-members event creates one rotation per listed member, each with the event’s time restrictions. If Ana and Ben are on call together and Cara covers Ana for an hour, Ben stays on call. Verification checks the combined responder set and each staged member rotation.

For grid-aligned daytime shifts that recur every day or every week on selected weekdays, the tool can represent skipped dates (`EXDATE`) and added dates (`RDATE`) with date-bounded rotations. The recurring segments keep the original weekday and hour restrictions. For a same-day move within the event’s date range, exclude the original occurrence and add the replacement. Their hours may overlap. For example, skipping Thursday and adding Saturday on a Monday–Friday rotation can use four rotations. They cover the regular shifts before Thursday, Friday’s shift, the extra Saturday shift, and the regular shifts from Monday onward. The person who would have worked Thursday moves to Friday, and Saturday counts toward the next handoff. With a fixed responder, an added date needs only one extra bounded rotation.

The tool limits each recurring sequence to four unexpired rotations. For an all-members assignment, that limit applies to each member’s sequence. More complex sequences, overlapping added shifts and coverage-changing exceptions beyond the preview require manual review. Monthly events and changes in the time difference between event and schedule zones also require review. An override that spans several shifts is split at the affected member’s on-call boundaries. For example, a whole-day override on a 09:00–17:00 shift covers only those eight hours. If splitting would require coverage beyond the preview, or two distinct events overlap within a source rotation, the schedule requires manual review.

When verification fails, the report shows the missing input, unsupported restriction or first differing interval and responders. A render-only failure is reported alongside the schedule's inventory. A successful simulation covers the dates shown in the report. After staging, use a verification plan to compare JSM's live timeline with PagerDuty.

A PagerDuty owner ID refers to the source team reviewed by the Teams step. A team that gains Operations during apply can acquire a default schedule after the inventory was taken. Refresh JSM to see it. An inventory row does not establish a destination schedule for an escalation policy.

## Reviewing time changes

The schedule preview lists the original and proposed times for each affected layer, event or custom shift. Rotation dates round on the UTC half-hour grid. Restriction edges round in the schedule's local time. These grids can differ in zones such as `Asia/Kathmandu`.

When a rounded window occupies the first half of a single hour, JSM can reject it. For example, widening 09:00–09:30 to 09:00–10:00 gives that responder thirty more minutes of coverage. During the listed dates, the added half-hour replaces any responder on call from a lower-priority layer. To select the displayed widenings for schedule PS1, add `--widen-schedule-windows PS1` to the stage plan and to subsequent verify and activate plans. The flag accepts comma-separated PagerDuty schedule IDs. Omitting an affected schedule leaves it for manual review. Review the proposed windows before approving the plan.

Verification re-reads PagerDuty and compares both staged timelines using the reviewed time changes. A different responder, an extra gap, or a new timing change requires another review. Ambiguous changes at a scoped override or DST boundary also require manual review.

## Advance schedules automatically

A plan with a user provisioning policy and no `--schedules` flag chooses the next action for each schedule from its recorded state, so you repeat the same command on every pass. This is the default mode, `auto`:

```sh
jsm-ops-migrator plan --user-provisioning scim --schedule-owners PS1=PT2
```

- A schedule that is not staged yet is created disabled with its rotations and overrides, as with `--schedules stage`.
- A staged schedule with objects still missing gets only those objects. The timeline comparison waits for a fresh plan, because it reads each staged rotation and override by its saved ID.
- A fully staged, disabled schedule gets the comparison that `--schedules verify` proposes. Apply compares both timelines and leaves the schedule disabled. An ongoing override is no missing object: it stays deferred until activation, and the comparison projects it onto the staged timeline.
- An enabled schedule with an activation recorded in this workspace gets a `verify-active` check when a new policy needs it.
- An enabled schedule whose activation did not finish gets the recheck that `--schedules verify` proposes after fresh reads of both sides. It changes nothing in JSM.
- A schedule that needs a decision, such as an owner or a widening, or that cannot be converted, is left for manual review with the reason. The other schedules advance independently.

An automatic plan enables no schedule by itself. Each schedule item ends with a `Next:` line naming what the following pass does. Planning again proposes no duplicate objects. A plan made from the same reads is the same version. Each schedule's window starts at the time PagerDuty was read. Where that window is part of a planned item, as for a schedule that is staged or compared, a fresh read makes a new version that needs its own review, even when nothing changed on either side. A plan that only previews schedules keeps its version when the preview window alone moved.

Schedule discovery stays read-only in two cases:

- Without a user provisioning policy, the plan only previews schedules and says so. Choose the policy, in the review's plan form or with `--user-provisioning`, and plan again to stage them.
- With `--schedules review`, or `schedules: review` in `config.yaml`, the plan previews schedules whatever else it migrates. A blank `schedules:` in `config.yaml` is refused, because it reads like a missing one, which is `auto`: write `review` or remove the line.

A plan made by an earlier version of the tool, before schedules advanced by default, stays a preview when you repeat it from its review. Run `plan` itself to use the default. The explicit modes `stage`, `verify` and `activate` below keep their scope: each does its one pass for every eligible schedule.

### Choose schedules to enable

The comparison item of a fully staged schedule, `schedules/<schedule ID>/verify`, lists what an enable would touch: the destination schedule, its owner, the PagerDuty escalation policies that wait for it, and each ongoing override with its responder, scope, PagerDuty start, estimated JSM start, unchanged end and omitted history.

In `review`, press `r` and move to **Schedules to enable**. `←` and `→` move among the schedules, `space` chooses one, and `enter` makes a new plan. The numbered review asks for each schedule in turn after you choose to change the settings. From a script, name the schedules on the plan itself:

```sh
jsm-ops-migrator plan --user-provisioning scim --schedule-owners PS1=PT2 --activate-schedules PS1
```

- Nothing is chosen until you choose it. Keeping the form as it is only verifies.
- The choice makes a new plan version with its own hash, which you review, confirm and apply like any other. Apply never adds an enable to a plan that was made without it.
- For a chosen schedule, apply runs the same live check and handoff as `--schedules activate`: it enables the schedule only if both timelines match PagerDuty, writes any ongoing overrides, and verifies the result. The other schedules are only verified.
- A chosen schedule that is not fully staged is not enabled. The plan warns with `schedule_not_enabled` and names its next step.
- The choice holds for that one plan. It is not saved, a plan repeated from the review starts with nothing chosen, and `--activate-schedules` is refused in `config.yaml` and in the environment. It is a flag of `plan` alone, so the menu cannot pass it to each plan it starts.
- The choice is refused where the schedule mode is `activate`, whether from a flag, the environment or `config.yaml`: that mode enables every matching schedule, not only the ones you name.

Keep routing on PagerDuty until the enabled schedule passes its live verification.

### Policies that use an enabled schedule

The plan that enables a schedule leaves the policies that need it for later. After the activation is verified, run the same `plan` again with fresh reads of both sides. For each enabled schedule that a policy not yet migrated lists, it adds one read-only `schedules/<schedule ID>/verify-active` check, and proposes the [escalation](escalation-policies.md#what-you-decide) for each policy whose targets are all ready. Policies that share a schedule wait for the same check, and apply runs it once. A schedule that no remaining policy needs gets no check.

## Staging schedules

Include `--schedules stage` in a full migration plan. Use your site's [user provisioning policy](users.md). For example, on a SCIM site where schedule PS1 is shared and team PT2 will own it, run

```sh
jsm-ops-migrator plan --user-provisioning scim --schedules stage --schedule-owners PS1=PT2
```

This plan includes the other migration domains. Check all proposed changes and approve the user mappings before running `apply`.

- A schedule with one team follows that team's Operations mapping. For several teams, choose one of the listed PagerDuty teams. A teamless schedule is global on Standard, Premium and Enterprise. On Free, choose a team with `--schedule-owners`.
- Resolve name collisions before staging. If a name needs redaction or other cleaning, choose a safe name in PagerDuty and refresh discovery. The CLI leaves existing schedules and team defaults in place. A failed coverage check or a conversion exceeding 500 rotations, 1,000 participants overall or 300 per rotation leaves the schedule for manual review.
- Every unexpired participant in a layer, event or custom shift needs an approved, Operations-ready account. Pending checks wait for `resume`. A skipped participant prevents the schedule from being staged. A missing override responder leaves that override for manual review.
- Apply creates a disabled schedule, records its rotation IDs, then stages future overrides. A temporary no-one assignment applies only to its rotation. Layer-based overrides apply across the whole schedule, including gaps. A shift-based override affects only its event or custom shift, leaving other concurrent responders on call. An override crossing the end of the preview keeps its original end.
- The stage plan defers ongoing overrides and generated exclusions. It also defers any whole-schedule override that overlaps a pending exclusion, so JSM receives the exclusion first and the intended responder wins. Future intervals retain their reviewed start. Check the responder, scope, PagerDuty start, estimated JSM start and end. If a future override starts before apply can stage it, refresh both sides and plan again.

If a create loses its response, use `resume`. The journal checks the schedule's expected enabled state and looks up the affected object. For an ongoing override it checks scope, responder and end time. A future override must also match its start. Inspect any ambiguous result before taking further action.

An expired override needs no further write. If the response was lost, the journal records that the interval ended and leaves the historical outcome unconfirmed. It saves no new link and never resends the create. A later override can proceed once the temporary no-one assignment ends.

Use `plan --only jsm --schedules stage` with the same provisioning and ownership settings to check the staged objects against the saved source read. A new PagerDuty read moves the preview window. For shift-based schedules, the rotation and event IDs or the custom shift ID identify each rotation across reads. For layer-based schedules, the CLI uses the layer ID, restriction group number and segment end. When a layer segment, finite event or custom shift ends, the planner recognizes the retained rotation by its journaled ID and checks its end date in JSM. An open or still-upcoming destination rotation whose source disappeared requires review. If a rotation no longer matches the proposal, apply leaves it unchanged and declines dependent overrides for review.

Refresh both sides after canceling a PagerDuty override. If its recorded JSM alias still has time remaining, review it in JSM before proceeding. An enabled schedule with a missing or changed unexpired alias also requires review. Ended rotations that remain in JSM count toward the schedule’s rotation and participant limits.

A `staged_schedule` mapping records the destination for recovery. The operator reviews schedule activation separately from escalation policy changes. This command leaves default replacement and rollback to the operator. If you need to undo staging, use the run record to identify the created objects, check for team and escalation references, and remove only the staged objects after resolving those references.

## Verify and activate staged schedules

Create a fresh plan with the same provisioning and ownership choices used for staging. For example:

```sh
jsm-ops-migrator plan --user-provisioning scim --schedules verify --schedule-owners PS1=PT2
```

Review the plan, approve its mappings, and apply that version. The schedule step reads both systems, keeps the staged schedule disabled, and records the result in the run report. The plan includes the other migration domains too.

The comparison starts when the first JSM timeline page is received and covers at least one local calendar year, the longest staged rotation cycle (or its remaining lifetime), and the reviewed override horizon. JSM serves whole calendar months. If the last required page ends more than 730 days ahead, review coverage manually. For v2 it compares base coverage by layer precedence and final coverage against PagerDuty’s rendered final schedule. For v3 it derives base coverage from events and custom shifts and compares final coverage against PagerDuty’s computed assignments for each source rotation or custom shift. JSM periods are checked at every handoff, including gaps and concurrent responders. A recorded no-one override used to delay a rotation’s effective start can explain extra base coverage on that rotation. The verifier checks the expected extra coverage and compares the final timeline exactly as returned.

At cutover, use the same command with `--schedules activate`, inspect every proposed enable, approve the new plan, and apply it. Apply repeats the live check immediately before enabling each eligible schedule. It checks that the current PagerDuty teams still permit the approved owner and that the comparison covers each live rotation cycle. If a source edit extends the required window, refresh both sides and plan again. For a shift-based schedule with only finite events and custom shifts, apply checks the clock again immediately before enabling. If the last verified shift has ended, activation is blocked. Incomplete staging, unavailable evidence, and unexplained differences block that schedule. For a difference, the report identifies the affected layer, interval and responders. Resolve it and generate a fresh plan. Other schedules in the run are handled independently.

### Confirm activation

Apply reads the schedule back after every enable request, including a rejected request or a lost response. JSM can enable a schedule even when the request reports an error. Check the HTTP status, request ID when available, and separate before and after results in the run report.

Activation requires at least one staged rotation. Apply checks the rotation definitions and individual override records before comparing the timelines, then checks the override list again immediately before enabling. For an ordinary activation the live comparison starts when the workstation receives the enable response. If the first period starts late, check the workstation clock and the reported interval. Even a subsecond gap blocks activation.

Keep routing on PagerDuty until the enabled schedule, owner, rotations, overrides and both live timelines pass verification. The CLI compares each staged override with both the list and its individual record because the list can still show the original end after JSM shortens an override. A confirmed match can recover a failed response. An unexplained change blocks activation and dependent policies. Inspect the reported discrepancy in JSM before planning again. The CLI does not disable the schedule or rewrite conflicting overrides.

If verification fails after the CLI observes the schedule enabled, [recheck the recorded schedule](#recover-an-enabled-schedule-after-a-failed-check) before considering a rollback. A successful recheck verifies remaining coverage without another enable request.

### When an override is already in progress

**Keep PagerDuty responsible for alerts.** Enabling a disabled schedule under a running JSM override can shorten the override. If an earlier run already staged an alias that has since started, apply stops before enabling. Leave the reported alias in place. Wait until its displayed end, refresh both sides and generate a fresh plan. Deleting or replacing it would break the recorded mapping.

For a deferred override, `verify` checks the base and projects just the reviewed remainder onto the staged final timeline. It checks that the affected rotation still matches its base during that interval. The report distinguishes this projection from a live match.

With `activate`, apply checks coverage again, enables the schedule, and creates the remaining intervals on the enabled schedule. For example, if an override runs from 10:58 to 11:00 UTC and the write happens at 10:59:21, JSM gets 10:59:21 through 11:00. Earlier history stays in PagerDuty. At 11:00 the interval has ended and apply skips the write.

Review the separate enable, override and live verification entries in the run report. After the writes, apply checks the aliases and compares both timelines from the first confirmed JSM override start. JSM may already label those first seconds as historical when the timeline arrives. They still count toward the comparison, so even a brief gap or missing responder blocks the handoff.

If all deferred intervals have ended before apply can write them, verification starts when the first timeline page arrives. For a confirmed write, the verifier allows up to one second of clock skew in JSM’s historical label. It still checks every interval. Check your workstation clock if the history extends further.

Use `resume` after a temporary read failure or uncertain enable, even if the request was rejected. The CLI checks the result without sending another enable request. A later recovery of an ordinary activation verifies remaining coverage from the recovery check. Review earlier history separately. If a check at least ten minutes after the attempt still shows a disabled schedule or cannot establish the result, the attempt fails. Check the actual state in JSM before retrying.

For handoffs with ongoing overrides or generated exclusions, the enable entry alone cannot authorize routing. The successful live handoff check must belong to the same run. If that check fails, follow the recovery procedure below.

### Recover an enabled schedule after a failed check

**Keep routing on PagerDuty.** If the run is interrupted, use `resume` first. It looks up uncertain writes. Do not send a second enable request or create another override while the outcome is unknown.

1. In the run report, find the affected schedule ID, the first differing interval and the expected and actual responders. Check the owner, rotation IDs, participants and override aliases in JSM. Compare each alias with its individual record and the final timeline, including the end time and rotation scope. Resolve conflicts in place with the schedule owner. Correct access problems before refreshing incomplete reads.
2. Keep the recorded IDs. The CLI will not delete a conflicting override or adopt a replacement. If an override has no saved alias, or the original alias cannot be restored, keep PagerDuty responsible through the interval. Refresh after its exclusive end. Review any earlier gap separately.
3. Refresh **both** sides with the same provisioning, ownership and widening choices. A read taken before the activation run cannot show its result. For activations recorded by an older version without that boundary, refresh both sides after upgrading the workspace. Use `--schedules verify` to avoid enabling other schedules. For example, run

   ```sh
   jsm-ops-migrator plan --user-provisioning scim --schedules verify --schedule-owners PS1=PT2
   ```

4. Look for `schedules/PS1/reconcile/vN`, where `N` is the plan version that enabled the schedule. Review and apply the plan. This schedule check only reads the recorded destination. It compares the remaining base and final coverage with live PagerDuty and records the result automatically. An `activate` plan offers the same check for this schedule, and may propose enabling others.
5. After a successful check, make a **new** activation plan for dependent policies. If a discrepancy remains, review it and repeat the check after correcting it.

Recovery requires evidence in this workspace that the CLI observed the exact enabled destination during the latest enable attempt. A matching name, a staging record, a manually enabled schedule or a rejected request that left the destination disabled is insufficient. If the run lacks that evidence, keep routing on PagerDuty and review the handoff manually. To retry activation, follow the [manual rollback steps](#roll-back-manually) before disabling the schedule in JSM, refresh both sides and plan again with `--schedules activate`.

## Use an active schedule in a policy

After this workspace records activation, make another full plan with the same provisioning, owner and widening choices. Omit `--only` so both reads include the handoff. For the example above, run

```sh
jsm-ops-migrator plan --user-provisioning scim --schedules activate --schedule-owners PS1=PT2
```

Review the proposed [escalation policies](escalation-policies.md) and any other schedules the plan proposes to enable. Approve and apply this version. The CLI skips already active schedules that no new policy targets. For a schedule needed by a new policy, `schedules/PS1/verify-active` checks the recorded destination, rotations, overrides and both live timelines without enabling it again. A failed check blocks every new policy that needs this schedule. The check also detects lost coverage in the remaining preview window, even if both live timelines now show the same gap. Resume repeats this check for unsent policy creates. An enabled schedule without a recorded activation stays unavailable to policies.

## Roll back manually

Redirect alert routing and remove or retarget dependent escalations first. Confirm no policy still relies on the schedule before disabling it. If a recorded schedule is missing, check your permissions and refresh JSM. Deleting a schedule leaves its recovery link in this workspace. Use a separate workspace to stage a replacement after confirming deletion.

[Command reference](../commands.md) (`docs commands`) · [Review and approve user mappings](../review-user-mappings.md) (`docs review-user-mappings`)
