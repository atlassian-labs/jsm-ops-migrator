package services

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// The custom fields of PagerDuty services are not migrated: a JSM service
// takes no attribute of the customer's own through this API. Their values
// are read all the same, so the plan lists what each service loses.
const (
	// kindFields are the custom field values of a PagerDuty service, by the
	// service's ID.
	kindFields = "custom_fields"
	// kindFieldsUnread is why the values of a service could not be read, by
	// the service's ID, for the plan to say on that service's item.
	kindFieldsUnread = "custom_fields_unread"
	// kindFieldsNote says, under noteID, why the read has no values at all
	// or stopped asking for them. The plan says that once, not on every
	// item.
	kindFieldsNote = "custom_fields_note"
	noteID         = "pagerduty"
)

// fieldsNotMigrated is the code of the message that lists a service's
// values.
const fieldsNotMigrated = "custom_fields_not_migrated"

// maxFieldValue is longer than any value PagerDuty documents: a text has at
// most 200 characters and a list ten of them, which are 2,018 once joined.
// So the cut only keeps a report readable when an answer breaks these
// bounds.
const maxFieldValue = 2100

// maxFieldFailures is how many calls can fail one after another before the
// read stops asking. Each failed call has had the client's retries, so on an
// account of thousands of services a PagerDuty that answers none would hold
// the read up for hours, to list nothing.
const maxFieldFailures = 5

// errNoPath is a service whose ID cannot be part of a path, so no call is
// made for it.
var errNoPath = errors.New("the service's ID cannot be part of a path")

// fieldValue is one custom field value of a service, as the snapshot keeps
// it.
type fieldValue struct {
	// Name is the field's display name, or its name when it has none that
	// can be stored. It is empty when neither can be.
	Name string `json:"name,omitempty"`
	// Value is the value as text. It is empty with Withheld when the value
	// holds sensitive data, and with ByName as well when it is the field's
	// name that says so.
	Value    string `json:"value,omitempty"`
	Withheld bool   `json:"withheld,omitempty"`
	ByName   bool   `json:"by_name,omitempty"`
}

// readFields reads the custom field values of the services. An account
// that defines no custom field costs one call. Every other account costs one
// call for each service, which is the only way PagerDuty gives the values.
//
// The values only go into the report, so a failure here never makes the
// read of the services incomplete: the plan says that it could not list
// them.
func (s Step) readFields(ctx context.Context, w *discover.Writer, services []string) error {
	if len(services) == 0 {
		return nil
	}
	var defined struct {
		Fields []json.RawMessage `json:"fields"`
	}
	if err := s.PD.Get(ctx, "/services/custom_fields", nil, &defined); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, httperr.ErrNotInPlan) {
			// The account's plan has no custom fields, so there are no values.
			return nil
		}
		return w.Put(kindFieldsNote, noteID, fmt.Sprintf(
			"PagerDuty did not give the account's service custom fields (%s), so the plan lists no values. Look them up in PagerDuty, or run plan again.", cause(err)))
	}
	if len(defined.Fields) == 0 {
		return nil
	}
	// unread are the services whose values could not be read, and why.
	type failure struct{ service, why string }
	var unread []failure
	failing, notAsked := 0, 0
	for i, id := range services {
		values, err := s.fieldValues(ctx, id)
		if err == nil {
			failing = 0
			if len(values) > 0 {
				if err := w.Put(kindFields, id, values); err != nil {
					return err
				}
			}
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		unread = append(unread, failure{id, cause(err)})
		if errors.Is(err, errNoPath) {
			continue
		}
		// Whatever failed this many calls most likely fails the next, and a
		// key PagerDuty rejects fails every call after this one.
		if failing++; failing == maxFieldFailures || errors.Is(err, httperr.ErrUnauthorized) {
			notAsked = len(services) - i - 1
			break
		}
	}
	switch {
	case len(unread) == 0:
		return nil
	case notAsked > 0 || len(unread) == len(services):
		// Said on each item, this would be the same message thousands of times.
		return w.Put(kindFieldsNote, noteID, notListed(len(services), len(unread), notAsked, unread[len(unread)-1].why))
	}
	for _, f := range unread {
		if err := w.Put(kindFieldsUnread, f.service, f.why); err != nil {
			return err
		}
	}
	return nil
}

// notListed is the note of a read that got the values of no service, or
// that stopped asking: PagerDuty gave none for failed of the services, the
// last time for the reason why, and notAsked more were not asked. The
// reason is not called an answer: one of the reasons is that none came.
func notListed(services, failed, notAsked int, why string) string {
	text := fmt.Sprintf("PagerDuty did not give the custom field values of %d of the %d services (most recently: %s)", failed, services, why)
	if notAsked > 0 {
		text += fmt.Sprintf(", so the read stopped asking and left %d more unasked", notAsked)
	}
	if failed+notAsked == services {
		return text + ". The plan lists no values. Look them up in PagerDuty, or run plan again."
	}
	return text + ". The plan lists the values of the other services only, and a service without a message about its custom fields can be one that was not read. " +
		"Look the values up in PagerDuty, or run plan again."
}

// fieldValues reads the custom field values of one service, by name: the
// text of a message is part of what makes a plan a new version, so the same
// values must always give the same text, in whatever order PagerDuty lists
// them.
func (s Step) fieldValues(ctx context.Context, service string) ([]fieldValue, error) {
	if strings.ContainsAny(service, "/?#%\\") {
		return nil, errNoPath
	}
	var answer struct {
		Fields []struct {
			Name        string          `json:"name"`
			DisplayName string          `json:"display_name"`
			Value       json.RawMessage `json:"value"`
		} `json:"custom_fields"`
	}
	if err := s.PD.Get(ctx, "/services/"+service+"/custom_fields/values", nil, &answer); err != nil {
		return nil, err
	}
	var values []fieldValue
	for _, f := range answer.Fields {
		text, set := valueText(f.Value)
		if !set {
			continue
		}
		v := fieldValue{Name: fieldName(f.DisplayName)}
		if v.Name == "" {
			v.Name = fieldName(f.Name)
		}
		// The whole value is screened, and only then cut: a cut can leave
		// the first digits of a number, which no longer look like one.
		var ok bool
		switch v.Value, ok = storable(text); {
		case !ok:
			v.Withheld = true
		case namedSensitive(f.Value, text, f.Name, f.DisplayName):
			v.Value, v.Withheld, v.ByName = "", true, true
		case len([]rune(text)) > maxFieldValue:
			// The cut text is screened once more: where the cut falls, digits
			// can look like a number that the whole value did not hold.
			if v.Value, ok = storable(string([]rune(text)[:maxFieldValue]) + "…"); !ok {
				v.Withheld = true
			}
		}
		values = append(values, v)
	}
	slices.SortStableFunc(values, func(a, b fieldValue) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Value, b.Value))
	})
	return values, nil
}

// fieldName is a field's name as the snapshot keeps it, or empty when it
// cannot keep it. A ':' or '=' at its end is left out: followed by a value
// in a message, it makes the name the key of a pair for the redactor of the
// review files, which then takes the value out (messages.Clean).
func fieldName(name string) string {
	name = strings.TrimRightFunc(name, func(r rune) bool { return r == ':' || r == '=' || unicode.IsSpace(r) })
	name, _ = storable(strings.TrimSpace(name))
	return name
}

// namedSensitive reports whether one of a field's names says that its value
// is a credential or contact data, whatever the value looks like: a routing
// key under "Routing key" has no form a pattern could know.
//
// The rule is the workspace's own for a value under a key (underKey). A
// name is several words, and any of them, alone or with the ones after it,
// can be such a key, as in "On-call phone" and "pd_routing_key". The lone
// word "to" is left out: in a name it says nothing about the value, as in
// "Link to runbook". A phone word makes the field a contact's, whose value
// counts when it looks like an address: an email address, or seven digits
// or more, which is the rule's own test under the key "to". A boolean is
// never withheld: "Has password" says what the service has, not what the
// password is.
//
// The rule knows a key in the singular, and a field of several values is
// named in the plural, as "Routing keys" is. So each word and each run of
// words is tried without the ending of a plural as well (singulars).
func namedSensitive(raw json.RawMessage, value string, names ...string) bool {
	if answer := strings.TrimSpace(string(raw)); answer == "true" || answer == "false" {
		return false
	}
	for _, name := range names {
		words := strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		for i, word := range words {
			if slices.ContainsFunc(singulars(word), phoneWordRe.MatchString) && underKey("to", value) {
				return true
			}
			for j := i + 1; j <= len(words); j++ {
				for _, key := range singulars(strings.Join(words[i:j], "_")) {
					if !strings.EqualFold(key, "to") && underKey(key, value) {
						return true
					}
				}
			}
		}
	}
	return false
}

// singulars is name, and name without the s or the es that ends a plural:
// "keys" is also "key", and "addresses" also "address". What that leaves of
// a word that is no plural, as "statu" of "status", is no word the rule
// knows.
func singulars(name string) []string {
	out := []string{name}
	for _, ending := range []string{"s", "es"} {
		if cut := len(name) - len(ending); cut > 0 && strings.EqualFold(name[cut:], ending) {
			out = append(out, name[:cut])
		}
	}
	return out
}

// underKey reports whether the snapshot would refuse value under key.
func underKey(key, value string) bool {
	pair, err := json.Marshal(map[string]string{key: value})
	return err != nil || review.ScreenPayload(pair) != nil
}

// cause says how a read failed without quoting what the API answered, which
// a snapshot must not hold. A status of success is no cause: the call then
// failed on an answer that could not be read.
func cause(err error) string {
	var resp *httperr.Error
	switch {
	case errors.Is(err, errNoPath):
		return "its ID cannot be part of a request"
	case errors.As(err, &resp) && resp.Status != 0 && resp.Status/100 != 2:
		return fmt.Sprintf("HTTP %d", resp.Status)
	}
	return "no answer that could be read"
}

// valueText is a custom field's value as a report shows it: a text as it
// is, a list as its values, and anything else as PagerDuty wrote it. set is
// false for a field without a value.
func valueText(raw json.RawMessage) (text string, set bool) {
	var one string
	var many []json.RawMessage
	switch trimmed := strings.TrimSpace(string(raw)); {
	case trimmed == "" || trimmed == "null":
		return "", false
	case json.Unmarshal(raw, &one) == nil:
		text = one
	case json.Unmarshal(raw, &many) == nil:
		parts := make([]string, 0, len(many))
		for _, m := range many {
			if part, ok := valueText(m); ok {
				parts = append(parts, part)
			}
		}
		text = strings.Join(parts, ", ")
	default:
		text = trimmed
	}
	return text, text != ""
}

// fieldsNote is why a read has no custom field values at all or stopped
// asking for them, or empty when it did neither.
func fieldsNote(ctx context.Context, pagerDuty *discover.Snapshot) (string, error) {
	var note string
	_, err := pagerDuty.Get(ctx, Step{}.Name(), kindFieldsNote, noteID, &note)
	return note, err
}

// listFields is the message that lists the custom field values of a
// service.
//
// The redactor of the review files reads "name: value" as a key and its
// value, and takes out the value of a key such as "Address", or of the word
// before the list (messages.Clean). So no colon and no equals sign stands
// between a name and its value or before the list, and both are quoted as an
// error quotes what it names. A text the redactor would cut out of the
// sentence all the same is said to be withheld instead (listedField).
func listFields(fields []fieldValue) string {
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = listedField(f)
	}
	return "The service's custom fields are not migrated. In PagerDuty, " + strings.Join(parts, "; ") + "."
}

// listedField is what the list says of one field: its name and its value, or
// that the value is withheld, and in place of a name that cannot be shown
// that the field has none.
//
// A name and a value that are harmless alone can still make a pair in the
// sentence. A value that ends in "phone:" does: the redactor takes what
// stands after it for the value of that key, and cuts it out. So each
// wording is said only when the redactor leaves it as it is (untouched).
func listedField(f fieldValue) string {
	withheld := " has a value that is withheld, because it looks like it holds a phone number or a credential"
	if f.Withheld && f.ByName {
		withheld = " has a value that is withheld, because the field's name says that it holds a credential or contact data"
	}
	name, named := quoted(f.Name)
	if f.Name == "" || !named || !untouched(name+withheld) {
		name = "a field without a name the plan can show"
	}
	if value, shown := quoted(f.Value); shown && !f.Withheld && untouched(name+" is "+value) {
		return name + " is " + value
	}
	return name + withheld
}

// untouched reports whether the redactor of the review files leaves said as
// it is in the list. It is read with what can stand after it there: the
// next field, whose quotation marks close one that said leaves open, and an
// apostrophe, which a later value can hold and which closes one as well.
func untouched(said string) bool {
	said = messages.OneLine(said + `; "'" is "'".`)
	return messages.Clean(said) == said
}

// quoted is s as a message quotes it, and whether it is shown: review.Quote
// puts a notice in place of a text that holds sensitive data.
func quoted(s string) (string, bool) {
	q := review.Quote(s)
	return q, strings.HasPrefix(q, `"`)
}

// fieldsNotRead is the message for a service whose values could not be
// read, for the reason why.
func fieldsNotRead(why string) string {
	return "The custom field values of this service could not be read (" + why + "), so the plan does not list them. Look them up in PagerDuty, or run plan again."
}

// customFields is what the note on the data that is not migrated says about
// custom fields. It says nothing where the plan lists no values, because
// the account has none, or where the read could not list them all, which
// the plan then says in a message of its own (notListed).
func (p *planner) customFields(note string) string {
	listed := slices.ContainsFunc(p.Messages, func(m messages.Message) bool { return m.Code == fieldsNotMigrated })
	if note != "" || !listed {
		return ""
	}
	return " Custom fields are not migrated either: the plan lists the values each service has in a message of its own."
}
