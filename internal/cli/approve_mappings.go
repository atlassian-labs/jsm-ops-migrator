package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/preflight"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

func runApproveMappings(ctx context.Context, env *Env, version int, path string) error {
	st, err := env.OpenStore(ctx, store.OpenExisting)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	e := env.newEngine(st)
	v, err := e.LatestOfKind(ctx, false)
	if err != nil {
		return err
	}
	if v == nil {
		return messages.ValidationFailed(fmt.Errorf("there is no plan to approve yet; run '%s' first", env.command("plan")))
	}
	if version != 0 && v.Version != version {
		return messages.ValidationFailed(fmt.Errorf("plan v%d is not the latest plan in this workspace", version))
	}
	creds, err := reviewablePlan(ctx, env, st, e, v)
	if err != nil {
		return err
	}
	if path == "" {
		path = filepath.Join(env.Workspace.ArtifactsDir(), v.Dir, review.MappingFile)
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	decisions, err := review.ImportMappings(file, v.Plan, v.Hash)
	if err != nil {
		return messages.ValidationFailed(err)
	}
	id, err := mappingApprover(ctx, env, creds, e, v, "approve-mappings")
	if err != nil {
		return err
	}
	return recordMappings(ctx, env, e, v, id, decisions)
}

// reviewablePlan refuses a plan version whose user mappings cannot be
// reviewed, in the terminal or from a CSV, and one that apply would refuse
// whatever is decided about its users: only a new plan gets past that, and
// its users have to be reviewed again. Both come before the credentials are
// checked and before anyone decides anything. It returns the credentials it
// built the steps with, for the approver's check.
func reviewablePlan(ctx context.Context, env *Env, st *store.Store, e *engine.Engine, v *engine.PlanVersion) (resolved, error) {
	if err := e.CheckPlan(ctx, v); err != nil {
		return resolved{}, err
	}
	if v.LegacyMappingExport {
		return resolved{}, messages.ValidationFailed(errors.New("run plan again to export a CSV with a review_decision field for each user"))
	}
	creds, err := env.credentials(st)
	if err != nil {
		return resolved{}, err
	}
	if e.Steps, err = env.Steps(creds.set); err != nil {
		return resolved{}, err
	}
	return creds, e.CheckPlanRead(ctx, v)
}

// mappingApprover returns the account that approves v's user mappings, once
// the checks found it to be an active organization admin and the Atlassian
// credentials to be that same account's.
func mappingApprover(ctx context.Context, env *Env, creds resolved, e *engine.Engine, v *engine.PlanVersion, command string) (string, error) {
	required := []preflight.ID{preflight.Site, preflight.OrgKey, preflight.OrgAdmin}
	report, err := runChecks(ctx, env, creds, required, false)
	if err != nil {
		return "", err
	}
	if err := requiredChecksError(command, report, required); err != nil {
		return "", err
	}
	e.Accounts = migrationAccounts(report, env.Config.OrgID)
	if err := e.CheckAccount(v, review.JSM); err != nil {
		return "", err
	}
	if report.Operator == nil || !report.Operator.ActiveOrgAdmin {
		return "", errors.New("approval requires an active account with the organization admin role")
	}
	clients, err := env.Clients(creds.set)
	if err != nil {
		return "", err
	}
	id, err := clients.Atlassian.CurrentAccountID(ctx, report.CloudID, env.Config.Site)
	if err != nil {
		return "", fmt.Errorf("checking the approver's authenticated identity: %w", err)
	}
	if id == "" || id != report.Operator.AccountID {
		return "", errors.New("the authenticated account differs from the organization admin")
	}
	return id, nil
}

// recordMappings saves the decisions as approved by id and says where the
// receipt is.
func recordMappings(ctx context.Context, env *Env, e *engine.Engine, v *engine.PlanVersion, id string, decisions []review.MappingDecision) error {
	receipt, err := e.SaveMappingApproval(ctx, v, id, decisions)
	if err != nil {
		return err
	}
	if env.Output == OutputJSON {
		return writeJSON(env.Stdout, receipt)
	}
	path := displayPath(filepath.Join(env.Workspace.ArtifactsDir(), receipt.Artifact))
	lines := []string{fmt.Sprintf("Recorded %d mapping decisions for plan v%d, approved by %s. See %s.", len(decisions), v.Version, review.Quote(id), path)}
	if len(receipt.History) > 0 {
		lines = append(lines, fmt.Sprintf("This receipt retains %d previous approval(s) for this version.", len(receipt.History)))
	}
	_, err = fmt.Fprintln(env.Stdout, env.wrapped(strings.Join(lines, "\n")))
	return err
}

// runReviewMappings opens the latest plan's user mappings in the terminal:
// every user with the proposal and its reason, and for an ambiguous email
// the directory records to choose from. Saving records the decisions as
// plan approve-mappings records a reviewed CSV's, which stays the way to
// review without a terminal. Who approves is checked before the review
// opens, so saving changes only this workspace and cannot fail on a
// credential after the work is done.
func runReviewMappings(ctx context.Context, env *Env) error {
	if !env.Interactive || env.Output == OutputJSON {
		return fmt.Errorf("the review needs a terminal and text output; "+
			"without them, fill in mapping.csv and run '%s' with --version and --csv", env.command("plan approve-mappings"))
	}
	st, err := env.OpenStore(ctx, store.OpenExisting)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	e := env.newEngine(st)
	v, err := e.LatestOfKind(ctx, false)
	if err != nil {
		return err
	}
	if v == nil {
		return fmt.Errorf("there is no plan to review yet; run '%s' first", env.command("plan"))
	}
	creds, err := reviewablePlan(ctx, env, st, e, v)
	if err != nil {
		return err
	}
	if !v.Plan.HasUserMappings() {
		_, err := fmt.Fprintf(env.Stdout, "Plan v%d has no user mappings to review.\n", v.Version)
		return err
	}
	saved, err := e.MappingApproval(ctx, v)
	if err != nil {
		return err
	}
	id, err := mappingApprover(ctx, env, creds, e, v, "review-mappings")
	if err != nil {
		return err
	}
	users, ids := reviewUsers(v.Plan, saved, env.command("plan"))
	choices, save, err := env.Review(ctx, tui.Review{
		Title: fmt.Sprintf("Review user mappings: plan v%d", v.Version),
		Users: users,
		Saving: fmt.Sprintf("Saving records these decisions for plan v%d in this workspace only. It invites nobody and grants no access. "+
			"Where the plan has calls for a user you accepted, apply makes them after its own confirmation.", v.Version),
	})
	if err != nil {
		return err
	}
	if !save {
		env.summarize([]string{"Left the review without saving"})
		_, err := fmt.Fprintln(env.Stdout, "Left the review without saving: the decisions are as they were.")
		return err
	}
	if len(choices) != len(users) {
		return fmt.Errorf("the review returned %d decisions for %d users", len(choices), len(users))
	}
	decisions := make([]review.MappingDecision, len(choices))
	for i, c := range choices {
		decisions[i] = review.MappingDecision{PagerDutyID: ids[i], Decision: c.Decision, AccountID: c.Account}
	}
	if decisions, err = review.CheckMappingDecisions(v.Plan, decisions); err != nil {
		return messages.ValidationFailed(err)
	}
	if err := recordMappings(ctx, env, e, v, id, decisions); err != nil {
		return err
	}
	// Only now: a summary is what the menu shows in place of an error.
	env.summarize([]string{fmt.Sprintf("Recorded %d mapping decisions for plan v%d", len(decisions), v.Version)})
	return nil
}

// reviewUsers are the plan's users as the review shows them, in the plan's
// order, with the PagerDuty ID of each. Every text shown is made fit for a
// terminal first, because the emails and IDs are PagerDuty's and the
// directory's, not ours. An account is known to the review by its ID as
// the plan has it, which is what a choice gives back: two IDs can read the
// same once they are made fit to show. replan is the command that plans
// again, for a user only a new plan can offer accounts for.
func reviewUsers(p review.Plan, saved *engine.MappingApproval, replan string) (users []tui.ReviewUser, ids []string) {
	decided := map[string]tui.ReviewChoice{}
	if saved != nil {
		for _, d := range saved.Decisions {
			decided[d.PagerDutyID] = tui.ReviewChoice{Decision: d.Decision, Account: d.AccountID}
		}
	}
	// A call that waits for a user's approval is one apply makes only once
	// the proposal for that user is accepted.
	calls := map[string]bool{}
	for _, it := range p.Items {
		if it.Action == review.Create && it.ApprovalFor != "" {
			calls[it.ApprovalFor] = true
		}
	}
	for _, it := range p.Items {
		m := it.UserMapping
		if m == nil {
			continue
		}
		u := tui.ReviewUser{
			Email:       messages.OneLine(m.Email),
			Source:      fmt.Sprintf("PagerDuty user %s, role %s", messages.OneLine(it.PagerDuty.ID), messages.OneLine(m.Role)),
			Proposed:    messages.OneLine(m.Decision),
			Reason:      messages.Clean(it.Summary),
			Account:     messages.OneLine(m.AccountID),
			AccountID:   m.AccountID,
			Access:      accessWords(m.SiteAccess),
			Acceptable:  len(m.Candidates) == 0 && len(it.Acceptable()) == 1,
			NeedsReview: it.NeedsMappingReview(),
			Saved:       decided[it.PagerDuty.ID],
		}
		if u.Email == "" {
			u.Email = "(no login email)"
		}
		if m.CandidatesNotKept() {
			// The plan's own reason says the records conflict, and offers
			// nothing to do about it: without this, the admin would defer
			// the user in every review of this plan.
			u.NoCandidates = true
			u.Reason = strings.TrimSpace(u.Reason + " " + candidatesNotKept(replan))
		}
		switch {
		case !u.Acceptable || !calls[it.PagerDuty.ID]:
		case m.AccountID == "":
			u.Authorizes = "invitation"
		default:
			u.Authorizes = "access grant"
		}
		for _, c := range m.Candidates {
			k := tui.ReviewCandidate{ID: c.AccountID, Account: messages.OneLine(c.AccountID), Facts: candidateFacts(c)}
			if k.Account == "" {
				k.Account = "(no account ID)"
			}
			if !c.Eligible() {
				k.Problem = messages.Clean(c.Reason)
			}
			u.Candidates = append(u.Candidates, k)
		}
		users, ids = append(users, u), append(ids, it.PagerDuty.ID)
	}
	return users, ids
}

// candidatesNotKept says, in a user's reason, why an ambiguous email has no
// accounts to choose from and how to get them. replan is the command that
// plans again, as the other suggestions name it.
func candidatesNotKept(replan string) string {
	return fmt.Sprintf("This plan did not keep the accounts the email matched. Run '%s' again: the new plan lists them to choose from.", replan)
}

// accessWords is what the directory said about access to JSM on the target
// site: yes, no, or unknown when it said nothing.
func accessWords(access string) string {
	if access == "" {
		return "unknown"
	}
	return messages.OneLine(access)
}

// candidateFacts is how the directory describes a candidate: the state of
// its account and of its place in the organization, and its JSM access.
func candidateFacts(c review.MappingCandidate) string {
	state := func(s string) string {
		if s == "" {
			return "not reported"
		}
		return messages.OneLine(s)
	}
	membership := c.MembershipStatus
	switch {
	case membership == "":
		membership = c.Status
	case c.Status != "" && c.Status != membership:
		membership += " (status " + c.Status + ")"
	}
	return fmt.Sprintf("account %s, organization membership %s, JSM access %s", state(c.AccountStatus), state(membership), accessWords(c.SiteAccess))
}
