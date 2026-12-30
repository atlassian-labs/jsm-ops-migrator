package teams

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
)

// Defaults identifies candidates at enablement. This is never permission
// to change them. A later check must match the IDs and configuration again.
type Defaults struct {
	CloudID             string
	Team                string
	Request             string
	Route               string
	Escalation          string
	Schedule            string
	Fingerprint         string
	RouteFingerprint    string
	ScheduleFingerprint string
}

type destination struct{ Type, ID string }

type defaultRoute struct {
	ID, Name, Timezone string
	IsDefault          bool
	Order              int
	Criteria           struct {
		Type, Query string
		Conditions  []json.RawMessage
	}
	TimeRestriction *json.RawMessage
	Notify          destination
}

type defaultRule struct {
	Condition, NotifyType string
	Delay                 *int
	Recipient             destination
}

type defaultEscalation struct {
	ID, Name, Description string
	Enabled               bool
	Rules                 []defaultRule
	Repeat                struct {
		WaitInterval, Count                      int
		ResetRecipientStates, CloseAlertAfterAll bool
	}
}

type defaultSchedule struct {
	ID, TeamID, Name, Description, Timezone string
	Enabled                                 bool
}

type defaultRotation struct {
	ID, Name, Type  string
	StartDate       time.Time
	EndDate         *time.Time
	Length          int
	TimeRestriction *json.RawMessage
	Participants    []destination
}

func safeID(id string) bool {
	return segment(id) && len(credentials.DetectSecrets(id)) == 0
}

func (r defaultRoute) original() bool {
	// Even an unrestricted rule can report the site time zone.
	return safeID(r.ID) && r.IsDefault && r.Order == 0 && r.Criteria.Type == "match-all" &&
		len(r.Criteria.Conditions) == 0 && r.Criteria.Query == "" && r.TimeRestriction == nil &&
		r.Notify.Type == "escalation" && safeID(r.Notify.ID)
}

func (r defaultRule) matches(notify string, delay int, target destination) bool {
	return r.Condition == "if-not-acked" && r.NotifyType == notify && r.Delay != nil &&
		*r.Delay == delay && r.Recipient == target
}

// Check the whole chain before using either schedule ID. A rule pointing
// to some escalation in the same team is not enough to establish ownership.
func (e defaultEscalation) original(team, id string) bool {
	if e.ID != id || !e.Enabled || e.Description != "" || len(e.Rules) != 3 ||
		e.Repeat.WaitInterval != 0 || e.Repeat.Count != 0 || e.Repeat.ResetRecipientStates || e.Repeat.CloseAlertAfterAll {
		return false
	}
	schedule := e.Rules[0].Recipient
	// JSM can return the remaining rules in delay order. Match both
	// recipients exactly and retain the original order in the fingerprint.
	next, all := e.Rules[1], e.Rules[2]
	if next.NotifyType == "all" {
		next, all = all, next
	}
	return schedule.Type == "schedule" && safeID(schedule.ID) &&
		e.Rules[0].matches("default", 0, schedule) &&
		next.matches("next", 5, schedule) &&
		all.matches("all", 10, destination{"team", team})
}

func (r defaultRotation) original(zone string) bool {
	if !safeID(r.ID) || r.Name != "Rotation1" || r.Type != "weekly" || r.Length != 1 ||
		r.StartDate.IsZero() || r.EndDate != nil || r.TimeRestriction != nil ||
		r.Participants == nil || len(r.Participants) > 4 {
		return false
	}
	// The weekly rotation starts at midnight on Monday in the schedule's
	// time zone. The public API can return the instant in UTC.
	loc, err := time.LoadLocation(zone)
	if err != nil || zone == "Local" {
		return false
	}
	start := r.StartDate.In(loc)
	if start.Weekday() != time.Monday || start.Hour() != 0 || start.Minute() != 0 || start.Second() != 0 || start.Nanosecond() != 0 {
		return false
	}
	seen := map[string]bool{}
	for _, p := range r.Participants {
		if p.Type != "user" || !safeID(p.ID) || seen[p.ID] {
			return false
		}
		seen[p.ID] = true
	}
	return true
}

// CheckDefaults repeats the original reads without establishing new
// ownership. A rename or a change to any participant invalidates the match.
func (s Step) CheckDefaults(ctx context.Context, d Defaults) error {
	if d.CloudID != s.Ops.CloudID() {
		return errors.New("the recorded defaults belong to another site")
	}
	current, err := s.inspectDefaults(ctx, d.Team, d.Request)
	if err != nil {
		return err
	}
	if current != d {
		return errors.New("the default configuration changed after Operations was enabled")
	}
	return nil
}

// captureDefaults runs only after the enable request reports success.
// Never copy free text, participant data or API errors into the receipt.
func (s Step) captureDefaults(ctx context.Context, team, request string) ([]byte, error) {
	d, err := s.inspectDefaults(ctx, team, request)
	if err != nil {
		return nil, err
	}
	return json.Marshal(d)
}

func (s Step) inspectDefaults(ctx context.Context, team, request string) (Defaults, error) {
	if !safeID(team) || !safeID(request) || !safeID(s.Ops.CloudID()) {
		return Defaults{}, errors.New("could not identify the site, team or enablement request")
	}
	base := "/v1/teams/" + team
	routes, err := ops.List[defaultRoute](ctx, s.Ops, ops.ListRequest{Path: base + "/routing-rules"})
	if err != nil || len(routes) != 1 || !routes[0].original() {
		return Defaults{}, errors.New("could not verify a single unchanged default routing rule")
	}
	route := routes[0]
	var esc defaultEscalation
	if err := s.Ops.Get(ctx, base+"/escalations/"+route.Notify.ID, nil, &esc); err != nil || !esc.original(team, route.Notify.ID) {
		return Defaults{}, errors.New("could not verify the default escalation and its recipients")
	}
	id := esc.Rules[0].Recipient.ID
	sch, rot, err := s.originalSchedule(ctx, team, id)
	if err != nil {
		return Defaults{}, err
	}
	full, err := fingerprint(route, esc, sch, rot)
	if err != nil {
		return Defaults{}, err
	}
	rule, err := fingerprint(route)
	if err != nil {
		return Defaults{}, err
	}
	schedule, err := fingerprint(sch, rot)
	if err != nil {
		return Defaults{}, err
	}
	return Defaults{
		CloudID: s.Ops.CloudID(), Team: team, Request: request,
		Route: route.ID, Escalation: esc.ID, Schedule: id,
		Fingerprint: full, RouteFingerprint: rule, ScheduleFingerprint: schedule,
	}, nil
}

func (s Step) originalSchedule(ctx context.Context, team, id string) (defaultSchedule, defaultRotation, error) {
	path := "/v1/schedules/" + id
	var sch defaultSchedule
	if err := s.Ops.Get(ctx, path, nil, &sch); err != nil || sch.ID != id || teamID(sch.TeamID) != team ||
		!sch.Enabled || sch.Timezone == "" || sch.Description != "" {
		return defaultSchedule{}, defaultRotation{}, errors.New("could not verify the team's default schedule")
	}
	rotations, err := ops.List[defaultRotation](ctx, s.Ops, ops.ListRequest{Path: path + "/rotations"})
	if err != nil || len(rotations) != 1 || !rotations[0].original(sch.Timezone) {
		return defaultSchedule{}, defaultRotation{}, errors.New("could not verify a single weekly rotation on the default schedule")
	}
	overrides, err := ops.List[json.RawMessage](ctx, s.Ops, ops.ListRequest{Path: path + "/overrides"})
	if err != nil || len(overrides) != 0 {
		return defaultSchedule{}, defaultRotation{}, errors.New("could not verify that the default schedule has no overrides")
	}
	return sch, rotations[0], nil
}

func fingerprint(fields ...any) (string, error) {
	config, err := json.Marshal(fields)
	if err != nil {
		return "", errors.New("could not fingerprint the default configuration")
	}
	sum := sha256.Sum256(config)
	return hex.EncodeToString(sum[:]), nil
}

// ValidFor excludes legacy receipts with insufficient evidence to prove
// the schedule is unchanged after its escalation has been removed.
func (d Defaults) ValidFor(site string) bool {
	return d.CloudID == site && safeID(d.Team) && safeID(d.Route) && safeID(d.Escalation) &&
		safeID(d.Schedule) && safeID(d.Request) && d.Fingerprint != "" && d.RouteFingerprint != "" && d.ScheduleFingerprint != ""
}

func (s Step) readDefault(ctx context.Context, d Defaults) (defaultRoute, error) {
	if !d.ValidFor(s.Ops.CloudID()) {
		return defaultRoute{}, errors.New("missing or invalid enablement evidence")
	}
	var r defaultRoute
	err := s.Ops.Get(ctx, "/v1/teams/"+d.Team+"/routing-rules/"+d.Route, nil, &r)
	if err != nil {
		return defaultRoute{}, err
	}
	if !r.original() || r.ID != d.Route {
		return defaultRoute{}, errors.New("the routing rule is no longer the recorded default")
	}
	// Only the notification target may have changed.
	original := r
	original.Notify.ID = d.Escalation
	got, err := fingerprint(original)
	if err != nil || got != d.RouteFingerprint {
		return defaultRoute{}, errors.New("the default routing rule changed")
	}
	return r, nil
}

// DefaultTarget checks the rule itself even when an earlier write is uncertain.
func (s Step) DefaultTarget(ctx context.Context, d Defaults) (string, error) {
	r, err := s.readDefault(ctx, d)
	return r.Notify.ID, err
}

// CheckRetiring verifies the remaining configuration at each deletion boundary.
func (s Step) CheckRetiring(ctx context.Context, d Defaults, target string, withEscalation bool) error {
	r, err := s.readDefault(ctx, d)
	if err != nil || r.Notify.ID != target {
		return errors.New("could not verify the approved routing target")
	}
	sch, rot, err := s.originalSchedule(ctx, d.Team, d.Schedule)
	if err != nil {
		return err
	}
	if hash, err := fingerprint(sch, rot); err != nil || hash != d.ScheduleFingerprint {
		return errors.New("the generated schedule changed")
	}
	if !withEscalation {
		return nil
	}
	var esc defaultEscalation
	if err := s.Ops.Get(ctx, "/v1/teams/"+d.Team+"/escalations/"+d.Escalation, nil, &esc); err != nil || !esc.original(d.Team, d.Escalation) {
		return errors.New("could not verify the generated escalation")
	}
	r.Notify.ID = d.Escalation
	if hash, err := fingerprint(r, esc, sch, rot); err != nil || hash != d.Fingerprint {
		return errors.New("the generated escalation changed")
	}
	return nil
}
