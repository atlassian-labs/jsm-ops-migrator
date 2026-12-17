package escalations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/decode"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
)

// pdRef is a reference to a PagerDuty object, such as a target or a team.
type pdRef struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// present reports whether raw, a field read only for whether it is set,
// holds a value.
func present(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null", "false", `""`:
		return false
	}
	return true
}

// number is a whole number as PagerDuty gives one, such as a delay.
type number struct {
	// Value is the number, and 0 when Given is false.
	Value int
	// Given means PagerDuty gave a JSON integer. It is false for null, a
	// fraction, a string and a number an int cannot hold.
	Given bool
}

// UnmarshalJSON never returns an error, for the reason strategy's never
// does: a number in another form would fail its whole page and with it the
// read, where a number that was not given is one policy to report, or one
// timeout that counts as off.
func (n *number) UnmarshalJSON(b []byte) error {
	*n = number{}
	var v int
	// Before the decoder: null decodes into an int and leaves it 0.
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) || json.Unmarshal(b, &v) != nil {
		return nil
	}
	*n = number{Value: v, Given: true}
	return nil
}

// pdRule is an escalation rule as PagerDuty lists it.
type pdRule struct {
	Delay    number   `json:"escalation_delay_in_minutes"`
	Targets  []pdRef  `json:"targets"`
	Strategy strategy `json:"escalation_rule_assignment_strategy"`
}

// pdPolicy is an escalation policy as PagerDuty lists it.
type pdPolicy struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Loops       number   `json:"num_loops"`
	Rules       []pdRule `json:"escalation_rules"`
	Teams       []pdRef  `json:"teams"`
}

// strategy is how a rule assigns an incident among its targets. PagerDuty
// describes it both as a string and as an object with a type, so both are
// read, and a list of either too.
type strategy struct {
	// Kind is strategyEveryone, strategyRoundRobin or empty for none stated.
	Kind string
	// Unknown means the value is none of those.
	Unknown bool
}

// UnmarshalJSON never returns an error: a field that fails to decode fails
// its whole page and with it the read, where an unknown strategy is one
// policy to report.
func (s *strategy) UnmarshalJSON(b []byte) error {
	s.Kind, s.Unknown = readStrategy(b, false)
	return nil
}

var (
	errNoType = errors.New("the object has no type")
	errNested = errors.New("a list inside a list")
)

// readStrategy reads a strategy in any of its shapes. The members of a list
// must all say the same, and nested says raw is such a member, which cannot
// be a list itself.
func readStrategy(raw json.RawMessage, nested bool) (kind string, unknown bool) {
	// Before the decoders: null decodes into a string, an object and a list
	// alike.
	if t := bytes.TrimSpace(raw); len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return "", false
	}
	var name string
	var object struct {
		Type string `json:"type"`
	}
	var list []json.RawMessage
	shape, _ := decode.OneOf(raw,
		func(r json.RawMessage) error { return json.Unmarshal(r, &name) },
		func(r json.RawMessage) error {
			if err := json.Unmarshal(r, &object); err != nil {
				return err
			}
			if object.Type == "" {
				return errNoType
			}
			return nil
		},
		func(r json.RawMessage) error {
			if nested {
				return errNested
			}
			return json.Unmarshal(r, &list)
		},
	)
	switch shape {
	case 0:
		kind = name
	case 1:
		kind = object.Type
	case 2:
		for i, member := range list {
			k, u := readStrategy(member, true)
			if u || (i > 0 && k != kind) {
				return "", true
			}
			kind = k
		}
	default:
		return "", true
	}
	switch kind {
	case "", strategyEveryone, strategyRoundRobin:
		return kind, false
	}
	return "", true
}

// What a policy can lack, as policy.Unreadable says it.
const (
	noLoops  = "PagerDuty gave no usable repeat count for the policy."
	noLevels = "PagerDuty lists no escalation rule for the policy."
	noDelay  = "PagerDuty gave no usable delay for one of the policy's escalation rules."
	noTarget = "One of the policy's escalation rules has no target."
	noTeamID = "PagerDuty gave no ID for one of the policy's teams."
)

// targetKind is the kind of target a PagerDuty type names, whether PagerDuty
// gave the object or a reference to it.
func targetKind(pdType string) string {
	switch pdType {
	case "user", "user_reference":
		return userTarget
	case "schedule", "schedule_reference", "schedule_v3_reference":
		return scheduleTarget
	}
	return unknownTarget
}

// refIDs are the IDs of refs, in their order.
func refIDs(refs []pdRef) []string {
	var out []string
	for _, r := range refs {
		if r.ID != "" {
			out = append(out, r.ID)
		}
	}
	return out
}

// normalise turns a policy as PagerDuty lists it into the one the snapshot
// keeps.
func normalise(p pdPolicy) policy {
	out := policy{
		ID: p.ID, Name: strings.TrimSpace(p.Name), Description: strings.TrimSpace(p.Description),
		Teams: refIDs(p.Teams),
	}
	if len(credentials.DetectSecrets(out.Name)) != 0 {
		out.Name, out.NameWithheld = "", true
	}
	if sensitive(out.Description) {
		out.Description, out.DescriptionWithheld = "", true
	}
	lacks := func(what string) {
		if out.Unreadable == "" {
			out.Unreadable = what
		}
	}
	if !p.Loops.Given || p.Loops.Value < 0 {
		lacks(noLoops)
	} else {
		out.Loops = p.Loops.Value
	}
	if len(p.Rules) == 0 {
		lacks(noLevels)
	}
	for _, r := range p.Rules {
		l := level{Strategy: r.Strategy.Kind}
		if r.Strategy.Unknown {
			l.Strategy = strategyUnknown
		}
		if !r.Delay.Given || r.Delay.Value < 0 {
			lacks(noDelay)
		} else {
			l.Delay = r.Delay.Value
		}
		for _, t := range r.Targets {
			l.Targets = append(l.Targets, target{Kind: targetKind(t.Type), ID: t.ID, Type: t.Type})
		}
		if len(l.Targets) == 0 {
			lacks(noTarget)
		}
		out.Levels = append(out.Levels, l)
	}
	// refIDs leaves out a team without an ID, and a policy with no other
	// team would then be planned as one that has no team.
	if slices.ContainsFunc(p.Teams, func(r pdRef) bool { return r.ID == "" }) {
		lacks(noTeamID)
	}
	return out
}

// pdUrgency is the urgency a service gives its incidents.
type pdUrgency struct {
	Type    string `json:"type"`
	Urgency string `json:"urgency"`
}

// pdService is a service as PagerDuty lists it.
type pdService struct {
	ID     string  `json:"id"`
	Policy *pdRef  `json:"escalation_policy"`
	Teams  []pdRef `json:"teams"`
	// Ack and Resolve are in seconds; a timeout that is off is null or 0, and
	// one that is not a whole number counts as off.
	Ack     number `json:"acknowledgement_timeout"`
	Resolve number `json:"auto_resolve_timeout"`
	Urgency *struct {
		pdUrgency
		During  *pdUrgency `json:"during_support_hours"`
		Outside *pdUrgency `json:"outside_support_hours"`
	} `json:"incident_urgency_rule"`
	// Only whether the service has support hours and scheduled actions is
	// read, so their times never reach the snapshot.
	SupportHours json.RawMessage   `json:"support_hours"`
	Scheduled    []json.RawMessage `json:"scheduled_actions"`
}

// settings are the setting constants that apply to the service.
func (s pdService) settings() []string {
	var urgencies []string
	supportHours := present(s.SupportHours) || len(s.Scheduled) > 0
	if u := s.Urgency; u != nil {
		urgencies = append(urgencies, u.Urgency)
		for _, part := range []*pdUrgency{u.During, u.Outside} {
			if part != nil {
				urgencies = append(urgencies, part.Urgency)
			}
		}
		supportHours = supportHours || u.Type == "use_support_hours"
	}
	var out []string
	add := func(setting string, applies bool) {
		if applies {
			out = append(out, setting)
		}
	}
	add(settingLowUrgency, slices.Contains(urgencies, "low"))
	add(settingSeverityUrgency, slices.Contains(urgencies, "severity_based"))
	add(settingSupportHours, supportHours)
	add(settingAckTimeout, s.Ack.Value > 0)
	add(settingAutoResolve, s.Resolve.Value > 0)
	return out
}

// whole reports, as an error, a list that PagerDuty did not give in full:
// one longer than its paging reaches, one that ended early, and one whose
// distinct IDs are not as many as PagerDuty says the list holds, which
// happens when the list changes between two pages.
func whole(what string, c pd.Coverage, distinct int) error {
	switch {
	case c.Capped:
		return fmt.Errorf("PagerDuty holds more %s than the %d its paging reaches", what, pd.Window)
	case !c.Complete() || distinct != c.Read || (c.Total >= 0 && distinct != c.Total):
		return fmt.Errorf("PagerDuty listed %d %s, %d of them distinct, and reported %d in all", c.Read, what, distinct, c.Total)
	}
	return nil
}

// readPagerDuty reads the policies and the services. Nothing is kept until
// both lists are known to be whole: a plan made from half of either would
// report a policy as unused, or leave one out, without saying so.
func (s Step) readPagerDuty(ctx context.Context, w *discover.Writer) error {
	// The one include asks for each rule's assignment strategy. Targets and
	// teams come as references, which is all the plan uses of them.
	listed, coverage, err := pd.List[pdPolicy](ctx, s.PD, pd.ListRequest{
		Path: "/escalation_policies", Key: "escalation_policies",
		Query: url.Values{"include[]": {"escalation_rule_assignment_strategies"}},
	})
	if err != nil && len(listed) > 0 {
		// Without its kind, as for the services below: a list that failed
		// after its first page is not one the account's plan does not
		// include.
		return fmt.Errorf("reading PagerDuty escalation policies: %v", err)
	}
	if err != nil {
		return fmt.Errorf("reading PagerDuty escalation policies: %w", err)
	}
	seen := map[string]bool{}
	for _, p := range listed {
		if !segment(p.ID) {
			return errors.New("a PagerDuty escalation policy has no usable ID")
		}
		seen[p.ID] = true
	}
	if err := whole("escalation policies", coverage, len(seen)); err != nil {
		return err
	}

	services, coverage, err := pd.List[pdService](ctx, s.PD, pd.ListRequest{Path: "/services", Key: "services"})
	if err != nil {
		// Without its kind: the policies were read, so services that are not
		// in the account's plan are not a read that had nothing to read,
		// which the engine counts as complete.
		return fmt.Errorf("reading PagerDuty services: %v", err)
	}
	seen = map[string]bool{}
	for _, svc := range services {
		if !segment(svc.ID) {
			return errors.New("a PagerDuty service has no usable ID")
		}
		seen[svc.ID] = true
	}
	if err := whole("services", coverage, len(seen)); err != nil {
		return err
	}

	for _, p := range listed {
		if err := w.Put(policyKind, p.ID, normalise(p)); err != nil {
			return err
		}
	}
	for _, svc := range services {
		kept := service{ID: svc.ID, Teams: refIDs(svc.Teams), Settings: svc.settings()}
		if svc.Policy != nil {
			kept.Policy = svc.Policy.ID
		}
		if err := w.Put(serviceKind, svc.ID, kept); err != nil {
			return err
		}
	}
	return nil
}
