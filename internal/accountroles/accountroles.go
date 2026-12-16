// Package accountroles is the account roles step. It reads nothing itself:
// from the PagerDuty users the users step keeps, it plans who gets the Admin
// role in JSM Operations, and says what becomes of the other PagerDuty roles.
//
// JSM Operations has four built-in roles, and only Admin can be given through
// its API. A PagerDuty Account Owner or Global Admin is proposed for Admin.
// Every other user keeps User, the role JSM access gives, and the plan says
// what that changes for them.
package accountroles

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

const (
	stepName = "account_roles"

	// usersStep and userKind are where the users step keeps the PagerDuty
	// users, and the type of the link a verified user gets to their account.
	usersStep = "users"
	userKind  = "user"

	// roleRef is the type of the object an item changes: the role of one
	// account. It is not userKind, because a link of that type is the users
	// step's, and the steps that read it expect it to name a users item.
	roleRef = "account_role"
)

// The PagerDuty base roles the step says something about. The other roles
// need nothing: a Responder is a User, and the users step decides whether a
// stakeholder is migrated at all.
const (
	roleOwner      = "owner"
	roleAdmin      = "admin"
	roleManager    = "user"
	roleObserver   = "observer"
	roleRestricted = "restricted_access"
)

// Step is the account roles step.
type Step struct {
	Ops *ops.Client
	// Assign makes the plan propose the role assignments. Without it the
	// plan only lists who needs the Admin role, for the operator to give.
	Assign bool
	// UsersVerified reports that the users step verifies accounts in this
	// plan. Without it no run of the plan can check an account again.
	UsersVerified bool
}

// Name is the step's name.
func (Step) Name() string { return stepName }

// Read reads nothing. The PagerDuty roles are in the users step's read, and
// JSM Operations has no call that lists the roles its users have.
func (Step) Read(context.Context, review.Side, *discover.Writer) error { return nil }

// user is a PagerDuty user as the users step keeps it.
type user struct {
	ID      string `json:"id"`
	Role    string `json:"role"`
	Pending *bool  `json:"invitation_sent"`
}

// migrated reports whether the users step plans the user at all. It leaves
// out one whose PagerDuty invitation is pending or was not reported.
func (u user) migrated() bool { return u.Pending != nil && !*u.Pending }

// label is the PagerDuty role in the words PagerDuty shows it in.
func label(role string) string {
	switch role {
	case roleOwner:
		return "Account Owner"
	case roleAdmin:
		return "Global Admin"
	}
	return role
}

func itemKey(userID string) string { return stepName + "/" + userID }

// userKey is the key of the users step's item for the user.
func userKey(userID string) string { return usersStep + "/" + userID }

// links are what earlier runs recorded for each PagerDuty user: the account
// a users item verified, and the account an item of this step gave Admin.
func links(m run.Mappings) (verified, assigned map[string]string) {
	verified, assigned = map[string]string{}, map[string]string{}
	for link := range m.All() {
		if link.PagerDuty.Type != userKind {
			continue
		}
		id := link.PagerDuty.ID
		switch {
		case link.JSM.Type == userKind && link.Item == userKey(id):
			verified[id] = link.JSM.ID
		case link.JSM.Type == roleRef && link.Item == itemKey(id):
			assigned[id] = link.JSM.ID
		}
	}
	return verified, assigned
}

// Plan plans one item for every Account Owner and Global Admin, and says in
// one message per role what becomes of the roles it leaves as User.
func (s Step) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	rows, err := in.PagerDuty.List(ctx, usersStep, userKind)
	if err != nil {
		return run.Planned{}, err
	}
	verified, assigned := links(in.Mappings)
	var plan run.Planned
	left := map[string]int{}
	byHand := 0
	for _, row := range rows {
		var u user
		if err := json.Unmarshal(row.Payload, &u); err != nil {
			return run.Planned{}, err
		}
		if !u.migrated() {
			continue
		}
		switch u.Role {
		case roleOwner, roleAdmin:
			it := s.item(u, verified, assigned)
			// An admin the tool will assign once their account is verified
			// is not one to give the role by hand.
			if it.Action == review.Manual && !s.Assign {
				byHand++
			}
			plan.Items = append(plan.Items, it)
		case roleManager, roleObserver, roleRestricted:
			left[u.Role]++
		}
	}
	if byHand > 0 {
		plan.Messages = append(plan.Messages, messages.Message{Class: messages.ManualTask, Code: "account_roles_by_hand", Text: fmt.Sprintf(
			"%s left for you to decide. Give the Admin role only to a person who manages account-wide configuration. "+
				"An Operations admin changes a user's role in the JSM Operations user role settings. "+
				"An organization admin can instead make the person an admin of the Jira apps in Atlassian Administration, which is wider. "+
				"Either way, keep the person's JSM access.", count(byHand, "PagerDuty admin is", "PagerDuty admins are"))})
	}
	for _, m := range []struct {
		role, code string
		class      messages.Class
		text       string
	}{
		{roleManager, "account_roles_managers", messages.ManualTask,
			"%s the PagerDuty role Manager (user), which PagerDuty gives by default. In JSM Operations they stay User. " +
				"Give the Admin role by hand to those who manage account-wide configuration. mapping.csv lists every user's PagerDuty role."},
		{roleObserver, "account_roles_observers", messages.Information,
			"%s the PagerDuty role Observer. In JSM Operations they become User, because no read-only role can be given through the API. " +
				"User lets them act on alerts, and it lacks the account-wide read access an Observer has."},
		{roleRestricted, "account_roles_restricted_access", messages.Information,
			"%s the PagerDuty role Restricted Access. In JSM Operations they become User, which is wider. " +
				"PagerDuty does not report their permissions on single objects, so none of those is carried over."},
	} {
		if n := left[m.role]; n > 0 {
			plan.Messages = append(plan.Messages, messages.Message{Class: m.class, Code: m.code,
				Text: fmt.Sprintf(m.text, count(n, "user has", "users have"))})
		}
	}
	return plan, nil
}

// item is the item of an Account Owner or a Global Admin.
func (s Step) item(u user, verified, assigned map[string]string) review.Item {
	it := review.Item{Key: itemKey(u.ID), Action: review.Manual, PagerDuty: &review.Ref{Type: userKind, ID: u.ID}}
	who := "PagerDuty " + label(u.Role) + "."
	if u.Role == roleOwner {
		// No API gives the Owner role, so the plan says what the owner gets instead.
		who += " JSM Operations has no Owner role to give, and Admin is the closest."
	}
	account, ok := verified[u.ID]
	switch {
	case ok && assigned[u.ID] == account:
		it.Action, it.JSM = review.Map, &review.Ref{Type: roleRef, ID: account}
		it.Summary = who + " An earlier run gave this user's account the Admin role."
	case !s.Assign:
		it.Summary = who + " This plan reports roles and assigns none. To have the tool give the Admin role, plan with --account-roles assign."
	case !s.UsersVerified:
		// An update here would be declined by every run of this plan.
		it.Summary = who + " This plan verifies no users, and the role is given only to an account the same run verifies. " +
			"Plan again with --account-roles assign and a user provisioning policy: --user-provisioning scim or non-scim."
	case !ok:
		it.Summary = who + " No run has verified an Atlassian account for this user yet. Apply the user plan, resume any pending users, then plan again."
	default:
		it.Action, it.JSM = review.Update, &review.Ref{Type: roleRef, ID: account}
		// The account is an earlier run's. The reviewer's decision for the
		// user and this run's check of the account both gate the role.
		it.ApprovalFor, it.DependsOn = u.ID, []string{userKey(u.ID)}
		it.Summary = who + " Give this user's verified Atlassian account the Admin role in JSM Operations, " +
			"if you accept the user and this run verifies the same account again."
	}
	return it
}

// count is n with the words for one or for several.
func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
