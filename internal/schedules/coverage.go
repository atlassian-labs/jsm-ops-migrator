package schedules

import (
	"fmt"
	"time"
)

const (
	slotsPerDay  = 48
	slotsPerWeek = 7 * slotsPerDay
	slot         = 30 * time.Minute
)

type week [slotsPerWeek]bool

type restriction struct {
	Type     string `json:"type"`
	Start    string `json:"start_time_of_day"`
	Day      int    `json:"start_day_of_week"`
	Duration int    `json:"duration_seconds"`
}

// UTC rotation dates and local restriction edges have different grids.
// The service rounds by minute, including minute 15 in the earlier bucket.
func roundSeconds(s int) int { return ((s + 14*60) / 1800) * 1800 }

func roundDate(t time.Time) time.Time {
	u := t.UTC()
	return u.Truncate(time.Hour).Add(time.Duration(roundSeconds(u.Minute()*60+u.Second())) * time.Second)
}

func coverage(rs []restriction) (week, []string, error) {
	var mask week
	var notes []string
	if rs == nil {
		return mask, nil, fmt.Errorf("restrictions were not returned")
	}
	if len(rs) == 0 {
		for i := range mask {
			mask[i] = true
		}
	}
	for _, r := range rs {
		at, err := time.Parse("15:04:05", r.Start)
		if err != nil || r.Duration <= 0 || r.Duration > 7*86400 {
			return mask, nil, fmt.Errorf("invalid restriction start or duration")
		}
		sec := at.Hour()*3600 + at.Minute()*60 + at.Second()
		begin, end := roundSeconds(sec)/1800, roundSeconds(sec+r.Duration)/1800
		first, last := 0, 7
		switch r.Type {
		case "daily_restriction":
		case "weekly_restriction":
			if r.Day < 1 || r.Day > 7 {
				return mask, nil, fmt.Errorf("invalid restriction weekday")
			}
			first, last = r.Day-1, r.Day
		default:
			return mask, nil, fmt.Errorf("unsupported restriction type")
		}
		if begin*1800 != sec || end*1800 != sec+r.Duration {
			notes = append(notes, fmt.Sprintf("Rounded %s starting %s (%d seconds) to %s–%s local time.", r.Type, r.Start, r.Duration, slotClock(begin), slotClock(end)))
		}
		for d := first; d < last; d++ {
			for n := begin; n < end; n++ {
				mask[(d*slotsPerDay+n)%slotsPerWeek] = true
			}
		}
	}
	return mask, notes, nil
}

func slotClock(n int) string { return fmt.Sprintf("%02d:%02d", (n%slotsPerDay)/2, n%2*30) }

// Weekday windows use Monday = 0 internally. Both kinds may wrap.
type window struct{ From, To int }
type restrictions struct {
	Daily   bool
	Windows []window
}

func weekSlot(t time.Time) int {
	return ((int(t.Weekday())+6)%7)*slotsPerDay + t.Hour()*2 + t.Minute()/30
}

// A clock change can skip or repeat slots before the next local half-hour.
func nextSlot(local time.Time) time.Time {
	untilGrid := slot - time.Duration(local.Minute()%30)*time.Minute - time.Duration(local.Second())*time.Second - time.Duration(local.Nanosecond())
	next := local.Add(untilGrid)
	if _, change := local.ZoneBounds(); change.After(local) && change.Before(next) {
		return change
	}
	return next
}

func slotsInSegment(start, end time.Time, loc *time.Location) week {
	var seen week
	remaining := slotsPerWeek
	for t := start.In(loc); remaining > 0 && (end.IsZero() || t.Before(end)); t = nextSlot(t) {
		i := weekSlot(t)
		if !seen[i] {
			seen[i] = true
			remaining--
		}
	}
	return seen
}

func (r restrictions) active(t time.Time) bool {
	if len(r.Windows) == 0 {
		return true
	}
	n := weekSlot(t)
	if r.Daily {
		n %= slotsPerDay
	}
	for _, w := range r.Windows {
		if w.From < w.To && n >= w.From && n < w.To || w.From > w.To && (n >= w.From || n < w.To) {
			return true
		}
	}
	return false
}

// A cyclic run stays one restriction across midnight and the week boundary.
func runs(mask []bool) []window {
	var out []window
	for i, active := range mask {
		if !active || mask[(i+len(mask)-1)%len(mask)] {
			continue
		}
		j := (i + 1) % len(mask)
		for mask[j] {
			j = (j + 1) % len(mask)
		}
		out = append(out, window{i, j})
	}
	return out
}

func (w window) occursIn(slots *week) bool {
	for i := w.From; i != w.To; i = (i + 1) % slotsPerWeek {
		if slots[i] {
			return true
		}
	}
	return false
}

type sameHourWindows struct {
	windows []window
}

func (e *sameHourWindows) Error() string {
	w := e.windows[0]
	return fmt.Sprintf("JSM rejects the same-hour window on %s at %s–%s. Widening it needs operator review", (time.Monday+time.Weekday(w.From/slotsPerDay))%7, slotClock(w.From), slotClock(w.To))
}

func (mask week) chunks(slots week) ([]restrictions, error) {
	daily, full, hasCoverage := true, true, false
	for i, v := range mask {
		daily = daily && v == mask[i%slotsPerDay]
		full = full && v
		hasCoverage = hasCoverage || (v && slots[i])
	}
	if !hasCoverage {
		return nil, nil
	}
	if full {
		return []restrictions{{}}, nil
	}
	if daily {
		w := runs(mask[:slotsPerDay])
		if len(w) == 1 && w[0].From/2 != w[0].To/2 {
			return []restrictions{{Daily: true, Windows: w}}, nil
		}
	}
	// Date bounds already limit coverage. Keep the whole restriction when
	// only part of it occurs, or clipping can invent a same-hour window.
	var w []window
	var rejected sameHourWindows
	for _, x := range runs(mask[:]) {
		if !x.occursIn(&slots) {
			continue
		}
		if x.From/2 == x.To/2 {
			rejected.windows = append(rejected.windows, x)
		}
		w = append(w, x)
	}
	if len(rejected.windows) > 0 {
		return nil, &rejected
	}
	var chunks []restrictions
	for len(w) > 0 {
		n := min(15, len(w))
		chunks = append(chunks, restrictions{Windows: w[:n]})
		w = w[n:]
	}
	return chunks, nil
}
