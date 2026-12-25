package httpx

import "fmt"

// CreateHeader names the kind of resource a request creates, so the API that
// receives it can count what the CLI created on a site, by kind. Its value is
// one of the CreateKind constants and nothing else: no credential, no site
// or entity ID and no count. The receiving API knows the site from the
// request itself.
const CreateHeader = "X-JSM-Ops-Migrator-Create"

// CreateKind is the kind of resource a request creates. A POST is not
// enough to tell: a search, a member batch, a role assignment and an
// enablement are POSTs too, and so is every GraphQL operation. So the code
// that makes a create names its kind where it makes the call.
type CreateKind string

const (
	CreateTeam             CreateKind = "team"
	CreateSchedule         CreateKind = "schedule"
	CreateScheduleRotation CreateKind = "schedule_rotation"
	CreateScheduleOverride CreateKind = "schedule_override"
	CreateEscalationPolicy CreateKind = "escalation_policy"
	CreateContact          CreateKind = "contact"
	CreateNotificationRule CreateKind = "notification_rule"
	CreateService          CreateKind = "service"
)

// createFamilies lists the kinds that may be sent, each with the family of
// the API that creates it. A kind missing from it is unknown.
var createFamilies = map[CreateKind]Family{
	CreateTeam:             Site,
	CreateSchedule:         JSMOps,
	CreateScheduleRotation: JSMOps,
	CreateScheduleOverride: JSMOps,
	CreateEscalationPolicy: JSMOps,
	CreateContact:          JSMOps,
	CreateNotificationRule: JSMOps,
	CreateService:          Site,
}

// checkCreate reports why r may not carry its create kind. The receiving
// API counts the requests that carry one, so a kind on anything but the
// create it names would be counted as a create that was never made.
func (r Request) checkCreate() error {
	if r.Create == "" {
		return nil
	}
	family, ok := createFamilies[r.Create]
	switch {
	case !ok:
		return fmt.Errorf("unknown create kind %q", r.Create)
	case family != r.Family:
		return fmt.Errorf("a %s is not created through %s", r.Create, r.Family)
	case r.method() != MethodPost || r.Idempotent:
		// An idempotent POST is a read or a replacement, and is sent again
		// after any failure: each attempt that was answered would count.
		return fmt.Errorf("a %s is created with a POST that is not marked idempotent", r.Create)
	}
	return nil
}
