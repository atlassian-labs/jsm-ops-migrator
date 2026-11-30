package review

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestImportReviewedMappings(t *testing.T) {
	p := Plan{Version: 3, Items: []Item{
		{PagerDuty: &Ref{ID: "P1"}, Summary: "Exact, active match", UserMapping: &UserMapping{AccountID: "account", Decision: "map_existing"}},
		{PagerDuty: &Ref{ID: "P2"}, UserMapping: &UserMapping{Decision: "review_ambiguous"}},
	}}
	const hash = "sha256:example"
	export, err := proposedMappings(p, hash)
	if err != nil {
		t.Fatal(err)
	}
	parse := func(t *testing.T) [][]string {
		t.Helper()
		rows, err := csv.NewReader(bytes.NewReader(export)).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	check := func(t *testing.T, rows [][]string) ([]MappingDecision, error) {
		t.Helper()
		var b bytes.Buffer
		if err := csv.NewWriter(&b).WriteAll(rows); err != nil {
			t.Fatal(err)
		}
		return ImportMappings(&b, p, hash)
	}
	if _, err := ImportMappings(bytes.NewReader(export), p, hash); err == nil {
		t.Fatal("unedited export approved")
	}
	reviewed := func(t *testing.T) [][]string {
		rows := parse(t)
		rows[2][7], rows[3][7] = "  AcCePt ", "defer"
		return rows
	}
	rows := reviewed(t)
	rows[2], rows[3] = rows[3], rows[2]
	rows[2][7] = "skip"
	got, err := check(t, rows)
	want := []MappingDecision{{"P1", "accept", "account"}, {"P2", "skip", ""}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, sep := range []rune{',', ';'} {
		var b bytes.Buffer
		b.WriteString("\uFEFF")
		w := csv.NewWriter(&b)
		w.Comma, w.UseCRLF = sep, true
		if err := w.WriteAll(append(rows, make([]string, len(mappingColumns)))); err != nil {
			t.Fatal(err)
		}
		got, err := ImportMappings(&b, p, hash)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("spreadsheet import (%c): %v, %v", sep, got, err)
		}
	}
	for _, tc := range []struct {
		name string
		edit func([][]string) [][]string
	}{
		{"missing metadata", func(r [][]string) [][]string { return r[1:] }},
		{"duplicate metadata", func(r [][]string) [][]string { return append(r, r[0]) }},
		{"unknown metadata", func(r [][]string) [][]string { r[0][0] = "other"; return r }},
		{"missing hash", func(r [][]string) [][]string { r[0][1] = ""; return r }},
		{"wrong hash", func(r [][]string) [][]string { r[0][1] = "other"; return r }},
		{"extra metadata", func(r [][]string) [][]string { r[0][2] = "other"; return r }},
		{"changed header", func(r [][]string) [][]string { r[1][0] = "other"; return r }},
		{"missing row", func(r [][]string) [][]string { return r[:3] }},
		{"duplicate row", func(r [][]string) [][]string { return append(r, r[2]) }},
		{"unknown ID", func(r [][]string) [][]string { r[2][0] = "other"; return r }},
		{"changed account", func(r [][]string) [][]string { r[2][3] = "other"; return r }},
		{"missing decision", func(r [][]string) [][]string { r[2] = r[2][:7]; return r }},
		{"blank decision", func(r [][]string) [][]string { r[3][7] = ""; return r }},
		{"one placeholder left", func(r [][]string) [][]string { r[3][7] = parse(t)[3][7]; return r }},
		{"invalid decision", func(r [][]string) [][]string { r[2][7] = "approve"; return r }},
		{"accepted ambiguity", func(r [][]string) [][]string { r[3][7] = "accept"; return r }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := check(t, tc.edit(reviewed(t))); err == nil || got != nil {
				t.Fatalf("accepted invalid review: %+v", got)
			}
		})
	}
	if _, err := ImportMappings(strings.NewReader(""), p, hash); err == nil {
		t.Fatal("accepted empty file")
	}
}

// Decisions made in the terminal are checked against the plan as a CSV's
// are: one for every planned user, and an accept only of the proposed
// account or of a candidate that can be chosen.
func TestCheckMappingDecisions(t *testing.T) {
	p := Plan{Version: 3, Items: []Item{
		{PagerDuty: &Ref{ID: "P1"}, Action: Manual, UserMapping: &UserMapping{AccountID: "account", Decision: "map_existing"}},
		{PagerDuty: &Ref{ID: "P2"}, Action: Manual, UserMapping: &UserMapping{Decision: "review_ambiguous", Candidates: []MappingCandidate{
			{AccountID: "amb1", Decision: "map_existing"}, {AccountID: "amb2", Decision: "review_access"}, {AccountID: "amb3", Decision: "propose_access"},
		}}},
		{PagerDuty: &Ref{ID: "P3"}, Action: Skip, UserMapping: &UserMapping{Decision: "exclude_pending"}},
		{Key: "teams/T1", Action: Create},
		{PagerDuty: &Ref{ID: "P4"}, Action: Manual, UserMapping: &UserMapping{AccountID: "unknown-access", Decision: "review_access"}},
		// An invitation by email is accepted without an account to name.
		{PagerDuty: &Ref{ID: "P5"}, Action: Verify, UserMapping: &UserMapping{Decision: "propose_invite"}},
	}}
	var acceptable, needReview []string
	for _, it := range p.Items {
		if it.UserMapping != nil {
			acceptable = append(acceptable, fmt.Sprintf("%q", it.Acceptable()))
		}
		if it.NeedsMappingReview() {
			needReview = append(needReview, it.PagerDuty.ID)
		}
	}
	if !slices.Equal(acceptable, []string{`["account"]`, `["amb1" "amb3"]`, `[]`, `[]`, `[""]`}) || !slices.Equal(needReview, []string{"P2", "P4"}) {
		t.Fatalf("acceptable %q, need review %v", acceptable, needReview)
	}

	good := []MappingDecision{{"P5", "accept", ""}, {"P4", "defer", ""}, {"P3", "skip", ""}, {"P2", "accept", "amb3"}, {"P1", "accept", "account"}}
	got, err := CheckMappingDecisions(p, good)
	want := []MappingDecision{{"P1", "accept", "account"}, {"P2", "accept", "amb3"}, {"P3", "skip", ""}, {"P4", "defer", ""}, {"P5", "accept", ""}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	with := func(d MappingDecision) []MappingDecision {
		out := slices.Clone(good)
		for i, g := range out {
			if g.PagerDutyID == d.PagerDutyID {
				out[i] = d
			}
		}
		return out
	}
	for name, bad := range map[string][]MappingDecision{
		"a user without a decision":           good[:4],
		"a user decided twice":                append(slices.Clone(good), good[0]),
		"a user the plan does not have":       append(slices.Clone(good), MappingDecision{"P9", "defer", ""}),
		"a candidate that cannot be chosen":   with(MappingDecision{"P2", "accept", "amb2"}),
		"an account that is not a candidate":  with(MappingDecision{"P2", "accept", "account"}),
		"another account than the proposed":   with(MappingDecision{"P1", "accept", "amb1"}),
		"an accept without an account":        with(MappingDecision{"P1", "accept", ""}),
		"an accept of unknown access":         with(MappingDecision{"P4", "accept", "unknown-access"}),
		"an accept of a user who is left out": with(MappingDecision{"P3", "accept", "account"}),
		"a defer that names an account":       with(MappingDecision{"P1", "defer", "account"}),
		"an invitation that names an account": with(MappingDecision{"P5", "accept", "account"}),
		"no decision":                         with(MappingDecision{"P1", "", ""}),
		"an unknown decision":                 with(MappingDecision{"P1", "approve", ""}),
	} {
		if got, err := CheckMappingDecisions(p, bad); err == nil || got != nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
	if _, err := CheckMappingDecisions(Plan{Version: 1}, nil); err == nil {
		t.Error("a plan without user mappings has nothing to decide")
	}
}

// The candidates are part of the plan: they are in plan.json, a change to
// them is a change of the plan, and the diff says so.
func TestCandidatesArePartOfThePlan(t *testing.T) {
	plan := func(candidates ...MappingCandidate) Plan {
		return Plan{Version: 1, Items: []Item{{
			Key: "users/P1", Action: Manual, Summary: "Conflicting directory records for this exact email.",
			PagerDuty:   &Ref{Type: "user", ID: "P1"},
			UserMapping: &UserMapping{Email: "person@example.com", Role: "user", Decision: "review_ambiguous", Candidates: candidates},
		}}}
	}
	first := MappingCandidate{AccountID: "amb1", AccountStatus: "active", MembershipStatus: "active", SiteAccess: "yes", Decision: "map_existing", Reason: "Active exact match."}
	second := MappingCandidate{AccountID: "amb2", AccountStatus: "active", Status: "active", Decision: "review_access", Reason: "Access is unknown."}
	before, after := plan(first, second), plan(first, second, MappingCandidate{AccountID: "amb3", AccountStatus: "inactive", Decision: "review_inactive"})

	data, err := Encode(before)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Decode(data)
	if err != nil || !slices.Equal(back.Items[0].UserMapping.Candidates, []MappingCandidate{first, second}) {
		t.Fatalf("plan.json lost the candidates: %v\n%s", err, data)
	}
	hashes := map[string]bool{}
	for _, p := range []Plan{before, after, plan(first), plan()} {
		h, err := ContentHash(p)
		if err != nil {
			t.Fatal(err)
		}
		hashes[h] = true
	}
	if len(hashes) != 4 {
		t.Errorf("plans with other candidates must be other plans: %d different hashes", len(hashes))
	}
	if d := Compare(&before, before); len(d.Changed) != 0 {
		t.Errorf("the same candidates are no change: %+v", d.Changed)
	}
	d := Compare(&before, after)
	if len(d.Changed) != 1 || !slices.Equal(d.Changed[0].Fields, []string{"user_mapping"}) || !bytes.Contains(RenderDiff(d), []byte("candidates (2, now 3)")) {
		t.Errorf("changed %+v\n%s", d.Changed, RenderDiff(d))
	}
}
