package schedules

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
)

func TestDisjointEventsAndWideOverride(t *testing.T) {
	morning := twoMembers("2027-01-04T09:00:00Z", "2027-01-04T12:00:00Z", "Etc/UTC", "FREQ=DAILY;COUNT=2", 1)
	morning.Strategy.Members = []shiftMember{{"user_member", "A"}}
	afternoon := twoMembers("2027-01-04T13:00:00Z", "2027-01-04T17:00:00Z", "Etc/UTC", "FREQ=DAILY;COUNT=2", 1)
	afternoon.ID = "PM"
	afternoon.Strategy.Members = []shiftMember{{"user_member", "B"}}
	past := twoMembers("2026-12-01T10:00:00Z", "2026-12-01T17:15:00Z", "Etc/UTC", "FREQ=DAILY;COUNT=3", 1)
	past.ID = "past"
	data := pdSchedule{Rotations: []shiftRotation{
		{reference{"R"}, []shiftEvent{afternoon, morning, past}},
		{reference{"empty"}, []shiftEvent{}},
	}, Custom: []customShift{}}
	window := period{at("2027-01-04T00:00:00Z"), at("2027-01-07T00:00:00Z")}
	o := shiftOverride{reference: reference{"wide"}, Rotation: "R", Start: window.Start, End: at("2027-01-06T00:00:00Z"),
		From: shiftMember{"user_member", "A"}, To: shiftMember{"user_member", "C"}}
	for d := range 2 {
		for _, event := range []shiftEvent{morning, afternoon} {
			a := computedShift{Start: event.Start.Date.AddDate(0, 0, d), End: event.End.Date.AddDate(0, 0, d), Member: event.Strategy.Members[0]}
			if a.Member == o.From {
				a.Member = o.To
			}
			a.Source.Rotation = "R"
			data.Final.Assignments = append(data.Final.Assignments, a)
		}
	}
	earlier := map[string]review.Item{userKey("C"): {Action: review.Verify, ApprovalFor: "C"}}
	keys := func(start time.Time) []string {
		t.Helper()
		w := period{start, window.End}
		p := preview{Window: w, ShiftBased: true}
		if err := p.convertShifts(data, []shiftOverride{o}, time.UTC); err != nil {
			t.Fatal(err)
		}
		if len(p.Rotations) != 2 {
			t.Fatalf("rotations: %v", p.Rotations)
		}
		var keys []string
		items, reason, err := (destination{Source: "S"}).children(run.PlanInput{Earlier: earlier}, review.Item{Key: "schedules/S"}, &p, inventory{})
		if reason != "" || err != nil {
			t.Fatalf("%s %v", reason, err)
		}
		for _, item := range items[1:] {
			if item.PagerDuty.Type == overrideKind {
				keys = append(keys, item.Key)
			}
		}
		for _, piece := range p.Scoped {
			if piece.Rotation != "rotation/R/event/E1" || piece.User != "C" || piece.End.Hour() != 12 || !piece.Piece {
				t.Fatal(piece)
			}
			if piece.Start.Before(w.Start) || (!piece.Start.Equal(w.Start) && piece.Start.Hour() != 9) {
				t.Fatal(piece)
			}
		}
		return keys
	}
	want := []string{"schedules/S/override/wide/until/2027-01-04T12:00:00Z", "schedules/S/override/wide/until/2027-01-05T12:00:00Z"}
	if got := keys(window.Start); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if got := keys(at("2027-01-05T11:00:00Z")); !slices.Equal(got, want[1:]) {
		t.Fatal(got)
	}
}

func TestEmptyShiftCoverage(t *testing.T) {
	data := pdSchedule{Rotations: []shiftRotation{{reference{"R"}, []shiftEvent{}}}, Custom: []customShift{}, Final: rendered{Assignments: []computedShift{}}}
	p := preview{ShiftBased: true, Window: period{at("2027-01-01T00:00:00Z"), at("2028-01-01T00:00:00Z")}}
	if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err != nil {
		t.Fatal(err)
	}
	it := review.Item{Key: "schedules/S", PagerDuty: &review.Ref{Type: "schedule", ID: "S"}}
	v := run.Planned{Items: []review.Item{it}}
	i := inventory{Model: "v3", Name: "Empty", Preview: &p, Policies: []reference{{"P"}}}
	if err := (Step{Stage: true}).stage(&v, run.PlanInput{}, map[string]inventory{"S": i}, nil); err != nil {
		t.Fatal(err)
	}
	if v.Items[0].Action != review.Manual || !strings.Contains(v.Messages[0].Text, emptyShiftPlan) || !slices.Contains(p.details("UTC"), emptyShiftPlan) {
		t.Fatalf("%v %v", v.Items, v.Messages)
	}
	data.Rotations[0].Events = nil
	if err := p.convertShifts(data, []shiftOverride{}, time.UTC); err == nil {
		t.Fatal("missing event list accepted")
	}
}
