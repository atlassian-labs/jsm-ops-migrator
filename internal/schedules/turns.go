package schedules

import (
	"fmt"
	"slices"
	"time"
)

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func (r rotation) turnSeconds() int {
	switch r.Type {
	case "weekly":
		return r.Length * 7 * 86400
	case "daily":
		return r.Length * 86400
	default:
		return r.Length * 3600
	}
}

func (rs restrictions) periodSeconds() int {
	if rs.Daily {
		return 86400
	}
	return 7 * 86400
}

// Each entry counts the active turns before that boundary in one repeating
// restriction cycle. A nil cycle means every turn advances the participant.
type turnCycle []int

func (r rotation) turnCycle(loc *time.Location) turnCycle {
	period := r.Restrictions.periodSeconds()
	turn := r.turnSeconds()
	if len(r.Restrictions.Windows) == 0 || turn >= period {
		return nil
	}
	n := period / gcd(period, turn)
	counts := make(turnCycle, n+1)
	start := civil(r.StartDate.In(loc))
	for i := range n {
		end := start.Add(time.Duration(turn) * time.Second)
		counts[i+1] = counts[i]
		// Check partial slots too: a UTC half-hour anchor can be at :15 or
		// :45 locally. This is a wall-clock cycle, independent of DST.
		for t := start; t.Before(end); t = t.Truncate(slot).Add(slot) {
			if r.Restrictions.active(t) {
				counts[i+1]++
				break
			}
		}
		start = end
	}
	if counts[n] == n {
		return nil
	}
	return counts
}

func (c turnCycle) participantTurn(n int64) int64 {
	if c == nil {
		return n
	}
	period := int64(len(c) - 1)
	block, offset := n/period, n%period
	if offset < 0 {
		block--
		offset += period
	}
	return block*int64(c[period]) + int64(c[offset])
}

// PagerDuty advances on every source turn. Encode that order into the
// participant list JSM consumes only on active turns, for this clone's windows.
func (r rotation) participantsForWindows(loc *time.Location) ([]string, error) {
	c := r.turnCycle(loc)
	if c == nil {
		return r.Participants, nil
	}
	turns, users := len(c)-1, len(r.Participants)
	blocks := users / gcd(users, turns)
	var sequence []string
	for b := range blocks {
		for i := range turns {
			if c[i+1] > c[i] {
				sequence = append(sequence, r.Participants[(b*turns+i)%users])
			}
		}
	}
	// Repeated identities or a skipped multiple of the source list length
	// can make a shorter exact cycle fit the public API's participant limit.
	for size := 1; size <= min(300, len(sequence)); size++ {
		if len(sequence)%size != 0 {
			continue
		}
		if slices.Equal(sequence[size:], sequence[:len(sequence)-size]) {
			return sequence[:size], nil
		}
	}
	return nil, fmt.Errorf("layer %s needs more than 300 participants to preserve its hand-offs", r.Layer)
}
