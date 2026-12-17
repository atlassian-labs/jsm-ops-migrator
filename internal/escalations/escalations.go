// Package escalations is the escalations step. It reads PagerDuty escalation
// policies with the services that use them, and the escalations the site
// already has, and plans one JSM escalation per policy: a rule for each user
// a level notifies, at the minutes after which the level is reached. A
// policy with a PagerDuty team goes to the Atlassian team the teams step
// gives that team, and one without becomes a global escalation where the
// site has them.
//
// A policy is migrated whole or not at all. One with a part the step cannot
// carry over, such as a schedule target, is left to the operator with the
// reason, because an escalation with a part missing looks migrated until an
// incident needs that part.
package escalations

import (
	"net/url"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
)

const (
	stepName = "escalations"
)

// Step is the escalations step.
type Step struct {
	PD  *pd.Client
	Ops *ops.Client
	// JSMPlan is the site's JSM plan as the operator stated it, in lower
	// case, or empty when it was not stated.
	JSMPlan string
	// OwnerTeam is the Atlassian team that gets the policies PagerDuty
	// lists no team for, where they cannot be global escalations.
	OwnerTeam string
	// UsersVerified reports that the users step verifies accounts in this
	// plan. Without it no target has a verified account to notify.
	UsersVerified bool
}

// Name is the step's name.
func (Step) Name() string { return stepName }

// ReadVersion changes whenever a stored shape does, so a read in an older
// shape is never decoded as this one.
func (Step) ReadVersion() int { return 1 }

// segment reports whether id can be one segment of a path as it is.
func segment(id string) bool {
	return id != "" && id != "." && id != ".." && url.PathEscape(id) == id
}
