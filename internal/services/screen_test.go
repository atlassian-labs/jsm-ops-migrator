package services

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// escapedRe is a character as JSON and a quoted text write it when they do
// not write it as it is.
var escapedRe = regexp.MustCompile(`\\u[0-9a-fA-F]{4}|\\U[0-9a-fA-F]{8}|\\x[0-9a-fA-F]{2}`)

// digitsIn is every digit of raw as an ASCII digit, and nothing else, so
// that a number is found however it is grouped, written or escaped. An
// escape is read as its character first: left as it is, the digits of
// "\u00a0" would stand between two groups of a number. The digits it knows
// are the ones this test writes numbers in, by their own zeros, not by the
// code under test.
func digitsIn(raw []byte) string {
	text := escapedRe.ReplaceAllStringFunc(string(raw), func(escape string) string {
		code, err := strconv.ParseUint(escape[2:], 16, 32)
		if err != nil {
			return escape
		}
		return string(rune(code))
	})
	var b strings.Builder
	for _, r := range text {
		for _, zero := range []rune{'0', 0xFF10, 0x0660} {
			if r >= zero && r <= zero+9 {
				b.WriteRune('0' + r - zero)
			}
		}
	}
	return b.String()
}

// kept is everything the workspace keeps and the site receives, by the name
// of where it is: every file under artifacts, the payload of every object of
// both reads, and the input of every create the site was sent.
func (m *migration) kept() map[string][]byte {
	m.t.Helper()
	ctx := context.Background()
	out := map[string][]byte{}
	root := m.engine.Workspace.ArtifactsDir()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		out["file "+filepath.ToSlash(rel)] = data
		return err
	})
	if err != nil {
		m.t.Fatal(err)
	}
	for _, side := range []review.Side{review.PagerDuty, review.JSM} {
		snapshot, err := m.engine.LatestRead(ctx, side)
		if err != nil || snapshot == nil {
			m.t.Fatalf("the %s read: %v", side, err)
		}
		listed := 0
		for _, kind := range []string{kindService, kindOpsTeam, kindNotRead, kindFields, kindFieldsUnread, kindFieldsNote} {
			objects, err := snapshot.List(ctx, "services", kind)
			if err != nil {
				m.t.Fatal(err)
			}
			for _, o := range objects {
				out[fmt.Sprintf("snapshot %s %s %s", side, kind, o.ID)] = o.Payload
			}
			listed += len(objects)
		}
		// A kind this list does not know would go unsearched.
		var all int
		if err := m.engine.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM snapshot_objects WHERE read_id = ?`, snapshot.ID()).Scan(&all); err != nil || all != listed {
			m.t.Fatalf("the %s read has %d objects, of which %d were listed: %v", side, all, listed, err)
		}
	}
	for i, input := range m.site.inputs {
		out[fmt.Sprintf("create %d", i)] = input
	}
	return out
}

// holding are the places of kept that hold digits, in order.
func holding(kept map[string][]byte, digits string) []string {
	var out []string
	for place, raw := range kept {
		if strings.Contains(digitsIn(raw), digits) {
			out = append(out, place)
		}
	}
	slices.Sort(out)
	return out
}

// A phone number in a name, a description, a team's name or a custom field
// value must reach nothing the workspace keeps and nothing JSM is sent, in
// whatever characters it is written. The files are searched as the bytes
// they are, not as the plan decodes them.
func TestNoPhoneNumberReachesTheReviewFilesTheSnapshotsOrJSM(t *testing.T) {
	// Each writes the number (415) 555-01 and two more digits its own way.
	writings := []struct {
		name  string
		write func(last string) string
	}{
		{"in ASCII", func(last string) string { return "(415) 555-01" + last }},
		{"with a no-break space", func(last string) string { return "(415)\u00a0555-01" + last }},
		{"with non-breaking hyphens", func(last string) string { return "415\u2011555\u201101" + last }},
		{"with en dashes", func(last string) string { return "415\u2013555\u201301" + last }},
		{"in fullwidth characters", func(last string) string { return fullwidth("(415)555-01" + last) }},
		{"in Arabic-Indic digits", func(last string) string { return withDigits('\u0660', "415-555-01"+last) }},
		{"over a line break", func(last string) string { return "(415)\n555-01" + last }},
		{"with a country code and no-break spaces", func(last string) string { return "+1\u00a0415\u00a0555\u00a001" + last }},
	}
	places := []string{"a service name", "a description", "a team summary", "a custom field value"}

	m := newMigration(t)
	services := []any{
		// The control: a text with digits that is no number, and must be found.
		map[string]any{"id": "PCONTROL", "name": "Ledger", "description": "Runbook page 9080706050.", "status": "active", "incident_urgency_rule": high},
	}
	// Values no pattern knows for what they are: only the fields' names say
	// it, in the plural where a field holds several.
	secrets := []string{
		"fedcba9876543210fedcba9876543210", "hunter2hunter2",
		"0123456789abcdef0123456789abcdef", "89abcdef0123456789abcdef01234567", "4155550190", "4155550191",
	}
	m.f.fieldsOf("PCONTROL",
		field("routing_key", "Routing key", secrets[0]), field("admin_password", "Admin password", secrets[1]),
		field("routing_keys", "Routing keys", []any{secrets[2], secrets[3]}), field("phones", "Phones", []any{secrets[4], secrets[5]}),
	)
	// needles are the digits of each number, by where and how it is written.
	needles := map[string]string{}
	var named, described []string
	for i, w := range writings {
		number := func(place int) string {
			last := strconv.Itoa(10 + len(places)*i + place)
			text := w.write(last)
			needle := "41555501" + last
			needles[places[place]+" "+w.name] = needle
			// The search must find the number as it is written here, and as
			// JSON and a quoted text would hold it.
			for _, form := range []string{text, strconv.Quote(text), strconv.QuoteToASCII(text)} {
				if !strings.Contains(digitsIn([]byte(form)), needle) {
					t.Fatalf("the search does not find a number written %s", w.name)
				}
			}
			if i > 0 && !strings.ContainsFunc(text, func(r rune) bool { return r > '~' || r == '\n' }) {
				t.Fatalf("the number written %s is plain ASCII", w.name)
			}
			return text
		}
		byName, byRest := fmt.Sprintf("PNAME%d", i), fmt.Sprintf("PREST%d", i)
		services = append(services,
			map[string]any{"id": byName, "name": "Hotline " + number(0), "status": "active", "incident_urgency_rule": high},
			map[string]any{"id": byRest, "name": "Service " + byRest, "description": "Page the lead at " + number(1) + " at night.", "status": "active",
				"incident_urgency_rule": high, "teams": []any{map[string]string{"id": "PT1", "summary": "Payments " + number(2)}}},
		)
		m.f.fieldsOf(byName)
		m.f.fieldsOf(byRest, field("lead", "Lead", number(3)))
		named, described = append(named, "services/"+byName), append(described, "services/"+byRest)
	}
	// A run of digits that only its label makes a number, in plain ASCII.
	services = append(services, map[string]any{"id": "PSAID", "name": "Service PSAID", "description": "Phone number 4155550142",
		"status": "active", "incident_urgency_rule": high})
	m.f.fieldsOf("PSAID")
	needles["a description, after its label"] = "4155550142"
	m.pagerDuty(services...)
	// The site has a number in a service's name too, which the JSM read keeps.
	m.site.services = append(m.site.services, &siteEntry{id: serviceARI(7), name: "Hotline 415\u2011555\u20110199"})
	needles["the name of a JSM service"] = "4155550199"

	v := m.plan()
	codesOf := func(item string) (out []string) {
		for _, msg := range v.Plan.Messages {
			if msg.Item == item {
				out = append(out, string(msg.Class)+" "+msg.Code)
			}
		}
		return out
	}
	// What the plan makes of them: a name that is withheld is for the
	// operator, and a service is created without the description it had.
	for _, key := range named {
		if got := codesOf(key); !slices.Equal(got, []string{"manual_task name_withheld"}) {
			t.Errorf("%s: %v", key, got)
		}
	}
	for _, key := range described {
		if got := codesOf(key); !slices.Equal(got, []string{"information custom_fields_not_migrated", "manual_task description_withheld"}) {
			t.Errorf("%s: %v", key, got)
		}
	}
	if got := codesOf("services/PSAID"); !slices.Equal(got, []string{"manual_task description_withheld"}) {
		t.Errorf("services/PSAID: %v", got)
	}
	if v.Blockers != 0 {
		t.Fatalf("the plan has %d blockers", v.Blockers)
	}
	m.apply(v)
	// The control, one service for each writing and the one with the label,
	// none with a number.
	if got, want := len(m.site.inputs), 2+len(writings); got != want {
		t.Errorf("%d creates were sent, want %d", got, want)
	}
	for i, input := range m.site.inputs {
		if i > 0 && strings.Contains(string(input), `"description"`) {
			t.Errorf("create %d was sent with a description", i)
		}
	}

	kept := m.kept()
	for where, needle := range needles {
		if places := holding(kept, needle); len(places) != 0 {
			t.Errorf("the number in %s is held by %v", where, places)
		}
	}
	for i, secret := range secrets {
		for place, raw := range kept {
			if bytes.Contains(raw, []byte(secret)) {
				t.Errorf("the value of the control's custom field %d is held by %s", i, place)
			}
		}
	}
	// The search finds what is there, in each kind of place it looks in.
	control := holding(kept, "9080706050")
	for _, want := range []string{"create 0", "file " + filepath.ToSlash(filepath.Join(v.Dir, "plan.json")), "snapshot pagerduty service PCONTROL"} {
		if !slices.Contains(control, want) {
			t.Errorf("the search does not find the control in %s: it is held by %v", want, control)
		}
	}
}
