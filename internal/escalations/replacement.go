package escalations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/schedules"
)

// Replacement binds a migrated policy to its actual recipients. Keep a
// fingerprint of the original request instead of copying its free text.
type Replacement struct {
	Team, ID, Fingerprint string
	Users                 map[string]string
	Schedules             map[string]string
}

func signature(req createRequest) (string, error) {
	req.Description = strings.TrimSpace(req.Description)
	if req.Repeat != nil && *req.Repeat == (repeatRequest{}) {
		req.Repeat = nil
	}
	b, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func (p payload) replacement(team string, body createRequest, deps run.Results) (Replacement, error) {
	if team == "" {
		return Replacement{}, nil
	}
	digest, err := signature(body)
	if err != nil {
		return Replacement{}, err
	}
	r := Replacement{Team: team, Fingerprint: digest, Users: map[string]string{}, Schedules: map[string]string{}}
	for _, rule := range p.Rules {
		if rule.User != "" {
			r.Users[rule.User] = deps[userKey(rule.User)].JSM.ID
		} else {
			r.Schedules[rule.Schedule] = p.Schedules[rule.Schedule].ID
		}
	}
	return r, nil
}

// ActiveTargets adds schedule rechecks only for an explicitly requested
// review. Normal plans continue to omit checks for linked policies.
func activeTargets(in run.PlanInput, policy string, ids map[string]bool) error {
	if in.ChooseDefault == nil {
		return nil
	}
	a := in.Mappings.LatestAttempt(itemKey(policy))
	if a.State != review.Done || len(a.Receipt) == 0 {
		return nil
	}
	var r Replacement
	if err := json.Unmarshal(a.Receipt, &r); err != nil {
		return err
	}
	for id := range r.Schedules {
		ids[id] = true
	}
	return nil
}

// Checks returns the exact dependency keys the route and both deletions
// must recheck. An activation proposed in this plan is too early.
func (r Replacement) Checks(in run.PlanInput, generated string) (map[string]schedules.Recipient, []string, bool) {
	if len(r.Users)+len(r.Schedules) == 0 || r.Fingerprint == "" {
		return nil, nil, false
	}
	var keys []string
	targets := map[string]schedules.Recipient{}
	for id, account := range r.Users {
		k := userKey(id)
		if !segment(id) || account == "" || in.Earlier[k].Action != review.Verify {
			return nil, nil, false
		}
		keys = append(keys, k)
	}
	for id, dest := range r.Schedules {
		active, _ := schedules.ActivationStatus(in.Mappings, id)
		rec, ok := schedules.PlannedRecipient(id, in.Earlier)
		if !active || !ok || rec.ID != dest || dest == generated || !rec.HasCoverageAfter(time.Now()) {
			return nil, nil, false
		}
		targets[id] = rec
		keys = append(keys, schedules.RecipientKey(id))
	}
	slices.Sort(keys)
	return targets, keys, true
}

// Verify compares the current escalation with what this workspace created.
// A disabled or modified policy and a moved or inactive recipient all fail closed.
func (r Replacement) Verify(ctx context.Context, c *ops.Client, recipients map[string]schedules.Recipient, deps run.Results) error {
	if !segment(r.Team) || !segment(r.ID) || len(r.Users)+len(r.Schedules) == 0 || len(recipients) != len(r.Schedules) {
		return errors.New("incomplete replacement evidence")
	}
	for _, id := range slices.Sorted(maps.Keys(r.Users)) {
		account := r.Users[id]
		result := deps[userKey(id)]
		if account == "" || result.State != review.Done || result.JSM == nil || *result.JSM != (review.Ref{Type: userKind, ID: account}) {
			return errors.New("a replacement user was not verified")
		}
		// A paused run can outlive a user's Operations access.
		if ok, err := c.UserReady(ctx, account); err != nil || !ok {
			return errors.New("a replacement user is no longer verified in Operations")
		}
	}
	for _, id := range slices.Sorted(maps.Keys(r.Schedules)) {
		rec := recipients[id]
		if rec.ID != r.Schedules[id] || !rec.Verified(id, deps) || !deps[schedules.RecipientKey(id)].LastCoverageEnd.After(time.Now()) {
			return errors.New("a replacement schedule has no verified coverage")
		}
		ok, err := rec.Check(ctx, c, id)
		if err != nil || !ok {
			return errors.New("a replacement schedule is no longer verified active")
		}
	}
	var current struct {
		ID string `json:"id"`
		createRequest
	}
	if err := c.Get(ctx, escalationsPath(r.Team)+"/"+r.ID, nil, &current); err != nil || current.ID != r.ID || !current.Enabled || len(current.Rules) == 0 {
		return errors.New("could not verify the enabled replacement in the same team")
	}
	got, err := signature(current.createRequest)
	if err != nil || got != r.Fingerprint {
		return errors.New("the replacement escalation changed since migration")
	}
	return nil
}
