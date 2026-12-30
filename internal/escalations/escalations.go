// Package escalations is the escalations step. It reads PagerDuty escalation
// policies with the services that use them, and the escalations the site
// already has, and plans one JSM escalation per policy. Each user or schedule
// gets a rule at the time its level is reached. A policy with a PagerDuty
// team goes to the corresponding Atlassian team. A policy without a team
// becomes a global escalation where the site supports one.
//
// A policy is migrated whole or not at all. One with a part the step cannot
// carry over, such as an unverified schedule, is left to the operator with the
// reason, because an escalation with a part missing looks migrated until an
// incident needs that part.
package escalations

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

const (
	stepName = "escalations"

	// usersStep and userKind are where the users step keeps the PagerDuty
	// users, each of which it plans an item for. userKind is also the type
	// of the account such an item gives.
	usersStep = "users"
	userKind  = "user"

	// The types of the objects the step's items and their links name. A
	// PagerDuty team is linked to an Atlassian team under teamRef on both
	// sides.
	policyRef     = "escalation_policy"
	escalationRef = "escalation"
	teamRef       = "team"

	// The kinds of object the step keeps of PagerDuty.
	policyKind  = "policy"
	serviceKind = "service"

	// The kinds of object the step keeps of JSM.
	escalationKind = "escalation"
	teamKind       = "team"
	endpointKind   = "endpoint"

	// globalID is the ID of the one endpoint object, which says whether the
	// site lists global escalations.
	globalID = "global_escalations"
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
	// Teams is the teams step of the same plan. Without it a policy with a
	// PagerDuty team only follows the link an earlier run made. In a plan
	// that verifies no users it is the teams step as it plans once they
	// are verified, so each escalation is shown as that plan would make it.
	Teams TeamPlanner
}

// Name is the step's name.
func (Step) Name() string { return stepName }

// ReadVersion changes whenever a stored shape does, so a read in an older
// shape is never decoded as this one.
func (Step) ReadVersion() int { return 2 }

// Read reads the step's part of side.
func (s Step) Read(ctx context.Context, side review.Side, w *discover.Writer) error {
	if side == review.PagerDuty {
		return s.readPagerDuty(ctx, w)
	}
	return s.readJSM(ctx, w)
}

// segment reports whether id can be one segment of a path as it is.
func segment(id string) bool {
	return id != "" && id != "." && id != ".." && url.PathEscape(id) == id
}

// sensitive reports whether text reads as holding what the workspace never
// stores, to the screen that refuses data or to the broader filter that
// redacts the review files. It is for a description, which is prose: there a
// phone number or a password is written in ways only the broader filter
// catches, and an escalation is whole without its description, so withholding
// one too many costs little.
func sensitive(text string) bool {
	return len(credentials.DetectSecrets(text)) != 0 || len(credentials.DetectSensitive(messages.OneLine(text))) != 0
}

// teamARI starts a team's ID where an API gives it as a resource identifier.
const teamARI = "ari:cloud:identity::team/"

// teamID is a team's ID as JSM Operations takes it in a path: bare.
func teamID(id string) string { return strings.TrimPrefix(strings.TrimSpace(id), teamARI) }

// The kinds of target a level notifies.
const (
	userTarget     = "user"
	scheduleTarget = "schedule"
	unknownTarget  = "unknown"
)

// The ways a level assigns an incident among its targets. An empty strategy
// means PagerDuty did not state one, which is every target.
const (
	strategyEveryone   = "assign_to_everyone"
	strategyRoundRobin = "round_robin"
	strategyUnknown    = "unknown"
)

// policy is a PagerDuty escalation policy as the snapshot keeps it.
type policy struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// NameWithheld and DescriptionWithheld mean the text reads as holding
	// what the workspace never stores, such as a phone number.
	NameWithheld        bool   `json:"name_withheld,omitempty"`
	Description         string `json:"description,omitempty"`
	DescriptionWithheld bool   `json:"description_withheld,omitempty"`
	// Loops is how many times PagerDuty runs the levels again after the
	// last one.
	Loops int `json:"loops,omitempty"`
	// Teams are the PagerDuty teams the policy belongs to.
	Teams  []string `json:"teams,omitempty"`
	Levels []level  `json:"levels,omitempty"`
	// Unreadable says what PagerDuty left out of the policy. Such a policy
	// is kept so that the plan reports it, and nothing is made of the rest
	// of it: a missing delay or target is not one to guess.
	Unreadable string `json:"unreadable,omitempty"`
}

// level is one escalation rule of a policy.
type level struct {
	// Delay is the minutes an incident stays at the level before it moves
	// to the next one, or before the policy starts again after the last.
	Delay int `json:"delay"`
	// Strategy is one of the strategy constants.
	Strategy string   `json:"strategy,omitempty"`
	Targets  []target `json:"targets,omitempty"`
}

// target is who a level notifies.
type target struct {
	// Kind is userTarget, scheduleTarget or unknownTarget.
	Kind string `json:"kind"`
	ID   string `json:"id"`
	// Type is the type as PagerDuty gave it, for the report of a target
	// whose kind is unknown.
	Type string `json:"type,omitempty"`
}

// The service settings that change how an incident escalates in PagerDuty
// and that a JSM escalation does not hold.
const (
	settingLowUrgency      = "low_urgency"
	settingSeverityUrgency = "severity_based_urgency"
	settingSupportHours    = "support_hours"
	settingAckTimeout      = "acknowledgement_timeout"
	settingAutoResolve     = "auto_resolve"
)

// service is a PagerDuty service as the snapshot keeps it: the policy it
// uses and what the plan reports about it, without its name.
type service struct {
	ID string `json:"id"`
	// Policy is the escalation policy the service uses, or empty when
	// PagerDuty did not say.
	Policy string   `json:"policy,omitempty"`
	Teams  []string `json:"teams,omitempty"`
	// Settings are the setting constants that apply, without their values.
	Settings []string `json:"settings,omitempty"`
}

// endpoint says whether the site lists global escalations. It is written
// last, so a JSM snapshot that holds it holds everything the step reads.
type endpoint struct {
	Available bool `json:"available"`
}

// opsTeam is a team that has Operations.
type opsTeam struct {
	ID string `json:"id"`
}

// escalation is a JSM escalation as the snapshot keeps it.
type escalation struct {
	Enabled      bool   `json:"enabled,omitempty"`
	ID           string `json:"id"`
	Name         string `json:"name,omitempty"`
	NameWithheld bool   `json:"name_withheld,omitempty"`
	// Team is the team that owns the escalation, or empty for a global
	// one. An escalation is read and changed under its team's path.
	Team string `json:"team,omitempty"`
}

// stored returns every object of kind the step wrote to s, by ID.
func stored[T any](ctx context.Context, s *discover.Snapshot, kind string) ([]T, error) {
	rows, err := s.List(ctx, stepName, kind)
	if err != nil {
		return nil, err
	}
	out := make([]T, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row.Payload, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// globalEndpoint returns what the JSM snapshot s says of the global
// escalations list. read is false when the step's read ended before it
// could say.
func globalEndpoint(ctx context.Context, s *discover.Snapshot) (e endpoint, read bool, err error) {
	read, err = s.Get(ctx, stepName, endpointKind, globalID, &e)
	return e, read, err
}
