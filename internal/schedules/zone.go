package schedules

import "time"

// JSM can canonicalize a zone to a different IANA name. Compare the offset
// at the start and at every transition of either zone in the verified window.
func sameZone(a, b string, window period) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" || a == "Local" || b == "Local" || window.Start.IsZero() || !window.Start.Before(window.End) {
		return false
	}
	left, err := time.LoadLocation(a)
	if err != nil {
		return false
	}
	right, err := time.LoadLocation(b)
	if err != nil {
		return false
	}
	for t := window.Start; t.Before(window.End); {
		l, r := t.In(left), t.In(right)
		_, lo := l.Zone()
		_, ro := r.Zone()
		if lo != ro {
			return false
		}
		next := window.End
		for _, local := range []time.Time{l, r} {
			_, end := local.ZoneBounds()
			if !end.IsZero() && end.Before(next) {
				next = end
			}
		}
		if !next.After(t) {
			// A synthesized year boundary in Go's zone data can equal the
			// current instant. IANA transitions have whole-second precision.
			next = t.Truncate(time.Second).Add(time.Second)
		}
		t = next
	}
	return true
}
