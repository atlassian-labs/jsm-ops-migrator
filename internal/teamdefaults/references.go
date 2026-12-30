package teamdefaults

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
)

// A successful delete response is too late to discover a dangling
// reference. Check the site again immediately before each deletion. Never
// interpret a missing endpoint, partial list or inaccessible page as empty.
var (
	errIncomplete = errors.New("the site reference inventory was incomplete")
	errReferenced = errors.New("another configuration still references the generated object")
)

type reference struct{ Type, ID string }

func (r reference) validTarget() bool {
	return segment(r.ID) && slices.Contains([]string{"escalation", "schedule", "team", "user"}, r.Type)
}

func (r reference) check(id string) error {
	if r.ID == id {
		return errReferenced
	}
	if r.Type == "none" || r.Type == "noone" {
		return nil
	}
	if !r.validTarget() {
		return errIncomplete
	}
	return nil
}

func (a approval) unused(ctx context.Context, c *ops.Client, kind string) error {
	id := a.Defaults.Escalation
	if kind == scheduleKind {
		id = a.Defaults.Schedule
	}
	var obj struct{ ID, Name string }
	if err := c.Get(ctx, a.path(kind), nil, &obj); err != nil || obj.ID != id || obj.Name == "" {
		return errIncomplete
	}
	// The integrations and global policy lists require site-level access.
	// Team membership alone cannot establish complete visibility.
	scan := inventory{ctx: ctx, c: c, id: id, name: obj.Name}
	for _, path := range []string{"/v1/integrations", "/v1/syncs", "/v1/alerts/policies", "/v1/maintenances"} {
		if err := scan.configurations(path, ""); err != nil {
			return err
		}
	}
	teams, err := escalations.OperationsTeams(ctx, c)
	if err != nil || !slices.Contains(teams, a.Defaults.Team) {
		return errIncomplete
	}
	if err := scan.escalations("/v1", false, a); err != nil {
		return err
	}
	for _, team := range teams {
		path := "/v1/teams/" + team
		routes, err := ops.List[struct {
			ID        string
			IsDefault bool
			Notify    reference
		}](ctx, c, ops.ListRequest{Path: path + "/routing-rules"})
		if err != nil || len(routes) == 0 {
			return errIncomplete
		}
		defaults := 0
		for _, r := range routes {
			if !segment(r.ID) {
				return errIncomplete
			}
			if err := r.Notify.check(id); err != nil {
				return err
			}
			if r.IsDefault {
				defaults++
				if team == a.Defaults.Team && (r.ID != a.Defaults.Route || r.Notify != (reference{escalationKind, a.Target.ID})) {
					return errIncomplete
				}
			}
		}
		if defaults != 1 {
			return errIncomplete
		}
		if err := scan.escalations(path, team == a.Defaults.Team, a); err != nil {
			return err
		}
		for _, typ := range []string{"alert", "notification"} {
			if err := scan.configurations(path+"/policies", typ); err != nil {
				return err
			}
		}
		if err := scan.configurations(path+"/maintenances", ""); err != nil {
			return err
		}
	}
	return scan.schedules(a.Defaults.Schedule)
}

type inventory struct {
	ctx      context.Context
	c        *ops.Client
	id, name string
}

func (v inventory) escalations(base string, owner bool, a approval) error {
	list, err := ops.List[struct {
		ID    string
		Rules []struct{ Recipient reference }
	}](v.ctx, v.c, ops.ListRequest{Path: base + "/escalations"})
	if err != nil {
		return errIncomplete
	}
	old, replacement := false, false
	for _, e := range list {
		if !segment(e.ID) || len(e.Rules) == 0 {
			return errIncomplete
		}
		if e.ID == a.Defaults.Escalation {
			if !owner || old || v.id != e.ID {
				return errIncomplete
			}
			old = true
		}
		if e.ID == a.Target.ID {
			if !owner || replacement {
				return errIncomplete
			}
			replacement = true
		}
		for _, r := range e.Rules {
			if err := r.Recipient.check(v.id); err != nil {
				return err
			}
		}
	}
	if owner && (!replacement || old != (v.id == a.Defaults.Escalation)) {
		return errIncomplete
	}
	return nil
}

func (v inventory) schedules(original string) error {
	list, err := ops.List[struct{ ID string }](v.ctx, v.c, ops.ListRequest{Path: "/v1/schedules"})
	if err != nil {
		return errIncomplete
	}
	found := false
	for _, s := range list {
		if !segment(s.ID) {
			return errIncomplete
		}
		if s.ID == original {
			found = true
		}
		path := "/v1/schedules/" + s.ID
		rotations, err := ops.List[struct{ Participants []reference }](v.ctx, v.c, ops.ListRequest{Path: path + "/rotations"})
		if err != nil {
			return errIncomplete
		}
		for _, r := range rotations {
			if r.Participants == nil {
				return errIncomplete
			}
			for _, p := range r.Participants {
				if err := p.check(v.id); err != nil {
					return err
				}
			}
		}
		overrides, err := ops.List[struct{ Responder reference }](v.ctx, v.c, ops.ListRequest{Path: path + "/overrides"})
		if err != nil {
			return errIncomplete
		}
		for _, o := range overrides {
			if err := o.Responder.check(v.id); err != nil {
				return err
			}
		}
	}
	if !found {
		return errIncomplete
	}
	return nil
}

// Some policy and action mappings encode responders as strings or names.
// Examine their details in memory only. Do not retain or print integration data.
func (v inventory) mentions(value any) bool {
	switch x := value.(type) {
	case string:
		return strings.Contains(x, v.id) || strings.Contains(strings.ToLower(x), strings.ToLower(v.name))
	case []any:
		for _, e := range x {
			if v.mentions(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range x {
			if k == v.id || v.mentions(e) {
				return true
			}
		}
	}
	return false
}

func (v inventory) configurations(path, typ string) error {
	// Identify the failing collection without exposing response bodies,
	// customer-entered values or integration credentials.
	collection := path[strings.LastIndexByte(path, '/')+1:]
	unknown := fmt.Errorf("%w while checking %s", errIncomplete, collection)
	used := fmt.Errorf("%w in %s", errReferenced, collection)
	var q url.Values
	if typ != "" {
		q = url.Values{"type": {typ}}
	}
	list, err := ops.List[map[string]any](v.ctx, v.c, ops.ListRequest{Path: path, Query: q})
	if err != nil {
		return unknown
	}
	for _, item := range list {
		id, ok := item["id"].(string)
		if !ok || !segment(id) {
			return unknown
		}
		if v.mentions(item) {
			return used
		}
		var detail map[string]any
		if err := v.c.Get(v.ctx, path+"/"+id, nil, &detail); err != nil || detail["id"] != id {
			return unknown
		}
		if v.mentions(detail) {
			return used
		}
		if !completeDetail(collection, typ, detail) {
			return unknown
		}
		if collection == "integrations" || collection == "syncs" {
			if err := v.configurations(path+"/"+id+"/actions", ""); err != nil {
				return err
			}
		}
	}
	return nil
}

func staticResponder(value any) bool {
	switch r := value.(type) {
	case string:
		return strings.TrimSpace(r) != "" && !strings.Contains(r, "{{")
	case map[string]any:
		typ, _ := r["type"].(string)
		id, _ := r["id"].(string)
		target := reference{Type: strings.ToLower(typ), ID: id}
		return target.validTarget() && !strings.Contains(fmt.Sprint(r), "{{")
	default:
		return false
	}
}

// A list row masquerading as a detail, or a dynamic responder expression,
// cannot establish that the object is unused.
func completeDetail(collection, typ string, detail map[string]any) bool {
	kind, _ := detail["type"].(string)
	switch collection {
	case "maintenances":
		_, ok := detail["rules"].([]any)
		return ok
	case "policies":
		if typ == "notification" {
			return strings.EqualFold(kind, "notification") && detail["filter"] != nil
		}
		responders, ok := detail["responders"].([]any)
		if !ok || !strings.EqualFold(kind, "alert") {
			return false
		}
		for _, value := range responders {
			if !staticResponder(value) {
				return false
			}
		}
		return true
	case "integrations", "syncs":
		return kind != "" && detail["enabled"] != nil
	case "actions":
		if kind == "" {
			return false
		}
		if detail["direction"] == "outgoing" {
			return true
		}
		fields, ok := detail["fieldMappings"].(map[string]any)
		if !ok || detail["direction"] != "incoming" {
			return false
		}
		for key, value := range fields {
			if strings.Contains(strings.ToLower(key), "responder") && strings.Contains(fmt.Sprint(value), "{{") {
				return false
			}
		}
		return true
	default:
		return false
	}
}
