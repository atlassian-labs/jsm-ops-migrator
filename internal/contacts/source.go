package contacts

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
)

type contact struct {
	ID     string
	Method string
	Match  string `json:",omitempty"`
	Skip   string `json:",omitempty"`
}
type rule struct {
	ID        string
	ContactID string
	Kind      string
	Minutes   int
}
type sourceInventory struct {
	Contacts          []contact
	Rules             []rule
	HighOnly          bool
	StatusUnavailable bool
}
type pdContact struct {
	ID, Type, Address string
	CountryCode       int `json:"country_code"`
	Blacklisted       bool
}
type pdRule struct {
	ID, Type, Urgency string
	Delay             *int                `json:"start_delay_in_minutes"`
	Advance           *int                `json:"notify_advance_in_minutes"`
	Event             string              `json:"handoff_type"`
	Contact           struct{ ID string } `json:"contact_method"`
}

func safeReadError(operation string, err error) error {
	var resp *httperr.Error
	if errors.As(err, &resp) && resp.Status != 0 {
		// Wrap only the HTTP layer's classification. Its cause and response
		// body may contain the private destination or device label.
		if resp.Kind != nil {
			return fmt.Errorf("could not read %s (HTTP %d): %w", operation, resp.Status, resp.Kind)
		}
		return fmt.Errorf("could not read %s (HTTP %d)", operation, resp.Status)
	}
	return fmt.Errorf("could not read %s; check the connection and response format", operation)
}

func (s *Step) readSource(ctx context.Context, u identity) (*sourceInventory, error) {
	if !safeSegment(u.source) {
		return nil, errors.New("invalid PagerDuty user ID")
	}
	path := "/users/" + u.source + "/"
	contacts, err := readList[pdContact](ctx, s.pd, path+"contact_methods", nil, "contact_methods")
	if err != nil {
		return nil, err
	}
	alerts, err := readList[pdRule](ctx, s.pd, path+"notification_rules", url.Values{"urgency": {"all"}}, "notification_rules")
	out := &sourceInventory{}
	if errors.Is(err, httperr.ErrNotInPlan) {
		out.HighOnly = true
		alerts, err = readList[pdRule](ctx, s.pd, path+"notification_rules", nil, "notification_rules")
	}
	if err != nil {
		return nil, err
	}
	handoffs, err := readList[pdRule](ctx, s.pd, path+"oncall_handoff_notification_rules", nil, "oncall_handoff_notification_rules")
	if err != nil {
		return nil, err
	}
	status, err := readList[pdRule](ctx, s.pd, path+"status_update_notification_rules", nil, "status_update_notification_rules")
	if errors.Is(err, httperr.ErrNotInPlan) {
		out.StatusUnavailable = true
	} else if err != nil {
		return nil, err
	}
	for _, r := range status {
		if !safeSegment(r.ID) {
			return nil, errors.New("missing or invalid PagerDuty status-update rule ID")
		}
		out.Rules = append(out.Rules, rule{ID: r.ID, Kind: "status-update"})
	}
	for _, raw := range contacts {
		if !safeSegment(raw.ID) {
			return nil, errors.New("missing or invalid PagerDuty contact ID")
		}
		c, _ := s.decodeContact(u.source, raw)
		out.Contacts = append(out.Contacts, c)
	}
	slices.SortFunc(out.Contacts, func(a, b contact) int { return strings.Compare(a.ID, b.ID) })
	for i := 1; i < len(out.Contacts); i++ {
		if out.Contacts[i].ID == out.Contacts[i-1].ID {
			return nil, errors.New("duplicate PagerDuty contact ID")
		}
	}
	appendRule := func(raw pdRule, kind string, minutes *int) error {
		if !safeSegment(raw.ID) || !safeSegment(raw.Contact.ID) || minutes == nil || *minutes < 0 {
			return errors.New("incomplete PagerDuty notification rule")
		}
		out.Rules = append(out.Rules, rule{raw.ID, raw.Contact.ID, kind, *minutes})
		return nil
	}
	for _, r := range alerts {
		kind := r.Urgency
		if out.HighOnly && kind == "" {
			kind = "high"
		}
		if r.Type != "assignment_notification_rule" || kind != "high" && kind != "low" {
			kind = "unsupported-alert"
		}
		if err := appendRule(r, kind, r.Delay); err != nil {
			return nil, err
		}
	}
	for _, r := range handoffs {
		kind := r.Event
		if kind != "oncall" && kind != "offcall" && kind != "both" {
			kind = "unsupported-handoff"
		}
		if err := appendRule(r, kind, r.Advance); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out.Rules, func(a, b rule) int {
		if n := strings.Compare(a.Kind, b.Kind); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	for i := 1; i < len(out.Rules); i++ {
		prev, current := out.Rules[i-1], out.Rules[i]
		if prev.Kind == current.Kind && prev.ID == current.ID {
			return nil, errors.New("duplicate PagerDuty notification rule ID for the same kind")
		}
	}
	return out, nil
}

var (
	digits     = regexp.MustCompile(`^[0-9]+$`)
	phone      = regexp.MustCompile(`^[0-9 ()/.-]+$`)
	formatting = strings.NewReplacer(" ", "", "(", "", ")", "", "/", "", ".", "", "-", "")
)

// Compare source and target destinations without keeping their values. The
// workspace key and user scope prevent guessing a number or linking users.
func (s *Step) match(user, method, address string) string {
	hash := s.store.Cipher().Fingerprint("contact/"+user+"/"+method, []byte(address))
	return hex.EncodeToString(hash[:])
}
func phoneKey(country, number string) string {
	if len(country) < 1 || len(country) > 4 || !digits.MatchString(country) || !phone.MatchString(number) {
		return ""
	}
	n := formatting.Replace(number)
	if n == "" {
		return ""
	}
	return country + "-" + n
}

func (s *Step) decodeContact(uid string, raw pdContact) (contact, string) {
	c := contact{ID: raw.ID}
	var value string
	switch raw.Type {
	case "email_contact_method":
		c.Method = "email"
		addr, err := mail.ParseAddress(raw.Address)
		if err == nil && addr.Address == raw.Address && !strings.Contains(raw.Address, "*") {
			value = strings.ToLower(raw.Address)
			_, domain, _ := strings.Cut(value, "@")
			if domain == "opsgenie.net" || strings.HasSuffix(domain, ".opsgenie.net") {
				c.Skip = "JSM rejects Opsgenie integration addresses as personal contacts."
			}
		}
	case "phone_contact_method", "sms_contact_method":
		c.Method = "sms"
		if raw.Type == "phone_contact_method" {
			c.Method = "voice"
		}
		if raw.CountryCode > 0 {
			value = phoneKey(fmt.Sprint(raw.CountryCode), raw.Address)
		}
	case "push_notification_contact_method":
		c.Method = "push"
		c.Skip = "Device-bound. After installing the mobile app, add a push step to the High urgency rule if it was migrated."
	case "whatsapp_contact_method":
		c.Method = "WhatsApp"
		c.Skip = "No equivalent JSM contact method."
	default:
		c.Method = "unknown"
		c.Skip = "Unsupported PagerDuty contact method."
	}
	switch {
	case raw.Blacklisted:
		c.Skip = "Blacklisted in PagerDuty."
	case c.Skip != "":
	case value == "":
		c.Skip = "Destination is missing, masked or unsupported; review it in PagerDuty."
	default:
		c.Match = s.match(uid, c.Method, value)
	}
	return c, value
}
