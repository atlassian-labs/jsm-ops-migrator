// Package services migrates PagerDuty services to JSM services. A service
// keeps its description, and its name unless the operator gives it another
// to be created under. PagerDuty gives a service neither a tier nor a kind,
// so every service becomes a Software Service of Tier 3, for the customer
// to adjust afterward. Its owner team is the JSM team of its PagerDuty
// team, which also becomes its responders. The step writes through the
// site's GraphQL API, the public API that creates services.
package services

import (
	"context"
	"encoding/json"
	"strings"
	"unicode"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/graphql"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// Step is the services step.
type Step struct {
	PD    *pd.Client
	Graph *graphql.Client
	// CloudID is the site's cloudId, which every GraphQL operation on
	// services takes.
	CloudID string
	// JSMPlan is the site's JSM plan as the operator states it; no API
	// reports it. The step takes the value in lower case and without the
	// spaces around it, as preflight reads it: it compares the value as it
	// is. Services are not available on the free plan.
	JSMPlan string
	// NotInPlan is the site's own word on its JSM plan: it answered the
	// pre-flight check of this command that the plan has no services.
	// Only apply hands the answer on, so that the step refuses a call
	// without a request of its own. It is false in every other command,
	// plan and resume among them, whatever the site answered there, and
	// where the check was not made, as for a plan stated as free, which
	// the step knows from JSMPlan.
	NotInPlan bool
	// Choices are what the operator decided about services.
	Choices Choices
}

var _ run.Step = Step{}

func (Step) Name() string { return "services" }

// The kinds of object the step keeps in a snapshot.
const (
	// kindService is a PagerDuty service by its ID in the PagerDuty read,
	// and a JSM service by its ARI in the JSM read.
	kindService = "service"
	// kindOpsTeam is the Opsgenie team of a JSM team, by the JSM team's ID.
	kindOpsTeam = "ops_team"
	// kindNotRead marks a JSM read that left the site's services out, under
	// notReadID.
	kindNotRead = "not_read"
	notReadID   = "services"
)

// free reports whether the site is on the plan that has no services.
func (s Step) free() bool { return s.JSMPlan == "free" }

// Read reads the PagerDuty services, or the site's services and the teams
// that can own one.
func (s Step) Read(ctx context.Context, side review.Side, w *discover.Writer) error {
	if side == review.PagerDuty {
		return s.readSource(ctx, w)
	}
	return s.readTarget(ctx, w)
}

// storable returns v when a snapshot and a plan can hold it. A name or a
// description is whatever someone typed, so it can hold a phone number or a
// credential, which the workspace never stores: the snapshot refuses the
// whole object, and the read with it. The first check is the snapshot's own,
// so what passes here is never refused there. The second is for what that
// one passes because it is built for fields, not for prose: a phone number
// written without its country code (nationalPhone).
//
// Both checks know a number by ASCII digits, spaces and hyphens, and a line
// break ends one for them. So they read the text twice: as it is, and as it
// reads (plain).
func storable(v string) (string, bool) {
	texts := []string{v}
	if read := plain(v); read != v {
		texts = append(texts, read)
	}
	for _, text := range texts {
		data, err := json.Marshal(text)
		if err != nil || review.ScreenPayload(data) != nil || nationalPhone(text) {
			return "", false
		}
	}
	return v, true
}

// plainID reports whether id can be a snapshot object's ID and part of an
// item key: printable, without spaces, and nothing a screen refuses.
func plainID(id string) bool {
	return id != "" && len(review.ScreenID(id)) == 0 &&
		!strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) || r == '`' })
}
