package accountroles

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

const (
	assignPath = "/v1/roles/assign"
	// adminRole is the ID of the built-in Admin role. JSM Operations matches
	// it by case, and does not list the built-in roles anywhere.
	adminRole = "Admin"
	// managedElsewhere is how JSM Operations names, in a refusal, a role
	// that is given or held through Atlassian Administration.
	managedElsewhere = "atlassian administration"
)

// assignRequest is the assignment as JSM Operations takes it.
type assignRequest struct {
	AccountID string `json:"accountId"`
	RoleID    string `json:"roleId"`
}

var errInvalid = errors.New("invalid role assignment in plan")

// accountOf is the account the item gives the Admin role. An item without
// the reviewer's decision or the user's own item is refused: nothing would
// check the account in this run.
func accountOf(it review.Item) (string, error) {
	if it.Action != review.Update || it.JSM == nil || it.JSM.Type != roleRef ||
		it.JSM.ID == "" || url.PathEscape(it.JSM.ID) != it.JSM.ID ||
		it.PagerDuty == nil || it.PagerDuty.Type != userKind || it.ApprovalFor != it.PagerDuty.ID ||
		len(it.DependsOn) != 1 || it.DependsOn[0] != userKey(it.PagerDuty.ID) {
		return "", messages.ValidationFailed(errInvalid)
	}
	return it.JSM.ID, nil
}

// Apply makes the item's one call, which gives its account the Admin role.
func (s Step) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	account, err := accountOf(it)
	if err != nil {
		return run.Outcome{}, err
	}
	// The plan names the account an earlier run verified. The role goes to
	// it only if this run's users item verified that same account.
	if r := deps[it.DependsOn[0]]; r.State != review.Done || r.JSM == nil || r.JSM.Type != userKind || r.JSM.ID != account {
		return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.ManualTask, Code: "account_not_verified",
			Text: "This run did not verify the account the plan names for this user, so the role was not given. " +
				"See the user's own item, then plan again: the new plan names the account the user is verified with."}}}, nil
	}
	res, err := s.Ops.Write(ctx, ops.Write{Method: ops.MethodPost, Path: assignPath, Body: assignRequest{AccountID: account, RoleID: adminRole}}, nil)
	out := run.Outcome{Status: res.Status, RequestID: res.RequestID}
	if err == nil {
		out.JSM = it.JSM
		return out, nil
	}
	var e *httperr.Error
	if errors.As(err, &e) {
		// A refusal is an answer too, and the run record names it.
		out.Status, out.RequestID = e.Status, e.RequestID
	}
	if e != nil && e.Status == 422 && strings.Contains(strings.ToLower(e.Body), managedElsewhere) {
		// JSM Operations refuses to change an account that is an admin of
		// the Jira apps, and such an account is an Operations admin already.
		out.JSM = it.JSM
		out.Messages = []messages.Message{{Class: messages.Information, Code: "admin_already",
			Text: "This account is an admin through Atlassian Administration, which makes it an admin in JSM Operations already, so nothing was changed."}}
		return out, nil
	}
	out.Messages = explain(err)
	return out, err
}

// explain says in the step's own words why JSM refused the assignment, for
// the refusals it can tell apart. JSM's answer is read for what it is about
// and never quoted. A call whose outcome is unknown was not refused, so
// nothing is said of it.
func explain(err error) []messages.Message {
	var e *httperr.Error
	if !errors.As(err, &e) || errors.Is(err, httperr.ErrUnknownOutcome) {
		return nil
	}
	var code, text string
	switch {
	case e.Status == 403 && strings.Contains(strings.ToLower(e.Body), managedElsewhere):
		code = "admin_not_assignable"
		text = "This site does not take the Admin role through the JSM Operations API, so the role was not given. " +
			"Give it by hand in the JSM Operations user role settings."
	case e.Status == 403:
		code = "roles_not_allowed"
		text = "JSM Operations did not let this API token assign roles, so the role was not given. " +
			"The token's user must be an Operations admin, and the site's JSM plan must include custom user roles. " +
			"Otherwise give the role by hand in the JSM Operations user role settings."
	case e.Status == 404:
		code = "operations_user_missing"
		text = "JSM Operations has no user for this account, so the role was not given. " +
			"Check that the account still has JSM access on the site, then plan again."
	default:
		return nil
	}
	return []messages.Message{{Class: messages.ManualTask, Code: code, Text: text}}
}

// Lookup answers for an assignment JSM did not answer. JSM Operations has no
// call that reads a user's role, and giving an account the role it already
// has changes nothing, so the outcome is unreadable: resume sends the
// assignment again, as often as the engine allows, and says it never knew.
func (Step) Lookup(_ context.Context, it review.Item, _ run.Results, _ *discover.Snapshot) (run.Lookup, error) {
	if _, err := accountOf(it); err != nil {
		return run.Lookup{}, err
	}
	return run.Lookup{Outcome: run.LookupUnreadable}, nil
}
