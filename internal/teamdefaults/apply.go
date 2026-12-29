package teamdefaults

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/teams"
)

const (
	route          = "routing_rule"
	escalationKind = "escalation"
	scheduleKind   = "schedule"
)

type approval struct {
	Source, Policy string
	Defaults       teams.Defaults
	Target         escalations.Replacement
	Schedules      map[string]schedules.Recipient
}

func (a approval) root() string { return "team_defaults/" + a.Source }

func confirmed(team enabledTeam, eligible []option, chosen string) ([]review.Item, error) {
	i := slices.IndexFunc(eligible, func(o option) bool { return o.policy == chosen })
	if i < 0 || chosen == "" {
		return nil, errors.New("the selected policy is not eligible for this team")
	}
	o := eligible[i]
	d := team.defaults
	a := approval{Source: team.source, Policy: o.policy, Defaults: d, Target: o.target, Schedules: o.schedules}
	body, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	dependencies := []string{"teams/" + a.Source, "escalations/" + a.Policy}
	dependencies = append(dependencies, o.checks...)
	// Each write has its own intent and receipt. Depend directly on the live
	// checks too, so resume can repeat them for any remaining deletion.
	var items []review.Item
	add := func(key string, action review.Action, kind, id, summary string) {
		items = append(items, review.Item{Key: key, Action: action, JSM: &review.Ref{Type: kind, ID: id}, Payload: body, Summary: summary, DependsOn: slices.Clone(dependencies)})
		dependencies = append(dependencies, key)
	}
	add(a.root(), review.Update, route, d.Route, fmt.Sprintf("Confirmed for team %s. Point default rule %s at %s. Verify the change before cleanup.", review.Quote(d.Team), review.Quote(d.Route), o.label()))
	add(a.root()+"/escalation", review.Delete, escalationKind, d.Escalation, "Delete generated escalation "+review.Quote(d.Escalation)+" only if unchanged and unused.")
	add(a.root()+"/schedule", review.Delete, scheduleKind, d.Schedule, "Delete generated schedule "+review.Quote(d.Schedule)+" only after confirming the escalation is gone and the schedule is unchanged and unused.")
	return items, nil
}

func segment(id string) bool { return id != "" && id != "." && id != ".." && url.PathEscape(id) == id }

var errInvalid = errors.New("invalid or incomplete team default approval")

func (s Step) decode(it review.Item) (approval, error) {
	var a approval
	if json.Unmarshal(it.Payload, &a) != nil || it.JSM == nil || it.PagerDuty != nil || !segment(a.Source) || !segment(a.Policy) {
		return approval{}, errInvalid
	}
	d, t := a.Defaults, a.Target
	if !d.ValidFor(s.Teams.Ops.CloudID()) || d.Team != t.Team || !segment(t.ID) || t.ID == d.Escalation || t.Fingerprint == "" || len(t.Users)+len(t.Schedules) == 0 || len(t.Schedules) != len(a.Schedules) {
		return approval{}, errInvalid
	}
	key, kind, id, action := a.root(), route, d.Route, review.Update
	required := []string{"teams/" + a.Source, "escalations/" + a.Policy}
	for source := range t.Users {
		required = append(required, "users/"+source)
	}
	for source, dest := range t.Schedules {
		if !segment(dest) || dest == d.Schedule || a.Schedules[source].ID != dest {
			return approval{}, errInvalid
		}
		required = append(required, schedules.RecipientKey(source))
	}
	switch it.JSM.Type {
	case route:
	case escalationKind, scheduleKind:
		required = append(required, key)
		if it.JSM.Type == escalationKind {
			key, kind, id, action = key+"/escalation", escalationKind, d.Escalation, review.Delete
		} else {
			required = append(required, key+"/escalation")
			key, kind, id, action = key+"/schedule", scheduleKind, d.Schedule, review.Delete
		}
	default:
		return approval{}, errInvalid
	}
	if it.Key != key || it.Action != action || it.JSM.Type != kind || it.JSM.ID != id || len(required) != len(it.DependsOn) {
		return approval{}, errInvalid
	}
	for _, k := range required {
		if !slices.Contains(it.DependsOn, k) {
			return approval{}, errInvalid
		}
	}
	return a, nil
}

func (s Step) CheckItemConfig(it review.Item) error { _, err := s.decode(it); return err }

func (a approval) ready(kind string, deps run.Results) bool {
	done := func(key, typ, id string) bool {
		got := deps[key]
		return got.State == review.Done && got.JSM != nil && *got.JSM == (review.Ref{Type: typ, ID: id})
	}
	return done("teams/"+a.Source, "team", a.Defaults.Team) && done("escalations/"+a.Policy, escalationKind, a.Target.ID) &&
		(kind == route || done(a.root(), route, a.Defaults.Route)) &&
		(kind != scheduleKind || done(a.root()+"/escalation", escalationKind, a.Defaults.Escalation))
}

func (a approval) path(kind string) string {
	base := "/v1/teams/" + a.Defaults.Team
	switch kind {
	case route:
		return base + "/routing-rules/" + a.Defaults.Route
	case escalationKind:
		return base + "/escalations/" + a.Defaults.Escalation
	default:
		return "/v1/schedules/" + a.Defaults.Schedule
	}
}

func decline(reason string) (run.Outcome, error) {
	return run.Outcome{Declined: true, Messages: []messages.Message{{Class: messages.ManualTask, Code: "team_defaults_preserved", Text: "No change was sent for this item because " + reason + ". Review the remaining objects in JSM."}}}, nil
}

func (s Step) Apply(ctx context.Context, it review.Item, deps run.Results) (run.Outcome, error) {
	a, err := s.decode(it)
	if err != nil {
		return run.Outcome{}, messages.ValidationFailed(err)
	}
	kind := it.JSM.Type
	if !a.ready(kind, deps) {
		return decline("a required migration or cleanup step was not verified")
	}
	c := s.Teams.Ops
	write := ops.Write{Path: a.path(kind)}
	if kind == route {
		if err := s.Teams.CheckDefaults(ctx, a.Defaults); err != nil {
			return decline(err.Error())
		}
		write.Method = ops.MethodPatch
		write.Body = map[string]any{"notify": map[string]string{"type": escalationKind, "id": a.Target.ID}}
	} else {
		if err := a.unused(ctx, c, kind); err != nil {
			return decline(err.Error())
		}
		if kind == scheduleKind && !a.absent(ctx, c, escalationKind) {
			return decline("removal of the original escalation is unconfirmed")
		}
		if err := s.Teams.CheckRetiring(ctx, a.Defaults, a.Target.ID, kind == escalationKind); err != nil {
			return decline(err.Error())
		}
		write.Method = ops.MethodDelete
	}
	if err := a.Target.Verify(ctx, c, a.Schedules, deps); err != nil {
		return decline(err.Error())
	}
	want := a.Target.ID
	if kind == route {
		want = a.Defaults.Escalation
	}
	if current, err := s.Teams.DefaultTarget(ctx, a.Defaults); err != nil || current != want {
		return decline("the default routing rule or its target could not be verified")
	}
	// The last staffed shift can end during the live reads above.
	now := time.Now()
	for source := range a.Target.Schedules {
		if !deps[schedules.RecipientKey(source)].LastCoverageEnd.After(now) {
			return decline("a replacement schedule no longer has verified coverage")
		}
	}
	res, err := c.Write(ctx, write, nil)
	out := run.Outcome{Status: res.Status, RequestID: res.RequestID}
	if err != nil {
		return out, err
	}
	check := s.lookup(ctx, a, *it.JSM)
	if check.Outcome == run.LookupFound {
		out.JSM = it.JSM
		out.Messages = []messages.Message{{Class: messages.Information, Code: "team_default_verified", Text: check.Note}}
	} else {
		out.Pending = true
		out.Messages = []messages.Message{{Class: messages.ManualTask, Code: "team_default_unconfirmed", Text: check.Note + " Resume to check again. No dependent deletion can proceed yet."}}
	}
	return out, nil
}

// Require both an individual 404 and a successful collection read. A
// missing endpoint or an access failure alone is not proof of deletion.
func (a approval) absent(ctx context.Context, c *ops.Client, kind string) bool {
	var obj struct{ ID string }
	path := a.path(kind)
	if err := c.Get(ctx, path, nil, &obj); !errors.Is(err, httperr.ErrNotFound) {
		return false
	}
	end := strings.LastIndexByte(path, '/')
	base, id := path[:end], path[end+1:]
	list, err := ops.List[struct{ ID string }](ctx, c, ops.ListRequest{Path: base})
	if err != nil {
		return false
	}
	replacement := false
	for _, e := range list {
		if !segment(e.ID) || e.ID == id {
			return false
		}
		if e.ID == a.Target.ID {
			replacement = true
		}
	}
	return kind == scheduleKind || replacement
}

func (s Step) Lookup(ctx context.Context, it review.Item, _ run.Results, _ *discover.Snapshot) (run.Lookup, error) {
	a, err := s.decode(it)
	if err != nil {
		return run.Lookup{}, err
	}
	return s.lookup(ctx, a, *it.JSM), nil
}

func (s Step) lookup(ctx context.Context, a approval, ref review.Ref) run.Lookup {
	if ref.Type == route {
		target, err := s.Teams.DefaultTarget(ctx, a.Defaults)
		switch {
		case err != nil:
			return run.Lookup{Outcome: run.LookupUnconfirmed, Note: "Could not verify the default routing rule. Check its target in JSM."}
		case target == a.Defaults.Escalation:
			return run.Lookup{Outcome: run.LookupNotApplied, Note: "The rule still points at the generated escalation."}
		case target != a.Target.ID:
			return run.Lookup{Outcome: run.LookupMismatch, Note: "The default rule points at another destination. Keep the generated objects."}
		default:
			return run.Lookup{Outcome: run.LookupFound, JSM: &ref, Note: "Verified the default rule now points at the approved escalation " + review.Quote(a.Target.ID) + "."}
		}
	}
	if !a.absent(ctx, s.Teams.Ops, ref.Type) {
		return run.Lookup{Outcome: run.LookupUnconfirmed, Note: "Could not confirm removal of the generated " + ref.Type + ". Review it in JSM before any further cleanup."}
	}
	return run.Lookup{Outcome: run.LookupFound, JSM: &ref, Note: "Confirmed removal of the generated " + ref.Type + " " + review.Quote(ref.ID) + "."}
}
