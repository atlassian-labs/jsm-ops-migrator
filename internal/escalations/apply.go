package escalations

import (
	"encoding/json"
	"errors"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// payload is the escalation an item creates, as the plan fixed it. The name
// is chosen when the plan is made, so that a lookup can find the escalation
// by it, and the rules hold PagerDuty users, not accounts (see rulePayload).
type payload struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Team is the team that gets the escalation, where the plan knows its
	// ID. It is empty for a global escalation, and for one that goes to a
	// team the run creates (see TeamOf).
	Team string `json:"team,omitempty"`
	// TeamOf is the PagerDuty team whose Atlassian team gets the escalation:
	// the one that team's item creates or links in the same run. The team
	// is then taken from that item's result, because a team the run creates
	// has no ID when the plan is made.
	TeamOf string         `json:"team_of,omitempty"`
	Rules  []rulePayload  `json:"rules"`
	Repeat *repeatPayload `json:"repeat,omitempty"`
	// JSMPlan is the site's JSM plan the item was planned for, which decided
	// where the escalation goes and whether it may repeat.
	JSMPlan string `json:"jsm_plan"`
}

var errInvalid = errors.New("invalid escalation in plan")

// payloadOf reads the escalation the item creates.
func payloadOf(it review.Item) (payload, error) {
	var p payload
	if err := json.Unmarshal(it.Payload, &p); err != nil || it.Action != review.Create ||
		p.Name == "" || len(p.Rules) == 0 || (p.Team != "" && !segment(p.Team)) || (p.TeamOf != "" && !segment(p.TeamOf)) {
		return payload{}, messages.ValidationFailed(errInvalid)
	}
	return p, nil
}
