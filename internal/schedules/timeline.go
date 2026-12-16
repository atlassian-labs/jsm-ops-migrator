package schedules

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

type period struct {
	Start time.Time
	End   time.Time
}

type entry struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	User  reference `json:"user"`
}

type rendered struct {
	Entries     []entry         `json:"rendered_schedule_entries"`
	Assignments []computedShift `json:"computed_shift_assignments"`
}

type interval struct {
	period
	who string // A single ID, or a sorted responder set in a target timeline.
}

type timeline []interval

func (t *timeline) add(p period, who string) {
	if who == "" || !p.Start.Before(p.End) {
		return
	}
	n := len(*t)
	if n > 0 && (*t)[n-1].who == who && (*t)[n-1].End.Equal(p.Start) {
		(*t)[n-1].End = p.End
		return
	}
	*t = append(*t, interval{p, who})
}

func (r rendered) timeline(window period) (timeline, error) {
	if r.Entries == nil {
		return nil, fmt.Errorf("rendered entries were not returned")
	}
	entries := slices.Clone(r.Entries)
	slices.SortFunc(entries, func(a, b entry) int { return a.Start.Compare(b.Start) })
	var t timeline
	for _, e := range entries {
		if e.Start.IsZero() || !e.Start.Before(e.End) || !validID(e.User.ID) {
			return nil, fmt.Errorf("invalid rendered interval or responder")
		}
		if !e.End.After(window.Start) || !e.Start.Before(window.End) {
			continue
		}
		if e.Start.Before(window.Start) {
			e.Start = window.Start
		}
		if e.End.After(window.End) {
			e.End = window.End
		}
		if len(t) > 0 && t[len(t)-1].End.After(e.Start) {
			return nil, fmt.Errorf("rendered intervals overlap within one layer")
		}
		t.add(period{e.Start, e.End}, e.User.ID)
	}
	return t, nil
}

func (t timeline) at(at time.Time) string {
	i := sort.Search(len(t), func(i int) bool { return t[i].End.After(at) })
	if i < len(t) && !at.Before(t[i].Start) {
		return t[i].who
	}
	return ""
}

func boundaries(window period, lanes []timeline) []time.Time {
	points := []time.Time{window.Start, window.End}
	for _, lane := range lanes {
		for _, x := range lane {
			points = append(points, x.Start, x.End)
		}
	}
	return ordered(points)
}

func ordered(points []time.Time) []time.Time {
	slices.SortFunc(points, time.Time.Compare)
	return slices.CompactFunc(points, time.Time.Equal)
}

// PagerDuty chooses the first active lane. JSM includes every active rotation.
func combine(window period, lanes []timeline, union bool) timeline {
	points := boundaries(window, lanes)
	var result timeline
	var users []string
	for i, at := range points[:len(points)-1] {
		users = users[:0]
		for _, lane := range lanes {
			if who := lane.at(at); who != "" {
				users = append(users, who)
				if !union {
					break
				}
			}
		}
		slices.Sort(users)
		result.add(period{at, points[i+1]}, strings.Join(slices.Compact(users), ", "))
	}
	return result
}

// Compare half-open intervals at every edge from either timeline, including
// gaps. Sampling only the target grid would miss short source assignments.
func difference(label string, window period, want, got timeline) string {
	points := boundaries(window, []timeline{want, got})
	for i, at := range points[:len(points)-1] {
		a, b := want.at(at), got.at(at)
		if a != b {
			if a == "" {
				a = "nobody"
			}
			if b == "" {
				b = "nobody"
			}
			return fmt.Sprintf("%s differs from %s to %s: expected %s, got %s.", label, stamp(at), stamp(points[i+1]), a, b)
		}
	}
	return ""
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
