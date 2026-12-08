// Package contacts plans and creates contacts for previously verified user mappings.
package contacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
)

type identity struct{ source, target string }

type Step struct {
	pd           *pd.Client
	ops          *ops.Client
	store        *store.Store
	initialRules map[identity]string
	tier         string
	users        []identity
	rulesOnly    bool
	activate     bool
}

func New(ctx context.Context, st *store.Store, source *pd.Client, target *ops.Client, tier string, rulesOnly, activate bool) (*Step, error) {
	// The users step records this mapping only after named approval and Operations readiness.
	rows, err := st.DB().QueryContext(ctx, `
		SELECT pagerduty_id, jsm_id FROM mappings
		WHERE pagerduty_type = 'user' AND jsm_type = 'user' AND item_key = 'users/' || pagerduty_id
		ORDER BY pagerduty_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	s := &Step{pd: source, ops: target, store: st, tier: tier, rulesOnly: rulesOnly, activate: activate}
	for rows.Next() {
		var u identity
		if err := rows.Scan(&u.source, &u.target); err != nil {
			return nil, err
		}
		s.users = append(s.users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(s.users) == 0 {
		return nil, errors.New("no verified user mappings in this workspace; approve and apply the user plan, then resume any pending users before planning contacts")
	}
	return s, nil
}

func (*Step) Name() string { return "contacts" }

// JSM can add a New Alert step as a side effect of creating a contact. Use
// the snapshot reviewed before the first write for this user, including on
// resume. A read-only preview or a reused mapping does not start a migration.
func (s *Step) loadInitialRules(ctx context.Context, u identity) error {
	if s.initialRules[u] != "" {
		return nil
	}
	if !safeSegment(u.source) {
		return errors.New("invalid source user in contact history")
	}
	rows, err := s.store.DB().QueryContext(ctx, `
		SELECT p.jsm_read FROM journal j JOIN runs r ON r.id = j.run_id
		JOIN plan_versions p ON p.version = r.plan_version
		WHERE j.item_key GLOB ? AND j.attempt > 0 AND j.state IN ('done', 'sending', 'unknown')
		GROUP BY p.jsm_read ORDER BY min(p.version)`, "contacts/"+u.source+"/*")
	if err != nil {
		return err
	}
	var reads []int64
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		reads = append(reads, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range reads {
		snapshot, err := discover.Open(ctx, s.store, id)
		if err != nil {
			return err
		}
		var rec inventory
		ok, err := snapshot.Get(ctx, s.Name(), "inventory", u.source, &rec)
		if err != nil {
			return err
		}
		if !ok || rec.Target == nil || rec.Target.RuleState == "" {
			return errors.New("the original JSM notification settings are missing from the reviewed snapshot")
		}
		if rec.Account == u.target {
			if s.initialRules == nil {
				s.initialRules = make(map[identity]string)
			}
			s.initialRules[u] = rec.Target.RuleState
			break
		}
	}
	return nil
}

// The contact IDs and fingerprints used to reconcile writes are compatible with v5.
// Keep v5 so pending plans remain applicable. Older reads omit deliveryStep.Method;
// review can still label known contacts by ID and use a generic label for the rest.
// Planning from a v5 read without rule states requires a JSM refresh for recorded guards.
func (*Step) ReadVersion() int { return 5 }

type inventory struct {
	Account string
	Source  *sourceInventory `json:",omitempty"`
	Target  *targetInventory `json:",omitempty"`
	Problem string           `json:",omitempty"`
}

func (s *Step) Read(ctx context.Context, side review.Side, w *discover.Writer) error {
	failed := 0
	for _, u := range s.users {
		rec := inventory{Account: u.target}
		var err error
		if side == review.PagerDuty {
			rec.Source, err = s.readSource(ctx, u)
		} else {
			rec.Target, err = s.readTarget(ctx, u)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A remote error body can contain a contact destination. Only local operation
			// names and typed error classes are suitable for an operator-facing snapshot.
			rec.Problem = err.Error()
			failed++
		}
		if err := w.Put("inventory", u.source, rec); err != nil {
			return err
		}
	}
	var readErr error
	if side == review.PagerDuty {
		readErr = s.readServices(ctx, w)
	}
	if failed > 0 {
		readErr = errors.Join(readErr, fmt.Errorf("could not inspect %d mapped users; see each user's preview", failed))
	}
	return readErr
}

func (s *Step) planFlag() string {
	if s.activate {
		return "--activate-notification-rules"
	}
	if s.rulesOnly {
		return "--notification-rules"
	}
	return "--contacts"
}

func (s *Step) Plan(ctx context.Context, in run.PlanInput) (run.Planned, error) {
	var result run.Planned
	var coverageNote string
	if ok, err := in.PagerDuty.Get(ctx, s.Name(), "coverage", "services", &coverageNote); err != nil {
		return result, err
	} else if ok {
		result.Messages = append(result.Messages, messages.Message{Class: messages.Information, Code: "service_urgency_coverage", Text: coverageNote})
	}
	services, err := in.PagerDuty.List(ctx, s.Name(), "service")
	if err != nil {
		return result, err
	}
	for _, svc := range services {
		var summary string
		if err := json.Unmarshal(svc.Payload, &summary); err != nil {
			return result, err
		}
		result.Items = append(result.Items, review.Item{Key: "contacts/services/" + svc.ID, Action: review.Manual, Summary: summary})
	}
	// A receipt identifies our rule even if its display name or source changes.
	owned := map[string]map[string]string{}
	for link := range in.Mappings.All() {
		if link.PagerDuty.Type != notificationRuleType || link.JSM.Type != notificationRuleType {
			continue
		}
		user, slug, ok := strings.Cut(link.PagerDuty.ID, "/")
		if !ok || link.Item != ruleKey(user, slug) || strings.HasPrefix(slug, "retire-") || slug == "restore-new-alert" {
			continue
		}
		if owned[user] == nil {
			owned[user] = map[string]string{}
		}
		owned[user][link.JSM.ID] = slug
	}
	for _, u := range s.users {
		var src, dst inventory
		sourceOK, err := in.PagerDuty.Get(ctx, s.Name(), "inventory", u.source, &src)
		if err != nil {
			return run.Planned{}, err
		}
		targetOK, err := in.JSM.Get(ctx, s.Name(), "inventory", u.source, &dst)
		if err != nil {
			return run.Planned{}, err
		}
		key := "contacts/" + u.source
		mappingMatches := sourceOK && targetOK && src.Account == u.target && dst.Account == u.target
		if !mappingMatches {
			result.Messages = append(result.Messages, messages.Message{
				Class: messages.Blocker, Code: "refresh_contacts", Item: key,
				Text: "This mapping differs from the saved reads. Run plan " + s.planFlag() + " again with both sides.",
			})
		}
		summary := strings.TrimSpace(src.Problem + " " + dst.Problem)
		if summary == "" {
			summary = "Review contact and rule proposals for this verified user."
		}
		item := review.Item{Key: key, Action: review.Manual, Summary: summary}
		if strings.TrimSpace(u.target) != "" {
			item.JSM = &review.Ref{Type: "user", ID: u.target}
		}
		result.Items = append(result.Items, item)
		if src.Source != nil && dst.Target != nil && mappingMatches {
			if err := s.loadInitialRules(ctx, u); err != nil {
				return result, err
			}
			// A user may have disabled New Alert independently. Only a
			// recorded update of this exact rule permits continuing cutover.
			prior, ok := in.Mappings.Find(review.Ref{Type: "user", ID: u.source}, defaultRuleType)
			if ok {
				if dst.Target.AlertRuleEnabled == nil {
					result.Messages = append(result.Messages, messages.Message{Class: messages.Blocker, Code: "refresh_contact_rules", Item: key,
						Text: "Refresh this user’s recorded New Alert rule with plan " + s.planFlag() + " --only jsm."})
					continue
				}
				dst.Target.recognizeGuard(prior.ID)
			}
			if s.rulesOnly || s.activate {
				rows, err := s.planRules(u, *src.Source, *dst.Target, in.Mappings.Find, owned[u.source])
				if err != nil {
					return result, err
				}
				result.Items = append(result.Items, rows...)
				if s.activate && slices.ContainsFunc(rows, func(row review.Item) bool { return row.Action == review.Update }) {
					text := "Confirm this user's phones are verified in JSM. Review the High urgency priority condition and whether central notification settings override these personal rules before activating delivery."
					if s.tier == "free" {
						text = "Confirm the reviewed Free handoff changes. Every listed contact receives every selected reminder. Verify phone contacts before enabling delivery."
					}
					result.Messages = append(result.Messages, messages.Message{Class: messages.Warning, Item: key, Code: "notification_delivery_change", Text: text})
				}
				continue
			}
			planned, err := s.planUser(u, *src.Source, *dst.Target)
			if err != nil {
				return run.Planned{}, err
			}
			result.Items = append(result.Items, planned.Items...)
			result.Messages = append(result.Messages, planned.Messages...)
		}
	}
	return result, nil
}

// A source ID must fit a single path segment and a review key.
var segmentPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func safeSegment(id string) bool { return segmentPattern.MatchString(id) }

// readList handles the unpaged per-user PagerDuty lists. A missing array
// does not establish that the user has no contacts or rules.
func readList[T any](ctx context.Context, c *pd.Client, path string, query url.Values, key string) ([]T, error) {
	var envelope map[string]json.RawMessage
	if err := c.Get(ctx, path, query, &envelope); err != nil {
		if errors.Is(err, httperr.ErrNotInPlan) {
			return nil, fmt.Errorf("%s: %w", key, httperr.ErrNotInPlan)
		}
		return nil, safeReadError(key, err)
	}
	var values []T
	if err := json.Unmarshal(envelope[key], &values); err != nil || values == nil {
		return nil, fmt.Errorf("%s response is incomplete", key)
	}
	return values, nil
}
