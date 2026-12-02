package contacts

import (
	"context"
	"errors"
	"fmt"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
)

// Service urgency determines which incidents could have used the source user's
// low-urgency rules. Only the service ID and a fixed reason enter the review.
type serviceUrgency struct {
	Type    string
	Urgency string
	During  struct{ Urgency string } `json:"during_support_hours"`
	Outside struct{ Urgency string } `json:"outside_support_hours"`
}

func (r serviceUrgency) report() string {
	switch r.Type {
	case "constant":
		switch r.Urgency {
		case "low":
			return "This service creates low-urgency incidents."
		case "severity_based":
			return "This service can create low-urgency incidents based on severity."
		case "high":
			return ""
		}
	case "use_support_hours":
		if r.During.Urgency == "high" && r.Outside.Urgency == "high" {
			return ""
		}
		return "Review this service’s support-hours urgency settings when choosing JSM priority conditions."
	}
	return "PagerDuty did not report a recognized urgency policy for this service. Check its settings."
}

func (s *Step) readServices(ctx context.Context, w *discover.Writer) error {
	type service struct {
		ID   string
		Rule serviceUrgency `json:"incident_urgency_rule"`
	}
	list, coverage, err := pd.List[service](ctx, s.pd, pd.ListRequest{Path: "/services", Key: "services"})
	for _, svc := range list {
		if !safeSegment(svc.ID) {
			return errors.New("missing or invalid PagerDuty service ID")
		}
		if reason := svc.Rule.report(); reason != "" {
			if err := w.Put("service", svc.ID, reason); err != nil {
				return err
			}
		}
	}
	if err != nil {
		return safeReadError("PagerDuty service urgency settings", err)
	}
	if coverage.Capped || (coverage.Read == pd.Window && coverage.Total > pd.Window) {
		return w.Put("coverage", "services", fmt.Sprintf("PagerDuty's paging limit restricted service urgency guidance to %d services. Review the remaining services in PagerDuty when choosing JSM priority conditions.", coverage.Read))
	}
	if !coverage.Complete() {
		return errors.New("PagerDuty returned an incomplete service list")
	}
	return nil
}
