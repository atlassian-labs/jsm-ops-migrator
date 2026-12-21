package schedules

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWeekdayTurnsKeepPagerDutyOrderAcrossWeekends(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	monday := at("2026-12-14T05:00:00Z")
	w := period{monday, monday.AddDate(0, 0, 28)}
	users := []string{"A", "B", "C"}
	l := layer{reference: reference{"Primary"}, Start: monday, Anchor: monday, Turn: 86400, Users: []layerUser{{reference{"A"}}, {reference{"B"}}, {reference{"C"}}}}
	for day := 1; day <= 5; day++ {
		l.Restrictions = append(l.Restrictions, restriction{Type: "weekly_restriction", Day: day, Start: "09:00:00", Duration: 8 * 3600})
	}
	rs, _, err := planRotations([]layer{l}, w, loc)
	if err != nil || len(rs) != 1 {
		t.Fatalf("rotations: %v, %v", rs, err)
	}
	expanded := strings.Fields("A B C A B B C A B C C A B C A")
	if !slices.Equal(rs[0].Participants, expanded) {
		t.Fatalf("participant sequence: %v", rs[0].Participants)
	}

	// Golden local weekdays from the staging timeline, before and after the
	// 15-entry list was installed. Neither expectation comes from the planner.
	for _, tt := range []struct {
		name  string
		users []string
		days  string
	}{
		{"original", users, "ABCAB CABCA BCABC"},
		{"expanded", expanded, "ABCAB BCABC CABCA ABCAB"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var want timeline
			weeks := strings.Fields(tt.days)
			for week, days := range weeks {
				for day, id := range days {
					start := monday.AddDate(0, 0, 7*week+day).Add(9 * time.Hour)
					want.add(period{start, start.Add(8 * time.Hour)}, string(id))
				}
			}
			r := rs[0]
			r.Participants = tt.users
			recorded := period{monday, monday.AddDate(0, 0, len(weeks)*7)}
			if diff := difference("weekdays", recorded, want, r.render(loc, recorded)); diff != "" {
				t.Fatal(diff)
			}
		})
	}

	// The same skipped turns can be introduced by a higher layer.
	weekend := l
	weekend.ID = "Weekend"
	weekend.Restrictions = []restriction{{Type: "weekly_restriction", Day: 6, Start: "00:00:00", Duration: 2 * 86400}}
	l.Restrictions = []restriction{}
	rs, _, err = planRotations([]layer{weekend, l}, w, loc)
	if err != nil || len(rs) != 2 || !slices.Equal(rs[1].Participants, expanded) {
		t.Fatalf("masked lower rotation: %+v, %v", rs, err)
	}
}

func TestSixHourTurnsAdvanceOnlyDuringBusinessHours(t *testing.T) {
	a := at("2026-12-14T00:00:00Z")
	w := period{a, a.Add(72 * time.Hour)}
	r := rotation{Layer: "Business", Type: "hourly", Length: 6, StartDate: a, Participants: []string{"A", "B", "C"}, Restrictions: restrictions{Daily: true, Windows: []window{{18, 36}}}}
	for _, test := range []struct {
		name        string
		assignments []string
	}{{"original", strings.Fields("A B C A B C")}, {"expanded", strings.Fields("B C C A A B")}} {
		if test.name == "expanded" {
			ids, err := r.participantsForWindows(time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			r.Participants = ids
		}
		var want timeline
		for i := range 3 {
			day := a.AddDate(0, 0, i)
			want.add(period{day.Add(9 * time.Hour), day.Add(12 * time.Hour)}, test.assignments[2*i])
			want.add(period{day.Add(12 * time.Hour), day.Add(18 * time.Hour)}, test.assignments[2*i+1])
		}
		if diff := difference(test.name, w, want, r.render(time.UTC, w)); diff != "" {
			t.Fatal(diff)
		}
	}
}

func TestTwelveHourTurnsAtSpringClockChange(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	r := rotation{Type: "hourly", Length: 12, StartDate: at("2026-12-14T14:00:00Z"), Participants: []string{"A", "B"}}
	edges := []string{"2027-03-13T14:00:00Z", "2027-03-14T02:00:00Z", "2027-03-14T13:00:00Z", "2027-03-15T01:00:00Z", "2027-03-15T13:00:00Z"}
	var want timeline
	for i, id := range []string{"A", "B", "A", "B"} {
		want.add(period{at(edges[i]), at(edges[i+1])}, id)
	}
	w := period{want[0].Start, want[len(want)-1].End}
	if diff := difference("12-hour staging hand-offs", w, want, r.render(loc, w)); diff != "" {
		t.Fatal(diff)
	}
	// If PagerDuty returns elapsed-time hand-offs, the source render must
	// expose the one-hour difference even though the proposed cadence is 12h.
	l := layer{reference: reference{"Primary"}, Start: r.StartDate, Anchor: r.StartDate, Turn: 12 * 3600, Users: []layerUser{{reference{"A"}}, {reference{"B"}}}, Restrictions: []restriction{}}
	for i, id := range []string{"A", "B", "A", "B"} {
		start := w.Start.Add(time.Duration(i) * 12 * time.Hour)
		l.Entries = append(l.Entries, entry{start, start.Add(12 * time.Hour), reference{id}})
	}
	s := pdSchedule{Zone: loc.String(), Layers: []layer{l}, Final: l.rendered, Overrides: rendered{Entries: []entry{}}}
	if p := s.convert(w, s.Overrides.Entries); !strings.Contains(p.Problem, "Converted final differs from 2027-03-14T13:00:00Z to 2027-03-14T14:00:00Z: expected B, got A.") {
		t.Fatal(p.Problem)
	}
}

func TestConversionLimitsCountProposedParticipants(t *testing.T) {
	s, w := overlapFixture(false)
	l := s.Layers[1]
	l.Anchor = w.Start
	l.Users = nil
	for i := range 61 {
		l.Users = append(l.Users, layerUser{reference{fmt.Sprintf("User%d", i)}})
	}
	l.Restrictions = []restriction{{Type: "weekly_restriction", Day: 1, Start: "00:00:00", Duration: 5 * 86400}}
	if _, _, err := planRotations([]layer{l}, w, time.UTC); err == nil || !strings.Contains(err.Error(), "more than 300") {
		t.Fatalf("305-entry cycle: %v", err)
	}
	for _, tt := range []struct{ rotations, participants int }{{501, 1}, {4, 251}} {
		layers := make([]layer, tt.rotations)
		for i := range layers {
			x := s.Layers[1]
			x.Start = w.Start.AddDate(0, 0, i)
			x.End = x.Start.AddDate(0, 0, 1)
			x.Users = make([]layerUser, tt.participants)
			for j := range x.Users {
				x.Users[j] = layerUser{reference{fmt.Sprintf("User%d", j)}}
			}
			layers[i] = x
		}
		if _, _, err := planRotations(layers, w, time.UTC); err == nil || !strings.Contains(err.Error(), "schedule limit") {
			t.Fatalf("limits %+v: %v", tt, err)
		}
	}
}
