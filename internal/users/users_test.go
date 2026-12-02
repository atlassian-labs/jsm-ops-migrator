package users

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/discover"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/admin"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/jira"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/pd"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

func readSource(t *testing.T, f *pdfake.Fake) *discover.Snapshot {
	t.Helper()
	s, err := discover.Read(t.Context(), testkit.NewStore(t), review.PagerDuty, review.MigrationAccount{ID: "example.pagerduty.com"}, []discover.Reader{Step{PD: f.Client()}}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCappedExportUsesTeamsAndNameSearch(t *testing.T) {
	f := pdfake.New(t, "test-key")
	people := make([]any, pd.Window+2)
	for i := range people {
		people[i] = user{ID: fmt.Sprintf("P%d", i)}
	}
	teammate := people[pd.Window].(user).ID
	teamless := people[pd.Window+1].(user).ID
	f.List("/teams", "teams", []any{map[string]string{"id": "T1"}})
	f.List("/users", "users", people, pdfake.Filter(func(q url.Values, row any) bool {
		id := row.(user).ID
		if q.Has("team_ids[]") {
			return id == "P0" || id == teammate
		}
		if q.Has("query") {
			return q.Get("query") == "a" && id == teamless
		}
		return true
	}))
	s := readSource(t, f)
	if !s.Complete() {
		t.Fatal(s.Problems())
	}
	for _, id := range []string{teammate, teamless} {
		var got user
		ok, err := s.Get(t.Context(), "users", "user", id, &got)
		if err != nil || !ok || got.ID != id {
			t.Fatalf("missing %s: %v", id, err)
		}
	}
}

func TestRepeatedUsersAndScreenedEmails(t *testing.T) {
	for _, tc := range []struct {
		name        string
		changed     bool
		total       int
		wantProblem string
	}{
		{"unchanged overlap", false, 2, ""},
		{"changed overlap", true, 2, "changed during export"},
		{"missing unique user", false, 3, "read 2 unique users"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pdfake.New(t, "test-key")
			pending := false
			u := user{ID: "P1", Email: "oncall+15551234567@example.com", Role: "user", Pending: &pending}
			duplicate := u
			if tc.changed {
				duplicate.Email = "different@example.com"
			}
			f.Answer("/users", map[string]any{"users": []user{u, duplicate, {ID: "P2", Email: "second@example.com", Role: "user", Pending: &pending}}, "more": false, "total": tc.total})
			s := readSource(t, f)
			if tc.wantProblem != "" {
				if s.Complete() || !strings.Contains(fmt.Sprint(s.Problems()), tc.wantProblem) {
					t.Fatal(s.Problems())
				}
				return
			}
			if !s.Complete() {
				t.Fatal(s.Problems())
			}
			got, err := sourceUsers(t.Context(), s)
			if err != nil || len(got) != 2 || got[0].Email != "" || !got[0].EmailWithheld || got[1].Email != "second@example.com" {
				t.Fatalf("screened export or following user lost: %v", err)
			}
			if action, _ := got[0].exclusion(false); action != "review" {
				t.Fatalf("withheld login action = %s", action)
			}
		})
	}
}

func TestIneligibleSourceAndUnknownSiteAccess(t *testing.T) {
	pending := false
	for _, u := range []user{{Role: "user", Email: "invalid", Pending: &pending}, {Role: "unknown", Email: "user@example.com", Pending: &pending}, {Role: "user", Email: "user@example.com"}} {
		if action, _ := u.exclusion(false); action != "review" {
			t.Fatalf("action = %s", action)
		}
	}
	if action, _ := proposal(admin.UserMatch{AccountID: "a", AccountStatus: "active", MembershipStatus: "active"}); action != "review_access" {
		t.Fatal(action)
	}
	if action, _ := proposal(admin.UserMatch{Incomplete: true}); action != "review_incomplete" {
		t.Fatal(action)
	}
}

// The records of an ambiguous email become candidates, each with what it
// would propose as the email's only record: the admin chooses one by the
// rule a single match is accepted by. An account the directory holds in two
// ways is not one to choose, because neither record can be trusted over the
// other.
func TestCandidatesFollowTheRuleOfASingleMatch(t *testing.T) {
	active := func(id, access string) admin.UserMatch {
		return admin.UserMatch{AccountID: id, AccountStatus: "active", MembershipStatus: "active", SiteAccess: access}
	}
	got := Step{}.candidates([]admin.UserMatch{
		active("a", "yes"), active("b", "no"), active("c", ""), {AccountID: "d", AccountStatus: "inactive"},
		{Incomplete: true}, active("e", "yes"), active("e", "no"),
	})
	var actions, eligible []string
	for _, c := range got {
		actions = append(actions, c.Decision)
		if c.Eligible() {
			eligible = append(eligible, c.AccountID)
		}
		if c.Reason == "" {
			t.Errorf("candidate %q has no reason", c.AccountID)
		}
	}
	want := "map_existing propose_access review_access review_inactive review_incomplete review_conflict review_conflict"
	if strings.Join(actions, " ") != want || strings.Join(eligible, " ") != "a b" {
		t.Errorf("actions %v, eligible %v", actions, eligible)
	}
	// What tells the records apart is kept as the directory gave it.
	if c := got[0]; c.AccountStatus != "active" || c.MembershipStatus != "active" || c.SiteAccess != "yes" || got[2].SiteAccess != "" {
		t.Errorf("the evidence of a candidate: %+v", c)
	}
	if (Step{}).candidates(nil) != nil {
		t.Error("an email without records has no candidates")
	}
}

// The provisioning policy decides what a record is proposed as, and it is
// the plan's, not the single match's: an account that cannot be accepted as
// the only match of its email cannot be chosen among the candidates of an
// ambiguous one either. With SCIM that is an account that still needs JSM
// access, which the identity provider gives.
func TestACandidateIsProposedAsItsRecordWouldBeAlone(t *testing.T) {
	const site = "ari:cloud:jira-servicedesk::site/"
	record := func(account, email, status, access string) map[string]any {
		r := map[string]any{"accountId": account, "email": email, "accountStatus": status, "membershipStatus": "active"}
		if access != "" {
			r["productAccess"] = []any{map[string]string{"id": site + access}}
		}
		return r
	}
	// The same kinds of record, once as the only match of an email, with an
	// account ID that starts with s, and once among the candidates of
	// another, where it starts with c.
	kinds := []struct{ name, status, access string }{
		{"yes", "active", "cloud-1"}, {"no", "active", "cloud-2"}, {"unknown", "active", ""}, {"inactive", "inactive", "cloud-1"},
	}
	var people, directory []any
	pending := false
	for i, k := range kinds {
		email := k.name + "@example.com"
		people = append(people, user{ID: fmt.Sprintf("P%d", i), Email: email, Role: "user", Pending: &pending})
		directory = append(directory, record("s-"+k.name, email, k.status, k.access), record("c-"+k.name, "ambiguous@example.com", k.status, k.access))
	}
	people = append(people, user{ID: "PA", Email: "ambiguous@example.com", Role: "user", Pending: &pending})
	directory = append(directory, record("c-twice", "ambiguous@example.com", "active", "cloud-1"), record("c-twice", "ambiguous@example.com", "active", "cloud-2"))

	for _, tc := range []struct {
		policy string
		// What a record without JSM access on the target site is proposed
		// as, and whether the admin can accept it. Every other kind is the
		// same under each policy.
		noAccess string
		accepted bool
	}{
		{"scim", "identity_provider", false},
		{"non-scim", "propose_access", true},
		{"", "propose_access", true},
	} {
		t.Run("policy "+tc.policy, func(t *testing.T) {
			account := pdfake.New(t, "test-key")
			account.List("/users", "users", people)
			f := jsmfake.New(t, jsmfake.Account{
				Site: "acme.atlassian.net", CloudID: "cloud-1", OrgID: "org-1",
				Email: "operator@example.com", Token: "atl-test-value-1234", OrgKey: "org-test-value-1234",
			})
			f.Answer(http.MethodPost, f.AdminPath("/v2/orgs/org-1/directories/-/users/search"), http.StatusOK, map[string]any{"data": directory})
			f.Answer(http.MethodGet, "/ex/jira/cloud-1"+f.JiraPath("/applicationrole/jira-servicedesk"), http.StatusOK,
				map[string]any{"key": "jira-servicedesk", "hasUnlimitedSeats": true})
			step := Step{PD: account.Client(), Admin: admin.New(f.Client()), Jira: jira.Gateway(f.Client(), "cloud-1"), OrgID: "org-1", CloudID: "cloud-1", Provisioning: tc.policy}

			st, readers := testkit.NewStore(t), []discover.Reader{step}
			source, err := discover.Read(t.Context(), st, review.PagerDuty, review.MigrationAccount{ID: "example.pagerduty.com"}, readers, time.Now)
			if err != nil || !source.Complete() {
				t.Fatalf("the PagerDuty read: %v, %v", err, source.Problems())
			}
			target, err := discover.Read(t.Context(), st, review.JSM, review.MigrationAccount{ID: "cloud-1", OrgID: "org-1"}, readers, time.Now)
			if err != nil || !target.Complete() {
				t.Fatalf("the JSM read: %v, %v", err, target.Problems())
			}
			plan, err := step.Plan(t.Context(), run.PlanInput{PagerDuty: source, JSM: target})
			if err != nil {
				t.Fatal(err)
			}
			single := map[string]review.Item{}
			var ambiguous review.Item
			for _, it := range plan.Items {
				switch m := it.UserMapping; {
				case m == nil:
				case len(m.Candidates) > 0:
					ambiguous = it
				default:
					single[strings.TrimSuffix(m.Email, "@example.com")] = it
				}
			}
			if ambiguous.UserMapping == nil || len(ambiguous.UserMapping.Candidates) != len(kinds)+2 || len(single) != len(kinds) {
				t.Fatalf("planned %d single matches and %+v", len(single), ambiguous.UserMapping)
			}

			want := map[string]string{"yes": "map_existing", "no": tc.noAccess, "unknown": "review_access", "inactive": "review_inactive", "twice": "review_conflict"}
			var chosen []string
			for _, c := range ambiguous.UserMapping.Candidates {
				kind := strings.TrimPrefix(c.AccountID, "c-")
				if c.Decision != want[kind] || c.Reason == "" {
					t.Errorf("candidate %s is proposed as %q, want %q, because %q", c.AccountID, c.Decision, want[kind], c.Reason)
				}
				if c.Eligible() {
					chosen = append(chosen, c.AccountID)
				}
				alone, ok := single[kind]
				if !ok {
					continue
				}
				if got := alone.UserMapping.Decision; got != c.Decision {
					t.Errorf("as the only match the %s record is proposed as %q, as a candidate as %q", kind, got, c.Decision)
				}
				if accepted := len(alone.Acceptable()) == 1; accepted != c.Eligible() {
					t.Errorf("the %s record can be accepted as the only match: %t, and chosen as a candidate: %t", kind, accepted, c.Eligible())
				}
			}
			wantChosen := "c-yes"
			if tc.accepted {
				wantChosen = "c-no c-yes"
			}
			if got := strings.Join(chosen, " "); got != wantChosen || strings.Join(ambiguous.Acceptable(), " ") != wantChosen {
				t.Errorf("the admin can choose %q and accept %v, want %q", got, ambiguous.Acceptable(), wantChosen)
			}
			// The candidate says what the single match says: what to do next.
			if alone := single["no"]; tc.policy == "scim" {
				for _, c := range ambiguous.UserMapping.Candidates {
					if c.AccountID == "c-no" && (c.Reason != alone.Summary || !strings.Contains(c.Reason, "identity provider")) {
						t.Errorf("the candidate's reason %q, the single match's %q", c.Reason, alone.Summary)
					}
				}
			}
		})
	}
}
