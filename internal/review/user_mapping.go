package review

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
)

// UserMapping is one proposed identity decision, before approval or a write.
type UserMapping struct {
	Email      string `json:"email"`
	Role       string `json:"pd_role"`
	AccountID  string `json:"account_id,omitempty"`
	SiteAccess string `json:"jsm_access,omitempty"`
	Decision   string `json:"decision"`
	// Candidates are the directory records of an email that matched more
	// than one, for the admin to choose from. They are part of the plan, so
	// a review is of exactly these records: when they change, the plan is a
	// new version, which needs a review of its own.
	Candidates []MappingCandidate `json:"candidates,omitempty"`
}

// MappingCandidate is one directory record of an ambiguous email, with what
// tells it from the others: its account, how the directory describes that
// account, and its access to JSM on the target site, empty when unknown.
type MappingCandidate struct {
	AccountID        string `json:"account_id,omitempty"`
	AccountStatus    string `json:"account_status,omitempty"`
	MembershipStatus string `json:"membership_status,omitempty"`
	Status           string `json:"status,omitempty"`
	SiteAccess       string `json:"jsm_access,omitempty"`
	// Decision is what would be proposed if this were the email's only
	// record, and Reason says why.
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// The decisions an admin records for a user.
const (
	DecisionAccept = "accept"
	DecisionDefer  = "defer"
	DecisionSkip   = "skip"
)

// MappingDecision records what the admin approved for this source user. An
// account ID is kept only for accepted mappings. The plan holds the evidence.
type MappingDecision struct {
	PagerDutyID string `json:"pd_user_id"`
	Decision    string `json:"review_decision"`
	AccountID   string `json:"account_id,omitempty"`
}

const mappingPlanKey = "plan_hash"

var mappingColumns = []string{"pd_user_id", "pd_email", "pd_role", "proposed_account_id", "target_jsm_access", "proposed_action", "reason", "review_decision"}

func (m UserMapping) canAccept(action Action) bool {
	if m.Decision == "propose_invite" {
		return m.AccountID == "" && action == Verify
	}
	return acceptable(m.AccountID, m.Decision)
}

// acceptable reports whether a proposal names an account an admin can
// accept: an active one whose access to JSM on the target site is known.
func acceptable(accountID, decision string) bool {
	return accountID != "" && (decision == "map_existing" || decision == "propose_access")
}

// Eligible reports whether the admin can choose c: it follows the rule a
// single match is accepted by.
func (c MappingCandidate) Eligible() bool { return acceptable(c.AccountID, c.Decision) }

// Acceptable are the accounts an accept can name for the item's user: the
// proposed one, which is no account at all for an invitation by email, or
// each candidate of an ambiguous email that can be chosen. It is empty when
// there is nothing to accept.
func (it Item) Acceptable() []string {
	m := it.UserMapping
	if m == nil {
		return nil
	}
	if m.canAccept(it.Action) {
		return []string{m.AccountID}
	}
	var ids []string
	for _, c := range m.Candidates {
		if c.Eligible() {
			ids = append(ids, c.AccountID)
		}
	}
	return ids
}

// CandidatesNotKept reports whether m is an email that matched more than one
// directory record in a plan that does not hold those records. A plan made
// before they were kept says only that the email is ambiguous, so the admin
// has nothing to choose from, and nothing but a new plan brings the records:
// a plan made now always keeps them.
func (m UserMapping) CandidatesNotKept() bool {
	return m.Decision == "review_ambiguous" && len(m.Candidates) == 0
}

// NeedsMappingReview reports whether it is a user the plan could not settle
// by itself: one who is not left out by policy and for whom it proposes
// nothing that can be accepted.
func (it Item) NeedsMappingReview() bool {
	return it.UserMapping != nil && it.Action != Skip && !it.UserMapping.canAccept(it.Action)
}

// CheckMappingDecisions checks decisions made in the terminal against the
// sealed plan, as ImportMappings checks those of a CSV, and returns them in
// the plan's order: one for every planned user, and an accept only of an
// account the plan lets the admin accept.
func CheckMappingDecisions(p Plan, decisions []MappingDecision) ([]MappingDecision, error) {
	given := make(map[string]MappingDecision, len(decisions))
	for _, d := range decisions {
		if _, twice := given[d.PagerDutyID]; twice {
			return nil, errors.New("a user has two mapping decisions")
		}
		given[d.PagerDutyID] = d
	}
	var out []MappingDecision
	for _, it := range p.Items {
		if it.UserMapping == nil {
			continue
		}
		d, ok := given[it.PagerDuty.ID]
		if !ok {
			return nil, fmt.Errorf("PagerDuty user %s has no mapping decision", quote(it.PagerDuty.ID))
		}
		delete(given, it.PagerDuty.ID)
		switch {
		case d.Decision == DecisionAccept && slices.Contains(it.Acceptable(), d.AccountID):
		case d.Decision == DecisionAccept:
			return nil, fmt.Errorf("PagerDuty user %s has no such account to accept; choose defer or skip", quote(it.PagerDuty.ID))
		case (d.Decision == DecisionDefer || d.Decision == DecisionSkip) && d.AccountID == "":
		default:
			return nil, fmt.Errorf("PagerDuty user %s needs one of accept, defer or skip", quote(it.PagerDuty.ID))
		}
		out = append(out, d)
	}
	switch {
	case len(given) != 0:
		return nil, fmt.Errorf("%d mapping decisions are for users plan v%d does not have", len(given), p.Version)
	case len(out) == 0:
		return nil, errors.New("this plan has no user mappings")
	}
	return out, nil
}

func (m UserMapping) decisionChoices(action Action) string {
	if m.canAccept(action) {
		return "accept / defer / skip"
	}
	return "defer / skip"
}

func mappingRow(it Item) []string {
	m := it.UserMapping
	row := []string{it.PagerDuty.ID, m.Email, m.Role, m.AccountID, m.SiteAccess, m.Decision, messages.Clean(it.Summary)}
	for i, value := range row {
		row[i] = csvCell(value)
	}
	return row
}

func proposedMappings(p Plan, hash string) ([]byte, error) {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	// Keep the sheet rectangular so spreadsheet editors can round-trip it.
	metadata := make([]string, len(mappingColumns))
	metadata[0], metadata[1] = mappingPlanKey, hash
	if err := w.Write(metadata); err != nil {
		return nil, err
	}
	if err := w.Write(mappingColumns); err != nil {
		return nil, err
	}
	for _, it := range p.Items {
		if it.UserMapping == nil {
			continue
		}
		prompt := "Replace with " + it.UserMapping.decisionChoices(it.Action)
		if err := w.Write(append(mappingRow(it), prompt)); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return b.Bytes(), w.Error()
}

// Select the spreadsheet's delimiter from the metadata, before reading user data.
func mappingReader(r io.Reader, version int, hash string) (*csv.Reader, error) {
	input := bufio.NewReader(r)
	line, err := input.ReadSlice('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("reading mapping CSV metadata: %w", err)
	}
	line = bytes.TrimPrefix(line, []byte("\uFEFF"))
	for _, sep := range []rune{',', ';'} {
		first := csv.NewReader(bytes.NewReader(line))
		first.Comma = sep
		meta, err := first.Read()
		if err != nil || len(meta) < 2 || meta[0] != mappingPlanKey {
			continue
		}
		if len(meta) > len(mappingColumns) || slices.ContainsFunc(meta[2:], func(s string) bool { return s != "" }) {
			return nil, errors.New("invalid mapping CSV metadata: keep the first record as exported")
		}
		if meta[1] != hash {
			return nil, fmt.Errorf("mapping CSV plan identifier differs from plan v%d: review the CSV exported for this version", version)
		}
		reader := csv.NewReader(input)
		reader.Comma, reader.FieldsPerRecord = sep, -1
		header, err := reader.Read()
		if err != nil || !slices.Equal(header, mappingColumns) {
			return nil, errors.New("invalid mapping CSV header: keep the exported column names in the second record")
		}
		return reader, nil
	}
	return nil, errors.New("missing mapping CSV plan identifier: run plan and review a fresh copy of its export with comma or semicolon separators")
}

// ImportMappings checks immutable cells against the sealed plan, independent
// of CSV row order. Never echo cell contents in a validation error.
func ImportMappings(r io.Reader, p Plan, hash string) ([]MappingDecision, error) {
	reader, err := mappingReader(r, p.Version, hash)
	if err != nil {
		return nil, err
	}
	var decisions []MappingDecision
	type source struct {
		item  Item
		index int
	}
	rows := make(map[string]source)
	for _, it := range p.Items {
		if it.UserMapping == nil {
			continue
		}
		id := it.PagerDuty.ID
		key := csvCell(id)
		if _, exists := rows[key]; exists {
			return nil, errors.New("source IDs cannot be distinguished in the CSV")
		}
		rows[key] = source{it, len(decisions)}
		decisions = append(decisions, MappingDecision{PagerDutyID: id})
	}
	if len(rows) == 0 {
		return nil, errors.New("this plan has no user mappings")
	}
	for n := 3; ; n++ {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid mapping CSV at record %d", n)
		}
		if !slices.ContainsFunc(row, func(cell string) bool { return cell != "" }) {
			continue
		}
		if len(row) != len(mappingColumns) {
			return nil, fmt.Errorf("record %d needs %d columns", n, len(mappingColumns))
		}
		s, ok := rows[row[0]]
		if !ok {
			return nil, fmt.Errorf("unknown or duplicate PagerDuty user at record %d", n)
		}
		if !slices.Equal(row[:len(row)-1], mappingRow(s.item)) {
			return nil, fmt.Errorf("record %d differs from plan v%d; only review_decision may be edited", n, p.Version)
		}
		d := &decisions[s.index]
		d.Decision = strings.ToLower(strings.TrimSpace(row[len(row)-1]))
		switch d.Decision {
		case "accept":
			m := s.item.UserMapping
			if !m.canAccept(s.item.Action) {
				return nil, fmt.Errorf("record %d has no eligible proposed mapping to accept; set review_decision to defer or skip", n)
			}
			d.AccountID = s.item.UserMapping.AccountID
		case "skip", "defer":
		default:
			return nil, fmt.Errorf("record %d: set review_decision to one of %s", n, s.item.UserMapping.decisionChoices(s.item.Action))
		}
		delete(rows, row[0])
	}
	if len(rows) != 0 {
		return nil, fmt.Errorf("mapping CSV omits %d planned users", len(rows))
	}
	return decisions, nil
}
