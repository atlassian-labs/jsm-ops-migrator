package escalations

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"
)

// The limits of a JSM escalation.
const (
	// maxDelay is the longest delay of a rule, in minutes: one day.
	maxDelay = 1440
	// maxRepeats is the most times an escalation repeats.
	maxRepeats = 20
	// maxRules is the most rules an escalation holds, and maxInTeam the most
	// escalations a team does.
	maxRules  = 50
	maxInTeam = 300
	// maxName and maxDescription are the longest name and description, in
	// UTF-16 code units.
	maxName        = 100
	maxDescription = 200
)

// The source identity stays in the plan. Apply resolves each recipient
// from the matching verification result in this run.
type rulePayload struct {
	Delay    int    `json:"delay"`
	User     string `json:"user,omitempty"`
	Schedule string `json:"schedule,omitempty"`
}

// repeatPayload is how the escalation an item creates repeats.
type repeatPayload struct {
	Count        int `json:"count"`
	WaitInterval int `json:"wait_interval"`
}

// farthest is where a sum of delays stops growing, far past any delay JSM
// takes, so that numbers no policy could mean never wrap around into a delay
// that passes.
const farthest = 1 << 30

// delays returns the minutes after which each level is reached: the sum of
// the delays of the levels before it, so the first level is reached at 0.
// PagerDuty gives how long an incident stays at each level, and JSM counts a
// rule's delay from the alert.
func delays(levels []level) []int {
	out := make([]int, len(levels))
	reached := 0
	for i, l := range levels {
		out[i] = reached
		if l.Delay >= farthest-reached {
			reached = farthest
		} else {
			reached += l.Delay
		}
	}
	return out
}

// overADay returns the first level, counted from 1, that is reached later
// than a JSM rule can wait, and the minutes after which it is reached.
func overADay(reached []int) (level, minutes int, over bool) {
	for i, m := range reached {
		if m > maxDelay {
			return i + 1, m, true
		}
	}
	return 0, 0, false
}

// targetsOf returns who a level notifies in JSM. It is the one place that
// decides what becomes of a round robin level, and its rule is provisional:
// PagerDuty assigns the incident of such a level to one target in turn,
// where a JSM rule notifies its one recipient, so every target is notified.
// inexact means that this changes who is notified, which takes more than one
// target. ok is false for a strategy the step does not know, whose level
// notifies no one here.
func targetsOf(l level) (targets []target, inexact, ok bool) {
	switch l.Strategy {
	case "", strategyEveryone:
		return l.Targets, false, true
	case strategyRoundRobin:
		return l.Targets, len(l.Targets) > 1, true
	}
	return nil, false, false
}

// spread is what the levels of a policy become in JSM.
type spread struct {
	rules []rulePayload
	// Unknown targets still block a policy, even on an unsupported level.
	others []target
	// roundRobin are the levels, counted from 1, whose rules notify every
	// target where PagerDuty picks one, and unknown those that assign
	// incidents in a way the step does not know.
	roundRobin, unknown []int
}

func (s spread) supported() bool {
	return len(s.unknown) == 0 && len(s.others) == 0
}

// rulesOf spreads levels into rules, and collects everything about them that
// is not carried over as it is.
func rulesOf(levels []level) spread {
	var out spread
	reached := delays(levels)
	for i, l := range levels {
		targets, inexact, ok := targetsOf(l)
		for _, t := range l.Targets {
			if t.Kind != userTarget && (t.Kind != scheduleTarget || !ok) {
				out.others = append(out.others, t)
			}
		}
		if !ok {
			out.unknown = append(out.unknown, i+1)
			continue
		}
		if inexact {
			out.roundRobin = append(out.roundRobin, i+1)
		}
		for _, t := range targets {
			switch t.Kind {
			case userTarget:
				out.rules = append(out.rules, rulePayload{Delay: reached[i], User: t.ID})
			case scheduleTarget:
				out.rules = append(out.rules, rulePayload{Delay: reached[i], Schedule: t.ID})
			}
		}
	}
	slices.SortFunc(out.rules, func(a, b rulePayload) int {
		return cmp.Or(cmp.Compare(a.Delay, b.Delay), strings.Compare(a.Schedule, b.Schedule), strings.Compare(a.User, b.User))
	})
	out.rules = slices.Compact(out.rules)
	return out
}

// repeatOf returns how the escalation of p repeats, or the reason JSM cannot
// repeat it as PagerDuty does. It is the one place that decides the repeat,
// and its rule is provisional: PagerDuty runs the levels again once the last
// level's delay has passed, as many times as the policy says, so the
// escalation repeats that many times and waits the last level's delay before
// each. A policy that does not repeat gets neither.
func repeatOf(p policy) (*repeatPayload, string) {
	if p.Loops == 0 {
		return nil, ""
	}
	if p.Loops > maxRepeats {
		return nil, fmt.Sprintf("PagerDuty repeats the policy %d times, and a JSM escalation repeats at most %d times.", p.Loops, maxRepeats)
	}
	wait := 0
	if n := len(p.Levels); n > 0 {
		wait = p.Levels[n-1].Delay
	}
	if wait == 0 {
		return nil, "The policy's last escalation rule has no delay, and JSM takes a repeat without a wait as no repeat."
	}
	return &repeatPayload{Count: p.Loops, WaitInterval: wait}, ""
}

// reserved reports whether name is one JSM takes for no escalation, in any
// letter case.
func reserved(name string) bool {
	return strings.EqualFold(name, "recipients") || strings.EqualFold(name, "owner")
}

// units is the length of s in UTF-16 code units.
func units(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// cut returns the start of s that is at most limit UTF-16 code units long.
// It ends before the first character that does not fit, so a character of
// two units, a surrogate pair, is kept whole or left out.
func cut(s string, limit int) string {
	n := 0
	for i, r := range s {
		if n += utf16.RuneLen(r); n > limit {
			return s[:i]
		}
	}
	return s
}

// uniqueName returns the name of the escalation for the policy policyID,
// whose own name is base, and whether it differs from base. taken holds the
// names that are not free: those of the site's escalations and those chosen
// earlier in the plan, compared exactly. It is not changed here, so the
// caller adds the name it uses.
//
// A name that is taken, or that JSM reserves, gets the policy's ID after it,
// and base is cut to make room. The ID and not a count, so the name of one
// policy does not depend on the other policies of the plan: a lookup finds
// the escalation by this name. The name is empty when base is, or when no
// part of base fits before the ID.
func uniqueName(base, policyID string, taken map[string]bool) (string, bool) {
	name := strings.TrimSpace(cut(base, maxName))
	if name == "" || (!taken[name] && !reserved(name)) {
		return name, name != base
	}
	for n := 1; ; n++ {
		suffix := " (" + policyID + ")"
		if n > 1 {
			suffix = fmt.Sprintf(" (%s %d)", policyID, n)
		}
		head := strings.TrimSpace(cut(base, maxName-units(suffix)))
		if head == "" {
			return "", true
		}
		if name = head + suffix; !taken[name] {
			return name, true
		}
	}
}

// descriptionOf returns text as short as JSM takes a description, and
// whether it was cut.
func descriptionOf(text string) (string, bool) {
	short := cut(text, maxDescription)
	return short, short != text
}
