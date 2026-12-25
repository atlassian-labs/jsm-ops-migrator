package schedules

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

const activeCheck = "verify-active"

func (Step) RecheckOnResume(it review.Item) bool {
	return it.PagerDuty != nil && it.PagerDuty.Type == timelineKind && strings.HasSuffix(it.Key, "/"+activeCheck)
}

// ActivationStatus identifies a verified activation or the recheck that
// could complete it. Neither is a substitute for a live policy check.
func ActivationStatus(links run.Mappings, source string) (verified bool, recheck string) {
	parent, ok := links.Find(review.Ref{Type: "schedule", ID: source}, staged)
	if !ok {
		return false, ""
	}
	a := activationFor(links, source, parent)
	if !a.verified && a.attempt.PlanVersion > 0 {
		return false, scheduleKey(source) + "/" + recoveryMode(a.attempt.PlanVersion)
	}
	return a.verified, ""
}

type activationState struct {
	verified bool
	attempt  run.Attempt
}

func recoveryMode(version int) string { return fmt.Sprintf("reconcile/v%d", version) }

// A recheck belongs to one particular enable attempt. An earlier success
// must never cover a later partial enable, even under a different item key.
func activationFor(links run.Mappings, source string, parent review.Ref) activationState {
	root := scheduleKey(source) + "/"
	a := links.LatestAttempt(root+"activate", root+"enable")
	if a.RunID == "" || a.JSM != parent || (a.State != review.Done && a.State != review.Failed) {
		return activationState{}
	}
	receipt := func(key string, called bool) string {
		link, ok := links.Link(*sourceRef(key, timelineKind), staged)
		if !ok || link.JSM != parent || link.Item != key || link.Called != called {
			return ""
		}
		return link.RunID
	}
	if a.State == review.Done {
		if receipt(a.Item, true) != a.RunID {
			return activationState{}
		}
		if a.Item == root+"activate" || receipt(root+"verify-handoff", false) == a.RunID {
			return activationState{verified: true, attempt: a}
		}
	}
	if receipt(root+recoveryMode(a.PlanVersion), false) != "" {
		return activationState{verified: true, attempt: a}
	}
	return activationState{attempt: a}
}

// A schedule name or a staging receipt alone does not establish that the
// schedule was activated or that this run verified its on-call coverage.
type Recipient struct {
	ID       string
	Name     string
	Zone     string
	Team     string
	Window   period
	coverage []period
}

func RecipientKey(source string) string { return scheduleKey(source) + "/" + activeCheck }

func PlannedRecipient(source string, earlier map[string]review.Item) (Recipient, bool) {
	key := RecipientKey(source)
	check := earlier[key]
	if check.Key != key || check.PagerDuty == nil || check.PagerDuty.Type != timelineKind || check.Action != review.Verify ||
		!slices.Contains(check.DependsOn, scheduleKey(source)) {
		return Recipient{}, false
	}
	p, err := decode(check)
	if err != nil || !p.Active || p.Source != source || p.Timeline.Version != timelineCheckVersion {
		return Recipient{}, false
	}
	r := Recipient{ID: check.JSM.ID, Name: p.Name, Zone: p.Zone, Window: p.Window, coverage: p.Timeline.Coverage}
	if p.OwnerKey != "" {
		owner := earlier[p.OwnerKey].JSM
		if owner == nil || owner.Type != "team" || !validID(owner.ID) {
			return Recipient{}, false
		}
		r.Team = owner.ID
	}
	return r, true
}

// HasCoverageAfter counts both current and upcoming responders. The end
// of a reviewed interval is exclusive, including on an override.
func (r Recipient) HasCoverageAfter(at time.Time) bool {
	return slices.ContainsFunc(r.coverage, func(span period) bool { return span.End.After(at) })
}

func (r Recipient) Verified(source string, deps run.Results) bool {
	result := deps[RecipientKey(source)]
	return validID(source) && validID(r.ID) && result.State == review.Done && result.JSM != nil &&
		*result.JSM == (review.Ref{Type: staged, ID: r.ID})
}

// An operator can disable or repurpose the schedule between verification
// and the policy write, especially if the run was paused.
func (r Recipient) Check(ctx context.Context, client *ops.Client, source string) (bool, error) {
	var current scheduleBody
	if err := client.Get(ctx, schedulesPath+"/"+r.ID, nil, &current); err != nil {
		return false, err
	}
	want := scheduleBody{Name: r.Name, Zone: r.Zone, Team: r.Team, Description: stagedDescription + source}
	return current.ID == r.ID && current.matchesState(want, r.Window, true), nil
}

// Coverage is a union across final lanes. Removing one concurrent responder
// leaves the interval covered while any other responder is still on call.
func (raw rendered) coveredPeriods(final map[string]timeline) []period {
	var spans []period
	for _, lane := range final {
		for _, x := range lane {
			if x.who != "" && x.who != noOne {
				spans = append(spans, x.period)
			}
		}
	}
	// Rounding can fill a gap on just one side of the migration. Only
	// rely on intervals covered in both the original and reviewed render.
	var source []period
	for _, e := range raw.Entries {
		source = append(source, period{e.Start, e.End})
	}
	for _, a := range raw.Assignments {
		if a.Member.User != "" {
			source = append(source, period{a.Start, a.End})
		}
	}
	source, spans = mergePeriods(source), mergePeriods(spans)
	var common []period
	for len(source) > 0 && len(spans) > 0 {
		if span, ok := intersect(source[0], spans[0]); ok {
			common = append(common, span)
		}
		if source[0].End.Before(spans[0].End) {
			source = source[1:]
		} else {
			spans = spans[1:]
		}
	}
	return common
}

// CoverTogether checks the window reviewed for every schedule on one level.
func CoverTogether(recipients []Recipient) bool {
	if len(recipients) == 0 {
		return false
	}
	window := recipients[0].Window
	var spans []period
	for _, r := range recipients {
		var ok bool
		if window, ok = intersect(window, r.Window); !ok {
			return false
		}
		spans = append(spans, r.coverage...)
	}
	return containsPeriod(mergePeriods(spans), window)
}
