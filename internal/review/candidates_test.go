package review

import "testing"

// Only an ambiguous email whose records the plan does not hold has lost its
// candidates: a plan made before they were kept. An ambiguous email with
// its records has them to choose from, and every other proposal never had
// any.
func TestCandidatesNotKept(t *testing.T) {
	kept := []MappingCandidate{{AccountID: "a", Decision: "map_existing"}, {AccountID: "b", Decision: "review_access"}}
	for _, c := range []struct {
		name string
		m    UserMapping
		want bool
	}{
		{"an ambiguous email in a plan from before", UserMapping{Decision: "review_ambiguous"}, true},
		{"an ambiguous email with its records", UserMapping{Decision: "review_ambiguous", Candidates: kept}, false},
		{"an email no record matched", UserMapping{Decision: "review_directory_miss"}, false},
		{"an email one account matched", UserMapping{Decision: "map_existing", AccountID: "a"}, false},
		{"an incomplete record", UserMapping{Decision: "review_incomplete"}, false},
		{"a user left out by policy", UserMapping{Decision: "exclude_pending"}, false},
	} {
		if got := c.m.CandidatesNotKept(); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
