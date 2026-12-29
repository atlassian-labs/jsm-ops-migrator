package teamdefaults

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/escalations"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/services"
)

func TestReviewDoesNotSelectTheRecommendation(t *testing.T) {
	item := review.Item{Action: review.Skip}
	options := []option{
		{policy: "C", id: "e3", name: "Payments Security"},
		{policy: "B", id: "e2", name: "Payments Database"},
		{policy: "A", id: "e1", name: "Payments Primary"},
	}
	choices, reason := describe(&item, options, map[string]int{"A": 8, "B": 3, "C": 1})
	want := []string{
		`"Payments Primary" ("e1") from policy "A", 8 services. Recommended.`,
		`"Payments Database" ("e2") from policy "B", 3 services.`,
		`"Payments Security" ("e3") from policy "C", 1 service.`,
	}
	if !slices.Equal(item.Details, want) || !strings.Contains(reason, "separate confirmation") {
		t.Fatalf("unexpected review: %v %v", item.Details, reason)
	}
	if item.Action != review.Skip || item.JSM != nil || len(item.Payload) > 0 {
		t.Fatalf("recommendation selected a target: %+v", item)
	}
	if choices[0].Policy != "A" || !choices[0].Recommended || choices[1].Recommended {
		t.Fatalf("invalid recommendation %+v", choices)
	}
	for i, o := range options {
		options[i].target = escalations.Replacement{ID: o.id}
	}
	team := enabledTeam{source: "T1"}
	for _, bad := range []string{"", "unknown"} {
		if items, err := confirmed(team, options, bad); err == nil || len(items) > 0 {
			t.Fatal("accepted missing or unknown choice")
		}
	}
	items, err := confirmed(team, options, "B")
	if err != nil || len(items) != 3 {
		t.Fatalf("alternate selection: %v %v", items, err)
	}
	for _, it := range items {
		var a approval
		if json.Unmarshal(it.Payload, &a) != nil || a.Policy != "B" || a.Target.ID != "e2" || !slices.Contains(it.DependsOn, "escalations/B") || slices.Contains(it.DependsOn, "escalations/A") {
			t.Fatalf("wrong selection for %s: %+v", it.Key, a)
		}
	}
}

func TestRecommend(t *testing.T) {
	links := []services.Link{
		{Service: "one", OwnerTeam: "T", Policy: "A"},
		{Service: "one", OwnerTeam: "T", Policy: "A"},
		{Service: "two", OwnerTeam: "T", Policy: "A"},
		{Service: "three", OwnerTeam: "T", Policy: "B"},
		{Service: "four", OwnerTeam: "other", Policy: "B"},
		{Service: "five", OwnerTeam: "T", Policy: "B", LeftOut: true},
		{Service: "six", Policy: "B"},
		{Service: "seven", OwnerTeam: "T", Policy: "C"},
	}
	for _, tc := range []struct {
		name     string
		policies []string
		want     string
		counts   []int
	}{
		{"most services", []string{"B", "A", "C"}, "A", []int{1, 2, 1}},
		{"only policy without services", []string{"D"}, "D", []int{0}},
		{"tie", []string{"B", "C"}, "", []int{1, 1}},
		{"no links", []string{"D", "E"}, "", []int{0, 0}},
		{"none", nil, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var options []option
			for _, id := range tc.policies {
				options = append(options, option{policy: id})
			}
			got := recommend(options, serviceCounts(links)["T"])
			var counts []int
			for _, o := range options {
				counts = append(counts, o.count)
			}
			if got != tc.want || !slices.Equal(counts, tc.counts) {
				t.Fatalf("got %q %v, want %q %v", got, counts, tc.want, tc.counts)
			}
		})
	}
}
