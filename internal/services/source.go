package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
)

// pdService is what the step reads of a PagerDuty service. Most of it is
// read only to say what is not migrated.
type pdService struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Status      string  `json:"status"`
	Teams       []pdRef `json:"teams"`
	Policy      *pdRef  `json:"escalation_policy"`

	Urgency          *urgencyRule      `json:"incident_urgency_rule"`
	AckTimeout       *int              `json:"acknowledgement_timeout"`
	AutoResolve      *int              `json:"auto_resolve_timeout"`
	ScheduledActions []json.RawMessage `json:"scheduled_actions"`
	Grouping         *string           `json:"alert_grouping"`
	GroupingTimeout  *int              `json:"alert_grouping_timeout"`
	GroupingRule     *struct {
		Type *string `json:"type"`
	} `json:"alert_grouping_parameters"`
	AutoPause *struct {
		Enabled bool `json:"enabled"`
	} `json:"auto_pause_notifications_parameters"`
	Integrations []json.RawMessage `json:"integrations"`
	Addons       []json.RawMessage `json:"addons"`
	ResponsePlay *pdRef            `json:"response_play"`
}

// pdRef is a PagerDuty object named inside another. A reference carries the
// object's name as its summary; an included object carries it as its name.
type pdRef struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Summary string `json:"summary"`
}

type urgencyRule struct {
	Type    string `json:"type"`
	Urgency string `json:"urgency"`
	During  struct {
		Urgency string `json:"urgency"`
	} `json:"during_support_hours"`
	Outside struct {
		Urgency string `json:"urgency"`
	} `json:"outside_support_hours"`
}

// The PagerDuty settings of a service that JSM services have no place for.
// The first group changes how an incident escalates.
const (
	lowUrgency          = "low_urgency"
	severityUrgency     = "severity_based_urgency"
	supportHoursUrgency = "support_hours_urgency"
	unknownUrgency      = "unrecognized_urgency"
	ackTimeout          = "acknowledgement_timeout"
	autoResolve         = "auto_resolve_timeout"

	scheduledActions = "scheduled_actions"
	alertGrouping    = "alert_grouping"
	autoPause        = "auto_pause_notifications"
	integrations     = "integrations"
	addons           = "addons"
	responsePlay     = "response_play"
)

// setting is what the rule makes of a service's incidents, or empty for a
// service whose incidents are all of high urgency, which is what an alert in
// JSM amounts to.
func (r *urgencyRule) setting() string {
	if r == nil {
		return unknownUrgency
	}
	switch r.Type {
	case "constant":
		switch r.Urgency {
		case "high":
			return ""
		case "low":
			return lowUrgency
		case "severity_based":
			return severityUrgency
		}
	case "use_support_hours":
		if r.During.Urgency == "high" && r.Outside.Urgency == "high" {
			return ""
		}
		return supportHoursUrgency
	}
	return unknownUrgency
}

// source is a PagerDuty service as the snapshot keeps it.
type source struct {
	// Name is empty with NameWithheld when the name holds sensitive data.
	Name                string `json:"name,omitempty"`
	NameWithheld        bool   `json:"name_withheld,omitempty"`
	Description         string `json:"description,omitempty"`
	DescriptionWithheld bool   `json:"description_withheld,omitempty"`
	// Status is PagerDuty's: active, warning, critical, maintenance or
	// disabled.
	Status string       `json:"status,omitempty"`
	Teams  []sourceTeam `json:"teams,omitempty"`
	// Policy is the ID of the service's escalation policy.
	Policy string `json:"policy,omitempty"`
	// Settings are the settings in use that are not migrated, by the names
	// above, in their order.
	Settings []string `json:"settings,omitempty"`
}

type sourceTeam struct {
	ID string `json:"id"`
	// Name is empty when PagerDuty gave none, or one that holds sensitive
	// data.
	Name string `json:"name,omitempty"`
}

// stored is the service as the snapshot keeps it. Only the ID of an object
// PagerDuty names is checked here: Put checks the service's own.
func (p pdService) stored() (source, error) {
	out := source{}
	var ok bool
	// Without the spaces around it, as the teams step keeps a name: they
	// make two names of one, and a name of nothing but spaces is none.
	if out.Name, ok = storable(strings.TrimSpace(p.Name)); !ok {
		out.NameWithheld = true
	}
	if out.Description, ok = storable(p.Description); !ok {
		out.DescriptionWithheld = true
	}
	out.Status, _ = storable(p.Status)
	for _, t := range p.Teams {
		if !plainID(t.ID) {
			return source{}, errors.New("missing or invalid PagerDuty team ID on a service")
		}
		name := t.Name
		if name == "" {
			name = t.Summary
		}
		name, _ = storable(name)
		out.Teams = append(out.Teams, sourceTeam{ID: t.ID, Name: name})
	}
	if p.Policy != nil && p.Policy.ID != "" {
		if !plainID(p.Policy.ID) {
			return source{}, errors.New("invalid PagerDuty escalation policy ID on a service")
		}
		out.Policy = p.Policy.ID
	}
	add := func(name string, inUse bool) {
		if inUse {
			out.Settings = append(out.Settings, name)
		}
	}
	urgency := p.Urgency.setting()
	add(urgency, urgency != "")
	add(ackTimeout, p.AckTimeout != nil)
	add(autoResolve, p.AutoResolve != nil)
	add(scheduledActions, len(p.ScheduledActions) > 0)
	add(alertGrouping, p.Grouping != nil || p.GroupingTimeout != nil || (p.GroupingRule != nil && p.GroupingRule.Type != nil))
	add(autoPause, p.AutoPause != nil && p.AutoPause.Enabled)
	add(integrations, len(p.Integrations) > 0)
	add(addons, len(p.Addons) > 0)
	add(responsePlay, p.ResponsePlay != nil)
	return out, nil
}

// serviceInclude is what PagerDuty adds to each service: the teams and the
// policy with their names, and the auto-pause setting, which it leaves out
// otherwise.
var serviceInclude = []string{"teams", "escalation_policies", "auto_pause_notifications_parameters"}

// searchLetters split a list that goes past PagerDuty's window by name.
const searchLetters = "abcdefghijklmnopqrstuvwxyz0123456789"

func (s Step) readSource(ctx context.Context, w *discover.Writer) error {
	seen := map[string]source{}
	if err := s.readServices(ctx, w, seen); err != nil {
		return err
	}
	return s.readFields(ctx, w, slices.Sorted(maps.Keys(seen)))
}

// readServices reads the account's services into the snapshot and into seen,
// by ID.
func (s Step) readServices(ctx context.Context, w *discover.Writer, seen map[string]source) error {
	save := func(list []pdService) error {
		for _, p := range list {
			svc, err := p.stored()
			if err != nil {
				return err
			}
			if previous, ok := seen[p.ID]; ok {
				if !reflect.DeepEqual(previous, svc) {
					return errors.New("a PagerDuty service changed during the read; repeat the read")
				}
				continue
			}
			if err := w.Put(kindService, p.ID, svc); err != nil {
				return err
			}
			seen[p.ID] = svc
		}
		return nil
	}
	list := func(filter url.Values) ([]pdService, pd.Coverage, error) {
		query := url.Values{"include[]": slices.Clone(serviceInclude)}
		for k, v := range filter {
			query[k] = v
		}
		return pd.List[pdService](ctx, s.PD, pd.ListRequest{Path: "/services", Key: "services", Query: query})
	}

	services, coverage, err := list(nil)
	if saveErr := save(services); saveErr != nil {
		return saveErr
	}
	if err != nil {
		return fmt.Errorf("reading PagerDuty services: %w", err)
	}
	if coverage.Complete() && ((coverage.Total < 0 && len(seen) == coverage.Read) || len(seen) == coverage.Total) {
		return nil
	}
	if !coverage.Capped {
		return fmt.Errorf("incomplete PagerDuty service list: read %d services, PagerDuty reports %d", len(seen), coverage.Total)
	}

	// The list goes past the window PagerDuty lets an offset reach, so the
	// rest is read through filters. They overlap and can hit the window
	// themselves, so only as many distinct services as PagerDuty counts
	// prove that every one was read.
	part := func(filter url.Values) error {
		services, _, err := list(filter)
		if err != nil {
			return fmt.Errorf("reading a part of the PagerDuty services: %w", err)
		}
		return save(services)
	}
	teams, _, err := pd.List[pdRef](ctx, s.PD, pd.ListRequest{Path: "/teams", Key: "teams"})
	if err != nil && !errors.Is(err, httperr.ErrNotInPlan) {
		return fmt.Errorf("splitting the PagerDuty service list by team: %w", err)
	}
	for _, t := range teams {
		if !plainID(t.ID) {
			return errors.New("missing or invalid PagerDuty team ID")
		}
		if err := part(url.Values{"team_ids[]": {t.ID}}); err != nil {
			return err
		}
	}
	if coverage.Total >= 0 {
		// A name search reaches the services without a team. It finds a
		// name by the letters and digits it holds, so it can miss one that
		// has none of these.
		for _, letter := range searchLetters {
			if len(seen) >= coverage.Total {
				break
			}
			if err := part(url.Values{"query": {string(letter)}}); err != nil {
				return err
			}
		}
		if len(seen) == coverage.Total {
			return nil
		}
	}
	return fmt.Errorf("PagerDuty's paging limit was reached: read %d distinct services of %d, and the searches by team and by name found no more",
		len(seen), coverage.Total)
}

// sourceService is a PagerDuty service of a read, with its ID and the
// values of its custom fields.
type sourceService struct {
	ID string
	source
	Fields []fieldValue
	// FieldsUnread is why the values could not be read, or empty when they
	// were, or when the plan says for all services at once that they were
	// not (fieldsNote).
	FieldsUnread string
}

// sourceServices returns the PagerDuty services of a read, by ID.
func sourceServices(ctx context.Context, pagerDuty *discover.Snapshot) ([]sourceService, error) {
	objects, err := pagerDuty.List(ctx, Step{}.Name(), kindService)
	if err != nil {
		return nil, err
	}
	out := make([]sourceService, len(objects))
	byID := make(map[string]*sourceService, len(objects))
	for i, o := range objects {
		out[i].ID = o.ID
		if err := json.Unmarshal(o.Payload, &out[i].source); err != nil {
			return nil, err
		}
		byID[o.ID] = &out[i]
	}
	// What the read kept about custom fields is listed once for all
	// services: asked for service by service, it is a query for each.
	about := func(kind string, into func(*sourceService) any) error {
		objects, err := pagerDuty.List(ctx, Step{}.Name(), kind)
		if err != nil {
			return err
		}
		for _, o := range objects {
			if svc := byID[o.ID]; svc != nil {
				if err := json.Unmarshal(o.Payload, into(svc)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := about(kindFields, func(svc *sourceService) any { return &svc.Fields }); err != nil {
		return nil, err
	}
	if err := about(kindFieldsUnread, func(svc *sourceService) any { return &svc.FieldsUnread }); err != nil {
		return nil, err
	}
	return out, nil
}
