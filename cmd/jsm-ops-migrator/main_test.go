package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rogpeppe/go-internal/testscript"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/cli"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/jsmfake"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/testkit/pdfake"
)

// keychainEnv names the file that stands in for the OS keychain, so the
// scripts never touch the real one. A script that empties it runs as on a
// machine without a keychain.
const keychainEnv = "JSM_OPS_MIGRATOR_TEST_KEYCHAIN"

// fakeAPIsEnv, set to "healthy", makes the binary call fake APIs where
// everything works instead of the placeholders, so a script can store
// credentials. The binary's real clients make the calls: PagerDuty is read
// from a fake account hosted in the region pagerDutyRegionEnv names (us when
// empty), and the Atlassian calls reach a fake site and organization.
const (
	fakeAPIsEnv        = "JSM_OPS_MIGRATOR_TEST_APIS"
	pagerDutyRegionEnv = "JSM_OPS_MIGRATOR_TEST_PAGERDUTY_REGION"
)

// scopedOrgKeyEnv, set to "1", makes the fake organization answer the org API
// key as one created with scopes: its list of organizations is empty, and
// org-1 is still read by its ID. Set to "list-denied", the list is refused
// with a 403 instead.
const scopedOrgKeyEnv = "JSM_OPS_MIGRATOR_TEST_SCOPED_ORG_KEY"

// The scripts in testdata/script run the real binary: run is registered as
// the jsm-ops-migrator command, so each script starts it as a separate process.
func TestMain(m *testing.M) {
	testscript.Main(m, map[string]func(){"jsm-ops-migrator": func() {
		var kc credentials.Keychain
		if path := os.Getenv(keychainEnv); path != "" {
			kc = testkit.NewFileKeychain(path)
		}
		var base *httpx.Config
		if os.Getenv(fakeAPIsEnv) == "healthy" {
			cfg := healthyAPIs()
			base = &cfg
		}
		os.Exit(run(kc, base))
	}})
}

// siteClock is the fake site's clock, for a test that runs the commands in
// its own process with a clock of its own; nil means time.Now.
var siteClock func() time.Time

// healthyAPIs is the clients factory for fakeAPIsEnv=healthy: the binary's
// real clients, reaching a fake PagerDuty account and a fake Atlassian site
// that accept the credentials the scripts use. The site acme.atlassian.net
// has cloudId cloud-1, and the org API key manages org-1, which has
// operator@example.com.
func healthyAPIs() httpx.Config {
	account := pdfake.New(stderrT{}, "pd-canary-0123456789", pdfake.InRegion(httpx.Region(os.Getenv(pagerDutyRegionEnv))))
	var people []any
	for _, u := range []struct {
		id, email, role string
		pending         bool
	}{
		{"P1", "operator@example.com", "admin", false},
		{"P2", "missing@example.com", "user", false},
		{"P3", "pending@example.com", "user", true},
		{"P4", "stakeholder@example.com", "read_only_limited_user", false},
		{"P5", "inactive@example.com", "user", false},
		{"P6", "ambiguous@example.com", "user", false},
		{"P7", "other-site@example.com", "user", false},
	} {
		if os.Getenv("JSM_OPS_MIGRATOR_TEST_CHANGED_EMAIL") == "1" && u.id == "P1" {
			u.email = "changed@example.com"
		}
		if os.Getenv("JSM_OPS_MIGRATOR_TEST_EVERY_ROLE") == "1" && u.id == "P1" {
			u.role = "owner"
		}
		people = append(people, map[string]any{"id": u.id, "email": u.email, "role": u.role, "invitation_sent": u.pending, "html_url": "https://acme.pagerduty.com/users/" + u.id})
	}
	for _, u := range everyRole() {
		people = append(people, map[string]any{"id": u.id, "email": u.email, "role": u.role, "invitation_sent": false, "html_url": "https://acme.pagerduty.com/users/" + u.id})
	}
	account.List("/users", "users", people)
	account.Answer("/abilities", map[string]any{"abilities": []string{"teams"}})

	site := jsmfake.New(stderrT{}, jsmfake.Account{
		Site: "acme.atlassian.net", CloudID: "cloud-1", OrgID: "org-1",
		Email: "operator@example.com", Token: "atl-canary-0123456789", OrgKey: "org-canary-0123456789",
		Now: siteClock,
	})
	configureTeamsFake(account, site)
	var schedules, existingSchedules []any
	if os.Getenv("TEST_SCHEDULE_INVENTORY") == "1" {
		schedules = []any{map[string]string{"id": "PS1"}}
		existingSchedules = []any{map[string]any{"id": "JS1", "name": "Support", "rotations": []any{map[string]string{"id": "R1"}}}}
		participant := "P1"
		if os.Getenv("TEST_SCHEDULE_STAGE") == "1" {
			participant = "P2"
		}
		assignment := func(start, end, who string) any {
			return map[string]any{"start": start, "end": end, "user": map[string]string{"id": who}}
		}
		// Discovery queries both endpoints in whole UTC seconds.
		tomorrow := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Hour)
		start, end := tomorrow.Format(time.RFC3339), tomorrow.Add(time.Hour).Format(time.RFC3339)
		hasOverride := func(q url.Values) bool {
			return os.Getenv("TEST_SCHEDULE_OVERRIDE") == "1" && q.Get("since") < end && start < q.Get("until")
		}
		account.AnswerWith("/schedules/PS1/overrides", func(q url.Values) any {
			overrides := []any{}
			if hasOverride(q) {
				overrides = append(overrides, assignment(start, end, "P2"))
			}
			return map[string]any{"overrides": overrides}
		})
		account.AnswerWith("/schedules/PS1", func(q url.Values) any {
			since, until := q.Get("since"), q.Get("until")
			entries := []any{}
			if since != "" && until != "" {
				entries = append(entries, assignment(since, until, participant))
			}
			final, overrides := entries, []any{}
			if hasOverride(q) {
				from, to := max(start, since), min(end, until)
				overrides = []any{assignment(from, to, "P2")}
				final = nil
				if since < from {
					final = append(final, assignment(since, from, participant))
				}
				final = append(final, overrides...)
				if to < until {
					final = append(final, assignment(to, until, participant))
				}
			}
			return map[string]any{"schedule": map[string]any{
				"id": "PS1", "type": "schedule", "name": "Primary", "time_zone": "Etc/UTC",
				"teams": []any{map[string]string{"id": "T1"}}, "schedule_layers": []any{map[string]any{
					"id": "L1", "start": "2000-01-01T00:00:00Z", "rotation_virtual_start": "2000-01-01T00:00:00Z", "rotation_turn_length_seconds": 86400,
					"users": []any{map[string]any{"user": map[string]string{"id": participant}}}, "restrictions": []any{}, "rendered_schedule_entries": entries,
				}},
				"final_schedule": map[string]any{"rendered_schedule_entries": final}, "overrides_subschedule": map[string]any{"rendered_schedule_entries": overrides},
			}}
		})
		parent := map[string]any{"id": "staged-primary", "name": "Primary", "timezone": "Etc/UTC", "enabled": false,
			"teamId": "uuid-platform", "description": "Staged by jsm-ops-migrator from PagerDuty schedule PS1"}
		site.Answer(http.MethodPost, site.OpsPath("/v1/schedules"), http.StatusCreated, parent)
		site.Answer(http.MethodGet, site.OpsPath("/v1/schedules/staged-primary"), http.StatusOK, parent)
		rotation := map[string]any{
			"id": "rotation-primary", "name": "Rotation 1 (L1)", "type": "daily", "length": 1,
			"startDate": "2000-01-01T00:00:00Z", "participants": []any{map[string]string{"type": "user", "id": "invited-user"}},
		}
		site.Answer(http.MethodPost, site.OpsPath("/v1/schedules/staged-primary/rotations"), http.StatusCreated, rotation)
		// Each command is a process of its own, so what an earlier apply
		// left on the site is said here: the schedule as staged, or as
		// enabled by a later apply.
		if state := os.Getenv("TEST_SCHEDULE_STATE"); state != "" {
			parent["enabled"] = state == "enabled"
			parent["rotations"] = []any{map[string]string{"id": "rotation-primary"}}
			existingSchedules = append(existingSchedules, parent)
			staged := site.OpsPath("/v1/schedules/staged-primary")
			site.List(http.MethodGet, staged+"/rotations", "values", []any{rotation})
			site.Answer(http.MethodGet, staged+"/rotations/rotation-primary", http.StatusOK, rotation)
			site.List(http.MethodGet, staged+"/overrides", "values", nil)
			site.AnswerWith(http.MethodPatch, staged, func(url.Values) (int, any) {
				parent["enabled"] = true
				return http.StatusOK, parent
			})
			// The one participant is on call throughout, as in PagerDuty.
			site.AnswerWith(http.MethodGet, staged+"/timeline", func(q url.Values) (int, any) {
				from, err := time.Parse(time.RFC3339, q.Get("date"))
				months, convErr := strconv.Atoi(q.Get("interval"))
				if err != nil || convErr != nil {
					return http.StatusBadRequest, nil
				}
				until := from.AddDate(0, months, 0)
				layer := map[string]any{"rotations": []any{map[string]any{"id": "rotation-primary", "periods": []any{map[string]any{
					"startDate": from, "endDate": until, "type": "base", "responder": map[string]string{"type": "user", "id": "invited-user"},
				}}}}}
				return http.StatusOK, map[string]any{"startDate": from, "endDate": until, "baseTimeline": layer, "finalTimeline": layer}
			})
		}
	}
	account.List("/schedules", "schedules", schedules)
	account.List("/v3/schedules", "schedules", nil)
	site.List(http.MethodGet, site.OpsPath("/v1/schedules"), "values", existingSchedules)
	escalationServices := configureEscalationsFake(account, site)
	roles := []string{"atlassian/org-admin"}
	if os.Getenv("JSM_OPS_MIGRATOR_TEST_NON_ADMIN") == "1" {
		roles = nil
	}
	caller := "account-of-org-1"
	if os.Getenv("JSM_OPS_MIGRATOR_TEST_OTHER_CALLER") == "1" {
		caller = "different-account"
	}
	site.Answer(http.MethodGet, "/ex/jira/cloud-1"+site.JiraPath("/myself"), http.StatusOK, map[string]string{"accountId": caller})
	org := map[string]any{"id": "org-1", "type": "orgs", "attributes": map[string]any{"name": "Acme"}}
	listed := []any{org}
	if os.Getenv(scopedOrgKeyEnv) == "1" {
		listed = []any{}
	}
	site.List(http.MethodGet, site.AdminPath("/v1/orgs"), "data", listed)
	if os.Getenv(scopedOrgKeyEnv) == "list-denied" {
		site.Answer(http.MethodGet, site.AdminPath("/v1/orgs"), http.StatusForbidden, map[string]any{"code": 403, "message": "Forbidden"})
	}
	site.Answer(http.MethodGet, site.AdminPath("/v1/orgs/org-1"), http.StatusOK, map[string]any{"data": org})
	otherSiteID := "other-site"
	if os.Getenv("TEST_ACCESS_PHASE") == "changed" {
		otherSiteID = "replacement-account"
	}
	directory := []any{
		map[string]any{"accountId": "account-of-org-1", "email": "Operator@example.com", "accountStatus": "active", "membershipStatus": "active", "platformRoles": roles, "productAccess": []any{map[string]string{"id": "ari:cloud:jira-servicedesk::site/cloud-1"}}},
		map[string]any{"accountId": "inactive", "email": "inactive@example.com", "accountStatus": "inactive"},
		map[string]any{"accountId": "amb1", "email": "ambiguous@example.com", "accountStatus": "active", "membershipStatus": "active", "productAccess": []any{map[string]string{"id": "ari:cloud:jira-servicedesk::site/cloud-1"}}},
		map[string]any{"accountId": "amb2", "email": "ambiguous@example.com", "accountStatus": "active", "membershipStatus": "active"},
		map[string]any{"accountId": otherSiteID, "email": "other-site@example.com", "accountStatus": "active", "membershipStatus": "active", "productAccess": []any{map[string]string{"id": "ari:cloud:jira-servicedesk::site/cloud-2"}}},
	}
	if os.Getenv("TEST_SCHEDULE_STATE") != "" {
		// The run that staged the schedule invited its participant, who
		// has accepted since.
		directory = append(directory, map[string]any{"accountId": "invited-user", "email": "missing@example.com", "accountStatus": "active", "membershipStatus": "active", "productAccess": []any{map[string]string{"id": "ari:cloud:jira-servicedesk::site/cloud-1"}}})
	}
	for _, u := range everyRole() {
		directory = append(directory, map[string]any{"accountId": u.account, "email": u.email, "accountStatus": "active", "membershipStatus": "active", "productAccess": []any{map[string]string{"id": "ari:cloud:jira-servicedesk::site/cloud-1"}}})
	}
	site.Answer(http.MethodPost, site.AdminPath("/v2/orgs/org-1/directories/-/users/search"), http.StatusOK, map[string]any{"data": directory})

	if os.Getenv("JSM_OPS_MIGRATOR_TEST_DIRECTORY_DENIED") == "1" {
		// Preflight can find the operator, but the migration lookup fails.
		site.Fail(http.MethodPost, site.AdminPath("/v2/orgs/org-1/directories/-/users/search"),
			jsmfake.Fault{Status: 200, Body: map[string]any{"data": []any{map[string]string{"accountId": "account-of-org-1", "email": "operator@example.com"}}}},
			jsmfake.Fault{Status: http.StatusForbidden})
	}

	configureAccessFake(site)
	var previewServices []any
	if os.Getenv("TEST_CONTACT_PREVIEW") == "1" {
		// Only P2 was approved in the identity run. Reading any other user's
		// contact settings gets a 404 from the fake.
		digits := strings.Repeat("0", 8)
		account.Answer("/users/P2/contact_methods", map[string]any{"contact_methods": []any{
			map[string]any{"id": "CS", "type": "sms_contact_method", "country_code": 1, "address": digits},
			map[string]string{"id": "CP", "type": "push_notification_contact_method", "label": "private-device-label"},
			map[string]any{"id": "CV", "type": "phone_contact_method", "country_code": 1, "address": digits},
		}})
		for _, resource := range []string{"notification_rules", "oncall_handoff_notification_rules", "status_update_notification_rules"} {
			account.Answer("/users/P2/"+resource, map[string]any{resource: []any{}})
		}
		previewServices = []any{map[string]any{"id": "S1", "incident_urgency_rule": map[string]string{"type": "constant", "urgency": "low"}}}
		site.Answer(http.MethodGet, site.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": []any{}})
		if os.Getenv("TEST_NOTIFICATION_RULES") == "1" {
			account.Answer("/users/P2/notification_rules", map[string]any{"notification_rules": []any{
				map[string]any{"id": "R1", "type": "assignment_notification_rule", "urgency": "high", "start_delay_in_minutes": 5, "contact_method": map[string]string{"id": "CS"}}}})
			site.Answer(http.MethodPost, site.OpsPath("/v1/notification-rules"), http.StatusCreated, map[string]string{"id": "JSMRuleHigh"})
			if os.Getenv("TEST_STAGED_RULE") == "1" {
				site.Answer(http.MethodPatch, site.OpsPath("/v1/notification-rules/JSMRuleHigh"), http.StatusOK, map[string]string{"id": "JSMRuleHigh"})
				contact := map[string]string{"method": "sms", "to": "1-" + digits}
				site.Answer(http.MethodGet, site.OpsPath("/v1/notification-rules"), 200, map[string]any{"values": []any{map[string]any{
					"id": "JSMRuleHigh", "name": "High urgency", "actionType": "create-alert", "enabled": false, "criteria": map[string]string{"type": "match-all"},
					"steps": []any{map[string]any{"contact": contact, "enabled": true, "sendAfter": 5}},
				}}})
			}

		}
		switch os.Getenv("TEST_CONTACT_WRITE") {
		case "preview-only":
			account.Answer("/users/P2/contact_methods", map[string]any{"contact_methods": []any{
				map[string]string{"id": "CP", "type": "push_notification_contact_method"},
			}})
		case "uncertain":
			site.Answer(http.MethodPost, site.OpsPath("/v1/users/contacts"), 503, nil)
		case "visible":
			// A repeated POST would get a 404 in this process.
			site.Answer(http.MethodGet, site.OpsPath("/v1/users/contacts"), 200, map[string]any{"values": []any{
				map[string]any{"id": "JSMCS", "method": "sms", "to": "1-" + digits, "status": map[string]bool{"enabled": true}}}})
		}
	}
	configureServicesFake(account, site, append(previewServices, escalationServices...))
	base := account.Config("")
	base.Transport = byHost{pagerDuty: account.Transport(), atlassian: site.Transport()}
	return base
}

// person is a PagerDuty user whose login email the directory matches to an
// account with JSM access on the site, so a run can migrate them.
type person struct{ id, email, role, account string }

// everyRole is one such user for each PagerDuty role the default account
// lacks, when JSM_OPS_MIGRATOR_TEST_EVERY_ROLE is 1. The operator is then the
// Account Owner, so the account holds every role a migration meets.
func everyRole() []person {
	if os.Getenv("JSM_OPS_MIGRATOR_TEST_EVERY_ROLE") != "1" {
		return nil
	}
	// TEST_ADMIN_ACCOUNT is the account the directory now gives the Global
	// Admin's login, for a match that changes between two commands.
	admin := "account-of-admin"
	if other := os.Getenv("TEST_ADMIN_ACCOUNT"); other != "" {
		admin = other
	}
	return []person{
		{"P8", "admin@example.com", "admin", admin},
		{"P9", "manager@example.com", "user", "account-of-manager"},
		{"P10", "responder@example.com", "limited_user", "account-of-responder"},
		{"P11", "observer@example.com", "observer", "account-of-observer"},
		{"P12", "restricted@example.com", "restricted_access", "account-of-restricted"},
	}
}

// byHost sends each request to the fake that serves its host, because one
// HTTP layer client carries every API's calls.
type byHost struct{ pagerDuty, atlassian http.RoundTripper }

func (b byHost) RoundTrip(r *http.Request) (*http.Response, error) {
	if h := r.URL.Hostname(); h == "pagerduty.com" || strings.HasSuffix(h, ".pagerduty.com") {
		return b.pagerDuty.RoundTrip(r)
	}
	resp, err := b.atlassian.RoundTrip(r)
	if err == nil && strings.HasSuffix(r.URL.Path, "/users/invite") && os.Getenv("TEST_PAUSE_WORKSPACE") != "" {
		if err := pauseAfterInvite(os.Getenv("TEST_PAUSE_WORKSPACE")); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
	}
	return resp, err
}

// A staging site's JSM Operations and Admin calls go to the staging API
// host, and a production site's to the production one. Each fake serves only
// its own environment's host, and answers the other one 401.
func TestTheSiteChoosesTheAtlassianAPIHost(t *testing.T) {
	for _, tc := range []struct {
		site    string
		staging bool
		host    string
	}{
		{"acme.jira-dev.com", true, jsmfake.APIHostStaging},
		{"acme.atlassian.net", false, jsmfake.APIHost},
	} {
		site := jsmfake.New(t, jsmfake.Account{
			Site: tc.site, CloudID: "cloud-1", OrgID: "org-1",
			Email: "operator@example.com", Token: "atl-token-value-1234", OrgKey: "org-key-value-1234",
			Staging: tc.staging,
		})
		site.Answer(http.MethodGet, site.OpsPath("/v1/teams"), http.StatusOK, []any{})
		site.List(http.MethodGet, site.AdminPath("/v1/orgs"), "data", []any{})
		base := site.Config()
		// The base says the opposite, so only the site can choose the host.
		base.Staging = !tc.staging
		clients, err := (&commandHTTP{base: base}).apiClients(&cli.Env{Config: cli.Config{Site: tc.site}}, base.Credentials)
		if err != nil {
			t.Fatal(err)
		}
		if err := clients.Atlassian.CheckAccess(context.Background(), "cloud-1"); err != nil {
			t.Errorf("%s: CheckAccess: %v", tc.site, err)
		}
		if _, err := clients.Admin.Orgs(context.Background()); err != nil {
			t.Errorf("%s: Orgs: %v", tc.site, err)
		}
		for _, r := range site.Requests() {
			if r.Host != tc.host {
				t.Errorf("%s: %s %s went to %s, want %s", tc.site, r.Method, r.Path, r.Host, tc.host)
			}
		}
	}
}

// stderrT reports what the fake account rejects on stderr, which every
// script checks.
type stderrT struct{}

func (stderrT) Helper() {}
func (stderrT) Errorf(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, format+"\n", args...)
}

func TestScripts(t *testing.T) {
	testscript.Run(t, testscript.Params{
		Dir: "testdata/script",
		Cmds: map[string]func(*testscript.TestScript, bool, []string){
			// A plan's schedule window opens at the next whole second, and a
			// script's apply can follow its plan within that second.
			"next-second": func(ts *testscript.TestScript, neg bool, args []string) {
				if neg || len(args) != 0 {
					ts.Fatalf("usage: next-second")
				}
				time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
			},
			"same-mapping-proposals": func(ts *testscript.TestScript, neg bool, args []string) {
				if neg || len(args) != 2 {
					ts.Fatalf("usage: same-mapping-proposals export1 export2")
				}
				meta1, users1, ok1 := strings.Cut(ts.ReadFile(args[0]), "\n")
				meta2, users2, ok2 := strings.Cut(ts.ReadFile(args[1]), "\n")
				if !ok1 || !ok2 || meta1 == meta2 || users1 != users2 {
					ts.Fatalf("expected different plan identifiers and identical mapping columns and user rows")
				}
			},
			"review-all": func(ts *testscript.TestScript, neg bool, args []string) {
				if neg || len(args) < 2 {
					ts.Fatalf("usage: review-all file default-decision [accepted-user-id ...]")
				}
				rows, err := csv.NewReader(strings.NewReader(ts.ReadFile(args[0]))).ReadAll()
				ts.Check(err)
				for _, row := range rows[2:] {
					row[len(row)-1] = args[1]
					if slices.Contains(args[2:], row[0]) {
						row[len(row)-1] = "accept"
					}
				}
				var b bytes.Buffer
				ts.Check(csv.NewWriter(&b).WriteAll(rows))
				ts.Check(os.WriteFile(ts.MkAbs(args[0]), b.Bytes(), 0600))
			},
			"replace-text": func(ts *testscript.TestScript, neg bool, args []string) {
				if neg || len(args) != 3 {
					ts.Fatalf("usage: replace-text file old new")
				}
				data := ts.ReadFile(args[0])
				if !strings.Contains(data, args[1]) {
					ts.Fatalf("text to replace was missing")
				}
				ts.Check(os.WriteFile(ts.MkAbs(args[0]), []byte(strings.ReplaceAll(data, args[1], args[2])), 0600))
			},
		},
		Setup: func(e *testscript.Env) error {
			e.Setenv(keychainEnv, filepath.Join(e.WorkDir, "keychain.json"))
			return nil
		},
	})
}

func TestCommandHTTPReusesLimitsOnlyForTheSameConnection(t *testing.T) {
	cache := &commandHTTP{}
	env := &cli.Env{Config: cli.Config{Site: "acme.atlassian.net"}}
	creds := credentials.Set{}.With(credentials.PagerDutyKey, "first-test-key")
	get := func() *httpx.Client {
		t.Helper()
		h, err := cache.get(env, creds)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	first := get()
	if get() != first {
		t.Fatal("preflight and steps cannot share the limiter")
	}
	creds = creds.With(credentials.PagerDutyKey, "second-test-key")
	second := get()
	if second == first {
		t.Fatal("reused old credentials")
	}
	env.Config.PagerDutyRegion = "eu"
	third := get()
	if third == second {
		t.Fatal("reused old region")
	}
	env.Config.Site = "acme.jira-dev.com"
	if get() == third {
		t.Fatal("reused old staging configuration")
	}
}
