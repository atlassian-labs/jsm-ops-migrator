package schedules

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

// The plan carries only source identities. Apply resolves them from the
// approved user verifications and the team's Operations result.
type destination struct {
	Window   period
	Model    string
	Source   string
	Name     string
	Zone     string
	OwnerKey string `json:",omitempty"`
}

type assignment struct {
	Start       time.Time
	End         time.Time
	User        string `json:",omitempty"`
	RotationKey string `json:",omitempty"`
}

type proposal struct {
	destination
	Rotation *rotation   `json:",omitempty"`
	Override *assignment `json:",omitempty"`
}

const (
	staged       = "staged_schedule" // A disabled schedule is not a verified policy target.
	rotationKind = "schedule_rotation"
	overrideKind = "schedule_override"
)

func ParseOwners(raw string) (map[string]string, error) {
	owners := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return owners, nil
	}
	for _, pair := range strings.Split(raw, ",") {
		id, team, _ := strings.Cut(pair, "=")
		id, team = strings.TrimSpace(id), strings.TrimSpace(team)
		if !validID(id) || !validID(team) || owners[id] != "" {
			return nil, fmt.Errorf("schedule-owners requires one SCHEDULE=TEAM pair per schedule, using PagerDuty IDs")
		}
		owners[id] = team
	}
	return owners, nil
}

func (s Step) owner(id string, i inventory, earlier map[string]review.Item) (string, string) {
	owner := s.Owners[id]
	switch {
	case i.Owners == nil:
		return "", "Refresh the PagerDuty read to establish ownership."
	case len(i.Owners) == 0:
		if owner == "" {
			switch s.JSMPlan {
			case "standard", "premium", "enterprise":
				return "", ""
			default:
				return "", "A teamless schedule needs an owner on Free or an unknown plan. Choose --schedule-owners " + id + "=TEAM."
			}
		}
	case len(i.Owners) == 1 && owner == "":
		owner = i.Owners[0].ID
	case !slices.Contains(i.Owners, reference{owner}):
		return "", "Choose one of the listed PagerDuty teams with --schedule-owners " + id + "=TEAM."
	}
	key := "teams/" + owner
	if earlier[key+"/operations"].Action == review.Create {
		return key + "/operations", ""
	}
	if earlier[key].Action != review.Map {
		return "", "The owner needs an Operations-enabled team. Review " + key + " and plan again."
	}
	return key, ""
}

func scheduleKey(id string) string { return "schedules/" + id }
func userKey(id string) string     { return "users/" + id }

func (s Step) stage(plan *run.Planned, in run.PlanInput, sources, targets map[string]inventory) error {
	names := map[string]int{}
	byName := map[string][]string{}
	for _, id := range slices.Sorted(maps.Keys(targets)) {
		name := fold(targets[id].Name)
		byName[name] = append(byName[name], id)
	}
	for _, i := range sources {
		names[fold(i.Name)]++
	}
	for _, id := range slices.Sorted(maps.Keys(s.Owners)) {
		if sources[id].Model != "v2" {
			plan.Messages = append(plan.Messages, messages.Message{Class: messages.Blocker, Code: "invalid_schedule_owner", Text: "The schedule-owners setting names a schedule outside the layer-based inventory. Check the PagerDuty schedule IDs."})
			break
		}
	}
	items := plan.Items
	plan.Items = nil
	for _, it := range items {
		if it.PagerDuty == nil || sources[it.PagerDuty.ID].Model != "v2" {
			plan.Items = append(plan.Items, it)
			continue
		}
		id := it.PagerDuty.ID
		i := sources[id]
		name := fold(i.Name)
		group, reason, err := s.group(it, i, in, targets, names[name] > 1, byName[name])
		if err != nil {
			return err
		}
		if reason != "" {
			it.Summary = "Cannot stage " + i.Name + " disabled in JSM."
			it.Action = review.Manual
			if len(i.Policies) > 0 {
				reason += " Dependent policies cannot use this schedule."
			}
			plan.Messages = append(plan.Messages, messages.Message{Class: messages.ManualTask, Item: it.Key, Code: "schedule_not_staged", Text: reason})
			group = []review.Item{it}
		}
		plan.Items = append(plan.Items, group...)
	}
	return nil
}

func fold(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

func (s Step) group(it review.Item, i inventory, in run.PlanInput, targets map[string]inventory, duplicate bool, sameName []string) ([]review.Item, string, error) {
	id := it.PagerDuty.ID
	p := i.Preview
	if i.Partial || p == nil || p.Problem != "" || p.Window.End.IsZero() {
		return nil, "Coverage is unverified. Review the schedule preview and refresh discovery.", nil
	}
	if fold(i.Name) == "" || duplicate {
		return nil, "Choose a distinct nonempty schedule name in PagerDuty and plan again.", nil
	}
	parent, linked := in.Mappings.Find(*it.PagerDuty, staged)
	for _, key := range sameName {
		if key != parent.ID {
			return nil, "The name is already in use by JSM schedule " + key + ". Resolve the collision and refresh the plan.", nil
		}
	}
	if linked {
		t, ok := targets[parent.ID]
		if !ok || t.Partial || t.Name != i.Name || t.Enabled == nil || *t.Enabled || !sameZone(t.Zone, i.Zone, p.Window) {
			return nil, "The recorded schedule is missing, enabled or changed. Check it in JSM and refresh the JSM read.", nil
		}
	}
	owner, problem := s.owner(id, i, in.Earlier)
	if problem != "" {
		return nil, problem, nil
	}
	d := destination{Window: p.Window, Model: i.Model, Source: id, Name: i.Name, Zone: i.Zone, OwnerKey: owner}
	if owner != "" {
		it.DependsOn = append(it.DependsOn, owner)
		it.Details = append(it.Details, "Owner from "+owner+". Leave team defaults in place.")
	} else {
		it.Details = append(it.Details, "Create a global schedule.")
	}
	users := slices.Clone(p.LayerUsers)
	for _, r := range p.Rotations {
		users = append(users, r.Participants...)
	}
	slices.Sort(users)
	for _, u := range slices.Compact(users) {
		if !verified(in.Earlier, u) {
			return nil, "Layer participant " + u + " needs a reviewable Operations account. Check user provisioning and plan again.", nil
		}
		it.DependsOn = append(it.DependsOn, userKey(u))
	}
	it.Action = review.Create
	it.Summary = "Create disabled JSM schedule " + i.Name
	if linked {
		it.Action, it.JSM = review.Verify, &parent
		it.Summary = "Check the previously staged disabled schedule " + i.Name
	}
	it.Details = append(it.Details, "Stage only with approved, Operations-ready participants. Keep disabled until timeline verification and cutover.")
	payload, err := json.Marshal(proposal{destination: d})
	if err != nil {
		return nil, "", err
	}
	it.Payload = payload
	return d.children(in, it, p, targets[parent.ID].Rotations)
}

// Each generated rotation and resolved interval gets a separate receipt.
// Write scoped exclusions first because newer overrides take precedence.
func (d destination) children(in run.PlanInput, it review.Item, p *preview, existing []reference) ([]review.Item, string, error) {
	group := []review.Item{it}
	deps := []string{it.Key}
	var suppressions []assignment
	remaining := map[string]bool{}
	for _, r := range existing {
		remaining[r.ID] = true
	}
	var checked []string
	for j, r := range p.Rotations {
		child := proposal{destination: d, Rotation: &r}
		key := fmt.Sprintf("%s/rotation/%d", it.Key, j+1)
		dep := []string{it.Key}
		for _, u := range r.Participants {
			dep = append(dep, userKey(u))
		}
		slices.Sort(dep)
		rot, err := child.item(in, key, rotationKind, r.Name, slices.Compact(dep))
		if err != nil {
			return nil, "", err
		}
		if rot.JSM != nil {
			if !remaining[rot.JSM.ID] {
				return nil, "Recorded rotation IDs changed. Check the disabled schedule and refresh JSM.", nil
			}
			delete(remaining, rot.JSM.ID)
			checked = append(checked, key)
		}
		group = append(group, rot)
		deps = append(deps, key)
		if r.SuppressUntil != nil {
			suppressions = append(suppressions, assignment{End: *r.SuppressUntil, RotationKey: key})
		}
	}
	if len(remaining) != 0 {
		return nil, "The destination contains unrecognized rotations. Review the disabled schedule in JSM.", nil
	}
	// A partial run may have created only some rotations. Compare all
	// earlier successes with this proposal before adding anything else.
	for j := 1; j < len(group); j++ {
		if group[j].Action == review.Create {
			group[j].DependsOn = append(group[j].DependsOn, checked...)
		}
	}
	var masks []string
	for _, o := range suppressions {
		key := o.RotationKey + "/suppress"
		mask, err := (proposal{destination: d, Override: &o}).item(in, key, overrideKind, "no one on "+o.RotationKey+" until "+stamp(o.End), slices.Clone(deps))
		if err != nil {
			return nil, "", err
		}
		masks = append(masks, key)
		group = append(group, mask)
	}
	deps = append(deps, masks...)
	for _, e := range p.Overrides {
		u := e.User.ID
		key := it.Key + "/override/" + stamp(e.End)
		if !verified(in.Earlier, u) {
			group = append(group, review.Item{Key: key, Action: review.Manual, Summary: "Override for " + u + " from " + stamp(e.Start) + " to " + stamp(e.End) + " needs an Operations-ready user. Review before cutover."})
			continue
		}
		o := assignment{User: u, Start: e.Start, End: e.End}
		title := "whole-schedule override for " + u + " from " + stamp(e.Start) + " to " + stamp(e.End)
		item, err := (proposal{destination: d, Override: &o}).item(in, key, overrideKind, title, append(slices.Clone(deps), userKey(u)))
		if err != nil {
			return nil, "", err
		}
		group = append(group, item)
	}
	return group, "", nil
}

func verified(items map[string]review.Item, user string) bool {
	it := items[userKey(user)]
	return it.Action == review.Verify && it.ApprovalFor == user && user != ""
}

func (p proposal) item(in run.PlanInput, key, kind, title string, deps []string) (review.Item, error) {
	if p.OwnerKey != "" {
		deps = append(deps, p.OwnerKey)
	}
	it := review.Item{Key: key, Action: review.Create, Summary: "Create " + title, DependsOn: deps, PagerDuty: &review.Ref{Type: kind, ID: strings.TrimPrefix(key, "schedules/")}}
	if prior, ok := in.Mappings.Find(*it.PagerDuty, kind); ok {
		it.Action, it.JSM, it.Summary = review.Verify, &prior, "Check previously staged "+title
	}
	var err error
	it.Payload, err = json.Marshal(p)
	return it, err
}
