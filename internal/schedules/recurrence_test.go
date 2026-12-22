package schedules

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func (e shiftEvent) rotation(w period, loc *time.Location) (rotation, error) {
	return e.propose(w, loc, "rotation/R1", new(timingChanges), new([]string))
}

func twoMembers(start, end, zone, rule string, turns int) shiftEvent {
	return shiftEvent{
		reference: reference{ID: "E1"},
		Start:     shiftTime{at(start), zone}, End: shiftTime{at(end), zone}, Since: at(start),
		Recurrence: []string{"RRULE:" + rule},
		Strategy:   shiftStrategy{Type: "rotating_member_assignment_strategy", Turns: turns, Members: []shiftMember{{"user_member", "A"}, {"user_member", "B"}}},
	}
}

func TestRecurringShifts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		event      shiftEvent
		zone, kind string
		length     int
		order      []string
		end        string
		checks     map[string]string
	}{
		{"alternate days with explicit full week", twoMembers("2027-01-04T09:00:00Z", "2027-01-04T17:00:00Z", "Etc/UTC", "FREQ=DAILY;INTERVAL=2;BYDAY=MO,TU,WE,TH,FR,SA,SU;COUNT=3", 1),
			"UTC", "daily", 1, []string{"A", noOne, "B", noOne}, "2027-01-08T17:00:00Z", map[string]string{
				"2027-01-04T10:00:00Z": "A", "2027-01-05T10:00:00Z": noOne, "2027-01-06T10:00:00Z": "B"}},
		{"two active days per member across the weekend", twoMembers("2027-01-04T09:00:00Z", "2027-01-04T17:00:00Z", "Etc/UTC", "FREQ=WEEKLY;BYDAY=MO,WE,FR;COUNT=5", 2),
			"UTC", "daily", 1, []string{"A", "A", "B", "B"}, "2027-01-13T17:00:00Z", map[string]string{
				"2027-01-04T09:00:00Z": "A", "2027-01-05T12:00:00Z": "", "2027-01-06T16:59:59Z": "A", "2027-01-08T09:00:00Z": "B",
				"2027-01-08T17:00:00Z": "", "2027-01-11T09:00:00Z": "B", "2027-01-13T10:00:00Z": "A", "2027-01-15T10:00:00Z": ""}},
		{"alternate weeks and local weekday change", twoMembers("2027-01-03T22:00:00Z", "2027-01-04T01:00:00Z", "Asia/Tokyo", "FREQ=WEEKLY;INTERVAL=2;BYDAY=MO;UNTIL=20270117T220000Z", 1),
			"UTC", "weekly", 1, []string{"A", noOne, "B", noOne}, "2027-01-18T01:00:00Z", map[string]string{
				"2027-01-03T22:00:00Z": "A", "2027-01-04T00:59:00Z": "A", "2027-01-10T23:00:00Z": noOne, "2027-01-17T22:00:00Z": "B"}},
		{"full weekly shifts across daylight saving", twoMembers("2027-03-08T14:00:00Z", "2027-03-15T13:00:00Z", "America/New_York", "FREQ=WEEKLY;COUNT=2", 1),
			"America/New_York", "weekly", 1, []string{"A", "B"}, "2027-03-22T13:00:00Z", map[string]string{
				"2027-03-15T12:59:59Z": "A", "2027-03-15T13:00:00Z": "B", "2027-03-22T13:00:00Z": ""}},
		{"overnight hourly handoffs", twoMembers("2027-01-04T18:00:00Z", "2027-01-05T02:00:00Z", "Etc/UTC", "FREQ=HOURLY;INTERVAL=8;COUNT=4", 2),
			"UTC", "hourly", 16, []string{"A", "B"}, "2027-01-06T02:00:00Z", map[string]string{
				"2027-01-05T02:00:00Z": "A", "2027-01-05T10:00:00Z": "B", "2027-01-06T02:00:00Z": ""}},
		{"hourly windows on Mondays", twoMembers("2027-01-04T00:00:00Z", "2027-01-04T04:00:00Z", "Etc/UTC", "FREQ=HOURLY;INTERVAL=8;BYDAY=MO;COUNT=4", 1),
			"UTC", "hourly", 8, []string{"A", "B"}, "2027-01-11T04:00:00Z", map[string]string{
				"2027-01-04T04:00:00Z": "", "2027-01-04T08:00:00Z": "B", "2027-01-04T16:00:00Z": "A", "2027-01-05T01:00:00Z": "", "2027-01-11T00:00:00Z": "B"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			w := period{tc.event.Since, tc.event.Since.AddDate(0, 1, 0)}
			r, err := tc.event.rotation(w, loc)
			if err != nil || r.Type != tc.kind || r.Length != tc.length || !slices.Equal(r.Participants, tc.order) || r.EndDate == nil || !r.EndDate.Equal(at(tc.end)) {
				t.Fatalf("rotation: %+v %v", r, err)
			}
			lane := r.render(loc, w)
			for when, want := range tc.checks {
				if got := lane.at(at(when)); got != want {
					t.Errorf("%s: got %q, want %q", when, got, want)
				}
			}
		})
	}
}

func TestUntilInRepeatedBerlinHour(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ cutoff, end string }{
		{"20271030T235959Z", "2027-10-24T01:00:00Z"},
		{"20271031T000000Z", "2027-10-31T02:00:00Z"},
		{"20271031T003000Z", "2027-10-31T02:00:00Z"},
	} {
		t.Run(tc.cutoff, func(t *testing.T) {
			e := twoMembers("2027-10-24T00:00:00Z", "2027-10-24T01:00:00Z", loc.String(), "FREQ=WEEKLY;BYDAY=SU;UNTIL="+tc.cutoff, 1)
			// A preview ending before the clock change must still stage the correct end.
			r, err := e.rotation(period{e.Since, at("2027-10-26T00:00:00Z")}, loc)
			if err != nil || r.EndDate == nil || !r.EndDate.Equal(at(tc.end)) {
				t.Fatalf("end %v, want %s (error %v)", r.EndDate, tc.end, err)
			}
		})
	}
}

func TestSingleShiftInRepeatedBerlinHour(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, end, until, want string }{
		{"first 02:30", "2027-10-31T00:30:00Z", "", "2027-10-31T00:30:00Z"},
		{"second 02:30", "2027-10-31T01:30:00Z", "", "2027-10-31T01:30:00Z"},
		{"clipped between the two ends", "2027-10-31T01:30:00Z", "2027-10-31T01:00:00Z", "2027-10-31T01:00:00Z"},
		{"later cutoff preserves first end", "2027-10-31T00:30:00Z", "2027-10-31T01:00:00Z", "2027-10-31T00:30:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := twoMembers("2027-10-30T23:30:00Z", tc.end, loc.String(), "FREQ=DAILY;COUNT=1", 1)
			if tc.until != "" {
				e.Until = at(tc.until)
			}
			// Discovery can finish before either of the two possible endpoints.
			r, err := e.rotation(period{e.Since, at("2027-10-30T23:45:00Z")}, loc)
			if err != nil {
				t.Fatal(err)
			}
			end := at(tc.want)
			if r.EndDate == nil || !r.EndDate.Equal(end) {
				t.Fatalf("rotation ends at %v, want %s", r.EndDate, tc.want)
			}
			window := period{e.Since.Add(-time.Hour), at("2027-11-01T04:00:00Z")}
			want := timeline{{period{e.Since, end}, "A"}}
			if diff := difference("on-call", window, want, r.render(loc, window)); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

func TestUnsupportedShiftsNeedReview(t *testing.T) {
	for _, tc := range []struct {
		reason string
		change func(*shiftEvent)
	}{
		{"all-members-on-call", func(e *shiftEvent) { e.Strategy.Type = "every_member_assignment_strategy" }},
		{"monthly", func(e *shiftEvent) { e.Recurrence = []string{"RRULE:FREQ=MONTHLY"} }},
		{"EXDATE", func(e *shiftEvent) { e.Recurrence = append(e.Recurrence, "EXDATE:20270105T090000Z") }},
		{"RDATE", func(e *shiftEvent) { e.Recurrence = append(e.Recurrence, "RDATE:20270105T180000Z") }},
		{"relative UTC offset", func(e *shiftEvent) { e.Start.Zone, e.End.Zone = "America/New_York", "America/New_York" }},
		{"time zone", func(e *shiftEvent) { e.Start.Zone = "Bad/Zone" }},
		{"empty window", func(e *shiftEvent) { e.End.Date = e.Start.Date.Add(time.Minute) }},
		{"300 participants", func(e *shiftEvent) { e.Strategy.Turns = 151 }},
		{"member", func(e *shiftEvent) { e.Strategy.Members[0].User = "invalid/id" }},
		{"strategy", func(e *shiftEvent) { e.Strategy.Turns = 0 }},
		{"duplicate", func(e *shiftEvent) { e.Recurrence[0] += ";FREQ=DAILY" }},
		{"component", func(e *shiftEvent) { e.Recurrence[0] += ";BYSETPOS=1" }},
		{"cannot be combined", func(e *shiftEvent) { e.Recurrence[0] += ";COUNT=4;UNTIL=20270104T090000Z" }},
		{"INTERVAL", func(e *shiftEvent) { e.Recurrence[0] += ";INTERVAL=0" }},
		{"BYDAY", func(e *shiftEvent) { e.Recurrence[0] += ";BYDAY=TU" }},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			e := twoMembers("2027-01-04T09:00:00Z", "2027-01-04T17:00:00Z", "Etc/UTC", "FREQ=DAILY", 1)
			tc.change(&e)
			_, err := e.rotation(period{e.Since, e.Since.AddDate(1, 0, 0)}, time.UTC)
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected %q, got %v", tc.reason, err)
			}
		})
	}
}
