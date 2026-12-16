package schedules

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/ops"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func TestScheduleZoneEquivalence(t *testing.T) {
	w := period{at("2027-01-01T00:00:00Z"), at("2028-01-01T00:00:00Z")}
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Europe/Zurich", "Europe/Belgrade", true},
		{"Europe/Zurich", "Africa/Lagos", false}, // same offsets at both endpoints
		{"America/Denver", "America/Phoenix", false},
		{"Europe/Zurich", "invalid", false},
	} {
		if got := sameZone(tc.a, tc.b, w); got != tc.want {
			t.Errorf("sameZone(%q, %q) = %t", tc.a, tc.b, got)
		}
	}
}

func TestModelChangeBlocksFirstStagingWrite(t *testing.T) {
	src, site := pdfake.New(t, "test-key"), newSite(t)
	src.Answer("/schedules/S", map[string]any{"schedule": map[string]string{"id": "S", "type": "schedule_v3"}})
	s := Step{PD: src.Client(), Ops: ops.New(site.Client(), "cloud")}
	raw, err := json.Marshal(proposal{destination: destination{Source: "S", Name: "Support", Zone: "Etc/UTC", Model: "v2"}})
	if err != nil {
		t.Fatal(err)
	}
	it := review.Item{Key: scheduleKey("S"), Action: review.Create, PagerDuty: &review.Ref{ID: "S", Type: "schedule"}, Payload: raw}
	out, err := s.Apply(t.Context(), it, nil)
	if err != nil || !out.Declined || len(out.Messages) == 0 || !strings.Contains(out.Messages[0].Text, "Refresh PagerDuty") || len(site.Requests()) != 0 || len(src.Requests()) != 1 {
		t.Fatalf("changed source: %+v %v, PD requests %v, JSM requests %v", out, err, src.Requests(), site.Requests())
	}
}
