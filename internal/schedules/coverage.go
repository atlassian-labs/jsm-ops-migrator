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

func (r restrictions) active(t time.Time) bool {
	if len(r.Windows) == 0 {
		return true
	}
	n := t.Hour()*2 + t.Minute()/30
	if !r.Daily {
		n += ((int(t.Weekday()) + 6) % 7) * slotsPerDay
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

func (mask week) chunks() ([]restrictions, error) {
	daily, full, empty := true, true, true
	for i, v := range mask {
		daily = daily && v == mask[i%slotsPerDay]
		full = full && v
		empty = empty && !v
	}
	if empty {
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
	w := runs(mask[:])
	for _, x := range w {
		if x.From/2 == x.To/2 {
			return nil, fmt.Errorf("JSM rejects the same-hour window on %s at %s–%s. Widening it needs operator review", (time.Monday+time.Weekday(x.From/slotsPerDay))%7, slotClock(x.From), slotClock(x.To))
		}
	}
	var chunks []restrictions
	for len(w) > 0 {
		n := min(15, len(w))
		chunks = append(chunks, restrictions{Windows: w[:n]})
		w = w[n:]
	}
	return chunks, nil
}
