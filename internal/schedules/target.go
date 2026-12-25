package schedules

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

type scheduleBody struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Zone        string `json:"timezone"`
	Team        string `json:"teamId,omitempty"`
	Enabled     *bool  `json:"enabled"`
}

type responder struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
}

type rotationBody struct {
	ID           string           `json:"id,omitempty"`
	Name         string           `json:"name"`
	Type         string           `json:"type"`
	Length       int              `json:"length"`
	Start        time.Time        `json:"startDate"`
	End          *time.Time       `json:"endDate,omitempty"`
	Participants []responder      `json:"participants"`
	Restriction  *timeRestriction `json:"timeRestriction,omitempty"`
}

type timeRestriction struct {
	Type   string        `json:"type"`
	Daily  *clockWindow  `json:"restriction,omitempty"`
	Weekly []clockWindow `json:"restrictions,omitempty"`
}

type clockWindow struct {
	StartDay  string `json:"startDay,omitempty"`
	StartHour int    `json:"startHour"`
	StartMin  int    `json:"startMin"`
	EndDay    string `json:"endDay,omitempty"`
	EndHour   int    `json:"endHour"`
	EndMin    int    `json:"endMin"`
}

type overrideBody struct {
	Alias       string    `json:"alias,omitempty"`
	Responder   responder `json:"responder"`
	Start       time.Time `json:"startDate"`
	End         time.Time `json:"endDate"`
	RotationIDs []string  `json:"rotationIds"`
}

const stagedDescription = "Staged by jsm-ops-migrator from PagerDuty schedule "

func (d destination) body(deps run.Results) scheduleBody {
	b := scheduleBody{Name: d.Name, Zone: d.Zone, Enabled: new(bool), Description: stagedDescription + d.Source}
	if d.OwnerKey != "" {
		b.Team = deps[d.OwnerKey].JSM.ID
	}
	return b
}

func (b scheduleBody) matches(want scheduleBody, window period) bool {
	return b.matchesState(want, window, false)
}

func (b scheduleBody) matchesState(want scheduleBody, window period, enabled bool) bool {
	return validID(b.ID) && b.Name == want.Name && b.Description == want.Description && sameZone(b.Zone, want.Zone, window) && b.Team == want.Team && b.Enabled != nil && *b.Enabled == enabled
}

func (rs restrictions) body() *timeRestriction {
	if len(rs.Windows) == 0 {
		return nil
	}
	day := func(n int) string { return strings.ToLower(((time.Monday + time.Weekday(n/slotsPerDay)) % 7).String()) }
	result := &timeRestriction{Type: "weekday-and-time-of-day"}
	for _, w := range rs.Windows {
		v := clockWindow{StartHour: w.From % slotsPerDay / 2, StartMin: w.From % 2 * 30, EndHour: w.To % slotsPerDay / 2, EndMin: w.To % 2 * 30}
		if rs.Daily {
			return &timeRestriction{Type: "time-of-day", Daily: &v}
		}
		v.StartDay, v.EndDay = day(w.From), day(w.To)
		result.Weekly = append(result.Weekly, v)
	}
	return result
}

func (r rotation) body(deps run.Results) rotationBody {
	b := rotationBody{Name: r.Name, Type: r.Type, Length: r.Length, Start: r.StartDate, End: r.EndDate, Restriction: r.Restrictions.body()}
	for _, u := range r.Participants {
		if u == noOne {
			b.Participants = append(b.Participants, responder{Type: "noone"})
		} else {
			b.Participants = append(b.Participants, responder{"user", deps[userKey(u)].JSM.ID})
		}
	}
	return b
}

func (r *timeRestriction) matches(want *timeRestriction) bool {
	if r == nil || want == nil || want.Type != "weekday-and-time-of-day" || len(want.Weekly) == 0 {
		return reflect.DeepEqual(r, want)
	}
	if r.Type != want.Type || !reflect.DeepEqual(r.Daily, want.Daily) || len(r.Weekly) != len(want.Weekly) {
		return false
	}
	// JSM can reorder weekday windows on readback. Count complete windows so
	// a duplicate cannot stand in for a missing weekday or a different handoff.
	remaining := make(map[clockWindow]int, len(want.Weekly))
	for _, window := range want.Weekly {
		remaining[window]++
	}
	for _, window := range r.Weekly {
		if remaining[window] == 0 {
			return false
		}
		remaining[window]--
	}
	return true
}

func (b rotationBody) matches(want rotationBody) bool {
	sameEnd := b.End == nil && want.End == nil || b.End != nil && want.End != nil && b.End.Equal(*want.End)
	return validID(b.ID) && b.Name == want.Name && b.Type == want.Type && b.Length == want.Length &&
		b.Start.Equal(want.Start) && sameEnd && slices.Equal(b.Participants, want.Participants) && b.Restriction.matches(want.Restriction)
}

func (o assignment) body(deps run.Results, now time.Time) overrideBody {
	b := overrideBody{Start: o.Start, End: o.End}
	if b.Start.Before(now) {
		b.Start = now
	}
	if o.RotationKey != "" {
		b.RotationIDs = []string{deps[o.RotationKey].JSM.ID}
	}
	if o.User == "" || o.User == noOne {
		b.Responder.Type = "noone"
	} else {
		b.Responder = responder{"user", deps[userKey(o.User)].JSM.ID}
	}
	return b
}

// An in-progress interval was clamped by the first attempt. Its original
// start cannot identify the write. A future interval still has both edges.
func (b overrideBody) matches(want overrideBody, now time.Time) bool {
	return validID(b.Alias) && b.Start.Before(b.End) && b.Responder == want.Responder && b.End.Equal(want.End) &&
		slices.Equal(b.RotationIDs, want.RotationIDs) && (b.Start.Equal(want.Start) ||
		!want.Start.After(now) && !b.Start.After(now) && !b.Start.IsZero())
}

func (p proposal) ready(it review.Item, deps run.Results, now time.Time) string {
	for _, key := range it.DependsOn {
		// Once the exclusion ends it cannot mask a later assignment, even
		// if the earlier attempt failed. Live exclusions still need receipts.
		if p.Override != nil && strings.HasSuffix(key, "/suppress") {
			if end, ok := p.Override.MaskEnds[key]; ok && !end.IsZero() && !end.After(now) {
				continue
			}
		}
		d := deps[key]
		if d.State != review.Done || d.JSM == nil || d.JSM.ID == "" {
			return fmt.Sprintf("Cannot stage this item because %s is unavailable. Check the user approvals, Operations access and schedule results.", key)
		}
		kind := rotationKind
		switch {
		case strings.HasPrefix(key, "users/"):
			kind = "user"
		case key == p.OwnerKey:
			kind = "team"
		case key == scheduleKey(p.Source):
			kind = staged
		case key == scheduleKey(p.Source)+"/enable":
			parent := deps[scheduleKey(p.Source)].JSM
			if !p.Active || p.Override == nil || parent == nil || *parent != *d.JSM {
				return "The enable receipt does not match the reviewed schedule. Keep routing on PagerDuty."
			}
			kind = staged
		case strings.HasSuffix(key, "/suppress"):
			// A source ID can itself be "suppress". Only a mask has its
			// parent rotation in the same dependency set.
			if _, found := deps[strings.TrimSuffix(key, "/suppress")]; found {
				kind = overrideKind
			}
		}
		if d.JSM.Type != kind || kind != "user" && !validID(d.JSM.ID) {
			return "Unexpected result for " + key + ". Check the recorded mapping."
		}
	}
	return ""
}
