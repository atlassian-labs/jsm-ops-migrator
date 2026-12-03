package review

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
)

// ErrAcceptance means an acceptance file does not accept the plan it is
// given with: it is for another version, or it does not accept each warning
// exactly once, with a reason.
var ErrAcceptance = errors.New("the acceptance file does not accept this plan")

// ErrMissingReasons means the file matches the plan and all its warning IDs.
// The operator can complete the blank reasons without rebuilding the file.
var ErrMissingReasons = fmt.Errorf("%w: accepted without a reason", ErrAcceptance)

// Acceptance is the file a non-interactive apply reads instead of asking: the
// plan version it is for, and a reason for each of that version's warnings.
type Acceptance struct {
	PlanVersion int        `yaml:"plan_version"`
	PlanHash    string     `yaml:"plan_hash"`
	Warnings    []Accepted `yaml:"warnings"`
}

// Accepted is one warning accepted, with why.
type Accepted struct {
	ID     string `yaml:"id" json:"id"`
	Reason string `yaml:"reason" json:"reason"`
}

// ParseAcceptance reads an acceptance file. An unknown key is an error, so a
// typo never leaves a warning unaccepted without a word, and so is a second
// YAML document, which would otherwise be ignored.
func ParseAcceptance(data []byte) (Acceptance, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var a Acceptance
	if err := dec.Decode(&a); err != nil {
		if errors.Is(err, io.EOF) {
			return Acceptance{}, fmt.Errorf("%w: the file is empty", ErrAcceptance)
		}
		// YAML quotes the value or key it could not read, which can hold
		// anything: an escape sequence would reach the terminal.
		return Acceptance{}, fmt.Errorf("%w: %s", ErrAcceptance, messages.OneLine(err.Error()))
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return Acceptance{}, fmt.Errorf("%w: the file holds more than one YAML document", ErrAcceptance)
	}
	return a, nil
}

// maxListed keeps an error readable when a file misses thousands of warnings.
const maxListed = 10

// blanks are characters Unicode counts as letters or symbols that render as
// nothing: the Hangul fillers and the blank Braille pattern.
var blanks = map[rune]bool{0x115F: true, 0x1160: true, 0x3164: true, 0xFFA0: true, 0x2800: true}

// IsReason reports whether s can be the reason a warning is accepted with,
// so the confirmation prompt refuses what Accept would.
func IsReason(s string) bool { return visible(s) }

// visible reports whether a reason shows as something in the confirmation
// record: a reason of spaces, control, format or blank characters is no
// reason.
func visible(s string) bool {
	for _, r := range messages.OneLine(s) {
		if !blanks[r] && (unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)) {
			return true
		}
	}
	return false
}

// Accept checks a against the plan whose plan.json has the given hash, and
// returns the accepted warnings in the plan's order. Every warning must be
// accepted, once and with a reason, and nothing else: there is no wildcard,
// so each warning is a decision someone made.
func (a Acceptance) Accept(p Plan, hash string) ([]Accepted, error) {
	problems := a.otherPlan(p, hash)
	kept, unknown, twice := a.sorted(p)
	given := map[string]Accepted{}
	var noReason []string
	for _, w := range kept {
		if !visible(w.Reason) {
			noReason = append(noReason, w.ID)
		}
		given[w.ID] = w
	}
	var missing []string
	var out []Accepted
	for _, m := range p.Messages {
		if m.Class != messages.Warning {
			continue
		}
		if w, ok := given[m.ID()]; ok {
			out = append(out, w)
		} else {
			missing = append(missing, m.ID())
		}
	}
	problems = wrong(problems, idList{"not accepted", missing}, idList{"not a warning of this plan", unknown}, idList{"accepted twice", twice})
	if len(problems) > 0 {
		if len(noReason) > 0 {
			problems = append(problems, "accepted without a reason: "+listIDs(noReason))
		}
		return nil, fmt.Errorf("%w: %s", ErrAcceptance, strings.Join(problems, "; "))
	}
	if len(noReason) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrMissingReasons, listIDs(noReason))
	}
	return out, nil
}

// otherPlan says what makes a a file for another plan than p, whose
// plan.json has the given hash.
func (a Acceptance) otherPlan(p Plan, hash string) []string {
	var problems []string
	if a.PlanVersion != p.Version {
		problems = append(problems, fmt.Sprintf("it is for plan v%d, not v%d", a.PlanVersion, p.Version))
	}
	if a.PlanHash != hash {
		problems = append(problems, "its plan_hash is not the hash of this plan's plan.json")
	}
	return problems
}

// sorted reads a's entries against the warnings p raises: kept are those
// for one of them, the first for each in the file's order, unknown the IDs
// of those for none of them, and twice the IDs given again.
func (a Acceptance) sorted(p Plan) (kept []Accepted, unknown, twice []string) {
	warnings := map[string]bool{}
	for _, m := range p.Messages {
		if m.Class == messages.Warning {
			warnings[m.ID()] = true
		}
	}
	seen := map[string]bool{}
	for _, w := range a.Warnings {
		switch {
		case !warnings[w.ID]:
			unknown = append(unknown, w.ID)
		case seen[w.ID]:
			twice = append(twice, w.ID)
		default:
			seen[w.ID] = true
			kept = append(kept, w)
		}
	}
	return kept, unknown, twice
}

// idList is a list of warning IDs with what is wrong with them.
type idList struct {
	what string
	ids  []string
}

// wrong adds to problems what is wrong with each list that has an ID.
func wrong(problems []string, lists ...idList) []string {
	for _, l := range lists {
		if len(l.ids) > 0 {
			problems = append(problems, l.what+": "+listIDs(l.ids))
		}
	}
	return problems
}

// listIDs names up to maxListed IDs, each quoted: an ID from the file can
// hold anything, including a control character that would reach the
// terminal with the error.
func listIDs(ids []string) string {
	shown := ids[:min(len(ids), maxListed)]
	quoted := make([]string, len(shown))
	for i, id := range shown {
		quoted[i] = quote(id)
	}
	out := strings.Join(quoted, ", ")
	if len(ids) > maxListed {
		out += fmt.Sprintf(" and %d more", len(ids)-maxListed)
	}
	return out
}

// AcceptanceTemplate is an acceptance file for p with every warning listed
// and every reason empty, for the operator to fill in. Each warning's text is
// a comment above it.
func AcceptanceTemplate(p Plan, hash string) []byte { return AcceptanceFile(p, hash, nil) }

// AcceptanceFile is an acceptance file for p with every warning listed,
// each with the reason reasons holds for its ID, and empty without one for
// the operator to fill in. Each warning's text is a comment above it. A
// reason is written as it is given: the caller cleans what a person typed
// (messages.CleanWith), as apply does before it records one.
func AcceptanceFile(p Plan, hash string, reasons map[string]string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Acceptance file for plan v%d. Give a reason for every warning, then run:\n", p.Version)
	fmt.Fprintf(&b, "#   jsm-ops-migrator apply --version %d\n", p.Version)
	b.WriteString("# It accepts only this plan version: a new version needs a new file.\n")
	for _, r := range p.Reads {
		if r.Valid(r.Side) {
			if r.Side == JSM {
				fmt.Fprintf(&b, "# JSM cloud ID %s, organization %s\n", quote(r.ID), quote(r.OrgID))
			} else {
				fmt.Fprintf(&b, "# PagerDuty account %s\n", quote(r.ID))
			}
		}
	}
	fmt.Fprintf(&b, "plan_version: %d\n", p.Version)
	fmt.Fprintf(&b, "plan_hash: %s\n", strconv.Quote(hash))
	var warnings []messages.Message
	for _, m := range p.Messages {
		if m.Class == messages.Warning {
			warnings = append(warnings, m)
		}
	}
	if len(warnings) == 0 {
		b.WriteString("warnings: []\n")
		return []byte(b.String())
	}
	b.WriteString("warnings:\n")
	for _, m := range warnings {
		fmt.Fprintf(&b, "  # %s\n", messages.Clean(m.Text))
		// A YAML double-quoted string takes Go's escapes, so any ID and any
		// reason read back as they were.
		fmt.Fprintf(&b, "  - id: %s\n    reason: %s\n", strconv.Quote(m.ID()), strconv.Quote(reasons[m.ID()]))
	}
	return []byte(b.String())
}

// Reasons are the reasons a holds for warnings of p, by their ID: those a
// file for exactly this plan, whose plan.json has the given hash, gives a
// warning p raises. They are what a review shows as accepted before apply
// checks the file whole, so a file that apply refuses whatever reasons it
// is completed with holds none: one for another plan, one with an entry for
// what is no warning of p, and one with two entries for a warning. The
// error says which, as Accept does. A warning the file leaves out or gives
// no reason is one still to accept, and no error.
func (a Acceptance) Reasons(p Plan, hash string) (map[string]string, error) {
	kept, unknown, twice := a.sorted(p)
	problems := wrong(a.otherPlan(p, hash), idList{"not a warning of this plan", unknown}, idList{"accepted twice", twice})
	if len(problems) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrAcceptance, strings.Join(problems, "; "))
	}
	reasons := map[string]string{}
	for _, w := range kept {
		if visible(w.Reason) {
			reasons[w.ID] = w.Reason
		}
	}
	return reasons, nil
}
