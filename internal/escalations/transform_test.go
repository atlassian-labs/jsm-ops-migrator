package escalations

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

// levelsOf are levels with the given delays, each notifying one user.
func levelsOf(delays ...int) []level {
	out := make([]level, len(delays))
	for i, d := range delays {
		out[i] = level{Delay: d, Targets: []target{{Kind: userTarget, ID: fmt.Sprintf("U%d", i+1)}}}
	}
	return out
}

func users(ids ...string) []target {
	out := make([]target, len(ids))
	for i, id := range ids {
		out[i] = target{Kind: userTarget, ID: id}
	}
	return out
}

// A level is reached after the delays of all the levels before it, and the
// first one at once.
func TestDelaysAccumulate(t *testing.T) {
	for _, tc := range []struct {
		delays []int
		want   string
	}{
		{nil, "[]"},
		{[]int{30}, "[0]"},
		{[]int{30, 15, 5}, "[0 30 45]"},
		{[]int{0, 0, 10, 0}, "[0 0 0 10]"},
		{[]int{math.MaxInt, math.MaxInt, 1}, fmt.Sprint([]int{0, farthest, farthest})},
	} {
		if got := fmt.Sprint(delays(levelsOf(tc.delays...))); got != tc.want {
			t.Errorf("%v: got %s, want %s", tc.delays, got, tc.want)
		}
	}
}

// JSM takes a delay of a day and not a minute more.
func TestADelayOverADayIsNotMigrated(t *testing.T) {
	for _, tc := range []struct {
		delays         []int
		level, minutes int
	}{
		{[]int{1440, 5}, 0, 0},
		{[]int{1441, 5}, 2, 1441},
		{[]int{720, 720, 1, 5}, 4, 1441},
		{[]int{5000}, 0, 0},
	} {
		level, minutes, over := overADay(delays(levelsOf(tc.delays...)))
		if level != tc.level || minutes != tc.minutes || over != (tc.level != 0) {
			t.Errorf("%v: level %d after %d minutes, over %t", tc.delays, level, minutes, over)
		}
	}
}

// Every user a level notifies gets a rule at the minutes the level is
// reached. The rules come in one order whatever order PagerDuty lists the
// targets in, and a user two levels notify at the same minute gets one.
func TestOneRulePerTargetSortedWithoutDuplicates(t *testing.T) {
	schedule := target{Kind: scheduleTarget, ID: "SCHED1", Type: "schedule_reference"}
	other := target{Kind: unknownTarget, ID: "X1", Type: "webhook"}
	got := rulesOf([]level{
		{Delay: 10, Targets: append(users("U2", "U1"), schedule)},
		{Delay: 0, Targets: users("U3", "U1")},
		{Delay: 5, Targets: append(users("U3"), other)},
		{Delay: 5, Targets: users("U1")},
	})
	if !slices.Equal(got.rules, []rulePayload{
		{User: "U1"}, {User: "U2"}, {Schedule: "SCHED1"},
		{Delay: 10, User: "U1"}, {Delay: 10, User: "U3"}, {Delay: 15, User: "U1"},
	}) {
		t.Errorf("rules %+v", got.rules)
	}
	if others := fmt.Sprint(got.others); others != "[{unknown X1 webhook}]" {
		t.Errorf("unsupported targets: %s", others)
	}
	if len(got.roundRobin)+len(got.unknown) != 0 {
		t.Errorf("round robin %v, unknown %v", got.roundRobin, got.unknown)
	}
}

// A round robin level notifies all of its targets, and says that this is
// not what PagerDuty does unless it has only one. A strategy the step does
// not know notifies no one.
func TestRoundRobinNotifiesEveryTarget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		level       level
		notified    int
		inexact, ok bool
	}{
		{"round robin among two", level{Strategy: strategyRoundRobin, Targets: users("U1", "U2")}, 2, true, true},
		{"round robin with one target", level{Strategy: strategyRoundRobin, Targets: users("U1")}, 1, false, true},
		{"everyone", level{Strategy: strategyEveryone, Targets: users("U1", "U2")}, 2, false, true},
		{"no strategy stated", level{Targets: users("U1", "U2")}, 2, false, true},
		{"unknown", level{Strategy: strategyUnknown, Targets: users("U1", "U2")}, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets, inexact, ok := targetsOf(tc.level)
			if len(targets) != tc.notified || inexact != tc.inexact || ok != tc.ok {
				t.Errorf("notifies %v, inexact %t, ok %t", targets, inexact, ok)
			}
		})
	}

	got := rulesOf([]level{
		{Delay: 5, Strategy: strategyRoundRobin, Targets: users("U1")},
		{Delay: 5, Strategy: strategyRoundRobin, Targets: users("U2", "U3")},
		{Delay: 5, Strategy: strategyUnknown, Targets: append(users("U4"), target{Kind: scheduleTarget, ID: "SCHED1"})},
		{Delay: 5, Strategy: strategyEveryone, Targets: users("U5")},
	})
	if !slices.Equal(got.rules, []rulePayload{
		{User: "U1"}, {Delay: 5, User: "U2"}, {Delay: 5, User: "U3"}, {Delay: 15, User: "U5"},
	}) {
		t.Errorf("rules %+v", got.rules)
	}
	if fmt.Sprint(got.roundRobin) != "[2]" || fmt.Sprint(got.unknown) != "[3]" || len(got.others) != 1 {
		t.Errorf("round robin %v, unknown %v, others %v", got.roundRobin, got.unknown, got.others)
	}
}

// A policy repeats as many times as PagerDuty says, after the last level's
// delay. JSM cannot hold more than 20 repeats, nor a repeat without a wait.
func TestRepeat(t *testing.T) {
	for _, tc := range []struct {
		name   string
		loops  int
		delays []int
		want   *repeatPayload
		reason string
	}{
		{"no loops", 0, []int{30, 0}, nil, ""},
		{"loops", 3, []int{30, 15}, &repeatPayload{Count: 3, WaitInterval: 15}, ""},
		{"the most JSM takes", 20, []int{10}, &repeatPayload{Count: 20, WaitInterval: 10}, ""},
		{"one more", 21, []int{10}, nil, "21 times"},
		{"no wait", 2, []int{30, 0}, nil, "no delay"},
		{"no levels", 2, nil, nil, "no delay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := repeatOf(policy{Loops: tc.loops, Levels: levelsOf(tc.delays...)})
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			if (reason == "") != (tc.reason == "") || !strings.Contains(reason, tc.reason) {
				t.Errorf("reason %q, want one about %q", reason, tc.reason)
			}
		})
	}
}

// A name stays as it is when it is free and fits. Otherwise it is cut to
// 100 UTF-16 units, never through a character, and gets the policy's ID
// when an escalation or JSM itself already has it.
func TestUniqueName(t *testing.T) {
	const pair = "\U0001F600"
	a := func(n int) string { return strings.Repeat("a", n) }
	for _, tc := range []struct {
		name, base, id string
		taken          []string
		want           string
	}{
		{"free", "Platform", "P1", nil, "Platform"},
		{"taken", "Platform", "P1", []string{"Platform"}, "Platform (P1)"},
		{"taken in another letter case", "Platform", "P1", []string{"platform"}, "Platform"},
		{"reserved", "Recipients", "P1", nil, "Recipients (P1)"},
		{"reserved too", "owner", "P1", nil, "owner (P1)"},
		{"100 units", a(100), "P1", nil, a(100)},
		{"101 units", a(101), "P1", nil, a(100)},
		{"a pair that ends at the limit", a(98) + pair, "P1", nil, a(98) + pair},
		{"a pair across the limit", a(99) + pair + "b", "P1", nil, a(99)},
		{"a space at the cut", a(99) + " " + a(5), "P1", nil, a(99)},
		{"taken and long", a(100), "P1", []string{a(100)}, a(95) + " (P1)"},
		{"a pair across the room left", a(94) + pair + a(10), "P1", []string{a(94) + pair + a(4)}, a(94) + " (P1)"},
		{"the suffix is taken", "Ops", "P1", []string{"Ops", "Ops (P1)"}, "Ops (P1 2)"},
		{"the second suffix too", "Ops", "P1", []string{"Ops", "Ops (P1)", "Ops (P1 2)"}, "Ops (P1 3)"},
		{"no room before the ID", "Ops", a(maxName), []string{"Ops"}, ""},
		{"empty", "", "P1", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taken := map[string]bool{}
			for _, name := range tc.taken {
				taken[name] = true
			}
			got, changed := uniqueName(tc.base, tc.id, taken)
			if got != tc.want || changed != (tc.want != tc.base) {
				t.Errorf("got %q, changed %t, want %q", got, changed, tc.want)
			}
			if units(got) > maxName {
				t.Errorf("%q is %d units long", got, units(got))
			}
			if len(taken) != len(tc.taken) {
				t.Errorf("the taken names changed: %v", taken)
			}
		})
	}

	t.Run("the same name twice in one plan", func(t *testing.T) {
		taken := map[string]bool{}
		var got []string
		for _, id := range []string{"P1", "P2", "P3"} {
			name, _ := uniqueName("Ops", id, taken)
			taken[name] = true
			got = append(got, name)
		}
		if fmt.Sprint(got) != "[Ops Ops (P2) Ops (P3)]" {
			t.Errorf("names %q", got)
		}
	})
}

// A description is cut to 200 UTF-16 units, never through a character.
func TestDescriptionIsCut(t *testing.T) {
	const pair = "\U0001F600"
	a := func(n int) string { return strings.Repeat("a", n) }
	for _, tc := range []struct{ name, text, want string }{
		{"empty", "", ""},
		{"200 units", a(200), a(200)},
		{"201 units", a(201), a(200)},
		{"a pair that ends at the limit", a(198) + pair, a(198) + pair},
		{"a pair across the limit", a(199) + pair, a(199)},
		{"two-byte characters count once", strings.Repeat("é", 201), strings.Repeat("é", 200)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, cut := descriptionOf(tc.text)
			if got != tc.want || cut != (tc.want != tc.text) {
				t.Errorf("got %d units, cut %t, want %d units", units(got), cut, units(tc.want))
			}
		})
	}
}
