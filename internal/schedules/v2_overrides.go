package schedules

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
)

// The render includes the next handoff for rounding. A same-user override
// starting at the exclusive end can be merged into the preceding assignment,
// even though the override list correctly omits it.
func (r rendered) trimOverrideLookahead(end time.Time) {
	for i, v := range r.Entries {
		if v.Start.Before(end) && v.End.After(end) {
			r.Entries[i].End = end
		}
	}
}

func (s Step) readV2Preview(ctx context.Context, path string, query url.Values, detail pdSchedule, window period, item *inventory, loc *time.Location) preview {
	records, err := s.readV2Overrides(ctx, path, query)
	if err != nil {
		return preview{Window: window, Problem: messages.Clean(err.Error())}
	}
	for {
		crossing := lastCrossingOverride(window, records)
		if crossing.End.IsZero() {
			detail.Overrides.trimOverrideLookahead(window.End)
			return detail.convert(window, records)
		}
		end := crossing.End
		if !withinVerificationLimit(window.Start, end, loc) {
			return preview{Window: window, Problem: fmt.Sprintf("The override for %s ending %s requires a JSM timeline page beyond the 730-day verification limit. Either shorten or end the override in PagerDuty and refresh discovery, or set up this schedule manually in JSM.", crossing.User.ID, stamp(end))}
		}

		// Read both endpoints again: an override starting after the original
		// horizon can take precedence, even if the original record continues.
		query.Set("until", stamp(ceilSecond(end)))
		extended := period{window.Start, end}
		full, err := s.scheduleDetail(ctx, path, renderQuery(query, end))
		if err != nil {
			return preview{Window: extended, Problem: "Re-reading PagerDuty through the override end: " + messages.Clean(err.Error())}
		}
		refreshed, err := full.inventory(detail.ID, layerAPI)
		if err != nil || refreshed.Zone != item.Zone {
			return preview{Window: extended, Problem: "The schedule identity, model, layers or time zone changed during the extended read. Refresh discovery."}
		}
		list, err := s.readV2Overrides(ctx, path, query)
		if err != nil {
			return preview{Window: extended, Problem: messages.Clean(err.Error())}
		}
		if !maps.Equal(overrideCounts(window, records), overrideCounts(window, list)) {
			return preview{Window: extended, Problem: "PagerDuty overrides changed during the extended read. Refresh discovery."}
		}
		full.Zone = refreshed.Zone
		*item = refreshed
		detail, window, records = full, extended, list
	}
}

func lastCrossingOverride(w period, records []entry) entry {
	var last entry
	for _, v := range records {
		if v.Start.Before(w.End) && v.End.After(w.End) && v.End.After(last.End) {
			last = v
		}
	}
	return last
}

// Compare the original window as a multiset; the list has no precedence
// order, and the longer query can legitimately include additional records.
func overrideCounts(w period, records []entry) map[entry]int {
	counts := make(map[entry]int)
	for _, v := range records {
		if _, ok := intersect(period{v.Start, v.End}, w); ok {
			v.Start, v.End = v.Start.UTC(), v.End.UTC()
			counts[v]++
		}
	}
	return counts
}

func (s Step) readV2Overrides(ctx context.Context, path string, windowQuery url.Values) ([]entry, error) {
	// The endpoint returns one bounded list. An editable filter would hide
	// ongoing overrides. Without it, PagerDuty can omit override IDs.
	query := url.Values{"since": windowQuery["since"], "until": windowQuery["until"], "overflow": {"true"}}
	var list struct {
		Overrides []entry
		More      bool
		Offset    int
		Total     *int
	}
	if err := s.PD.Get(ctx, path+"/overrides", query, &list); err != nil {
		return nil, fmt.Errorf("reading PagerDuty v2 overrides: %w", err)
	}
	if list.Overrides == nil || list.More || list.Offset != 0 || (list.Total != nil && *list.Total != len(list.Overrides)) {
		return nil, errors.New("PagerDuty returned an incomplete v2 override list")
	}
	for _, v := range list.Overrides {
		if v.Start.IsZero() || !v.Start.Before(v.End) || !validID(v.User.ID) {
			return nil, errors.New("invalid interval or responder in the v2 override list")
		}
	}
	return list.Overrides, nil
}

// The raw list proves coverage, but has no precedence order. Every listed
// instant needs a rendered winner, and that winner needs a supporting record.
// Several contiguous records for one user may support a single rendered entry.
func (r rendered) reconcileOverrides(w period, records []entry) (timeline, error) {
	resolved, err := r.timeline(w)
	if err != nil {
		return nil, err
	}
	covered := make([]period, 0, len(resolved))
	for _, v := range resolved {
		covered = append(covered, v.period)
	}
	covered = mergePeriods(covered)
	byUser := make(map[string][]period)
	for _, v := range records {
		full := period{v.Start, v.End}
		byUser[v.User.ID] = append(byUser[v.User.ID], full)
		span, ok := intersect(full, w)
		if !ok {
			continue
		}
		if !containsPeriod(covered, span) {
			return nil, fmt.Errorf("rendered overrides do not cover the listed override from %s to %s", stamp(span.Start), stamp(span.End))
		}
	}
	for who, spans := range byUser {
		byUser[who] = mergePeriods(spans)
	}
	for _, v := range r.Entries {
		full := period{v.Start, v.End}
		if _, ok := intersect(full, w); !ok {
			continue
		}
		if !containsPeriod(byUser[v.User.ID], full) {
			// Staging keeps overflow dates, so verify their support as well.
			return nil, fmt.Errorf("the v2 override list does not cover rendered responder %s from %s to %s", v.User.ID, stamp(v.Start), stamp(v.End))
		}
	}
	return resolved, nil
}

func mergePeriods(spans []period) []period {
	slices.SortFunc(spans, func(a, b period) int { return a.Start.Compare(b.Start) })
	merged := spans[:0]
	for _, v := range spans {
		n := len(merged)
		if n == 0 || v.Start.After(merged[n-1].End) {
			merged = append(merged, v)
		} else if v.End.After(merged[n-1].End) {
			merged[n-1].End = v.End
		}
	}
	return merged
}

func containsPeriod(spans []period, want period) bool {
	i := sort.Search(len(spans), func(i int) bool { return spans[i].End.After(want.Start) })
	return i < len(spans) && !spans[i].Start.After(want.Start) && !spans[i].End.Before(want.End)
}
