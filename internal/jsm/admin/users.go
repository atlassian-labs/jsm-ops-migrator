package admin

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/credentials"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/httpx/httperr"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/jsm/internal/rest"
)

const searchLimit = 100

// UserMatch describes an exact email in the organization's visible directories.
// An empty match means there was no directory result. An account outside the
// organization can still own that email.
type UserMatch struct {
	AccountID        string `json:"account_id,omitempty"`
	AccountStatus    string `json:"account_status,omitempty"`
	MembershipStatus string `json:"membership_status,omitempty"`
	Status           string `json:"status,omitempty"`
	Incomplete       bool   `json:"incomplete,omitempty"`
	Ambiguous        bool   `json:"ambiguous,omitempty"`
	SiteAccess       string `json:"site_access,omitempty"` // "yes", "no", or empty when the expansion was unavailable.
	OrgAdmin         bool   `json:"org_admin,omitempty"`
}

// Active reports whether the directory identified one active account.
func (m UserMatch) Active() bool {
	return !m.Incomplete && !m.Ambiguous && m.AccountID != "" && m.AccountStatus == "active" &&
		(m.MembershipStatus == "active" || m.Status == "active") &&
		(m.MembershipStatus == "" || m.MembershipStatus == "active") && (m.Status == "" || m.Status == "active")
}

// SiteUser is what the directories hold for one email on the target site.
type SiteUser struct {
	UserMatch
	// Candidates are the records an ambiguous match is made of, each
	// different from the others, so a person can choose where the directory
	// could not. They are in a fixed order, not the directory's, so the same
	// records always read the same.
	Candidates []UserMatch
}

// FindUsers returns one match per input email in input order. It reads every
// page before returning any matches: partial results must never be used to
// decide which accounts are missing.
func (c *Client) FindUsers(ctx context.Context, orgID string, emails []credentials.Sensitive) ([]UserMatch, error) {
	found, err := c.findUsers(ctx, orgID, "", emails)
	if err != nil {
		return nil, err
	}
	matches := make([]UserMatch, len(found))
	for i, f := range found {
		matches[i] = f.UserMatch
	}
	return matches, nil
}

// FindSiteUsers also reads each user's product access on the target JSM
// site, and keeps the records of an ambiguous email.
func (c *Client) FindSiteUsers(ctx context.Context, orgID, cloudID string, emails []credentials.Sensitive) ([]SiteUser, error) {
	if err := rest.CheckSegment("cloud ID", cloudID); err != nil {
		return nil, err
	}
	return c.findUsers(ctx, orgID, "ari:cloud:jira-servicedesk::site/"+cloudID, emails)
}

func (c *Client) findUsers(ctx context.Context, orgID, resource string, emails []credentials.Sensitive) ([]SiteUser, error) {
	if err := rest.CheckSegment("organization id", orgID); err != nil {
		return nil, err
	}
	path := "/v2/orgs/" + orgID + "/directories/-/users/search"
	// The different records the directories returned for each email.
	records := make(map[string][]UserMatch)
	var unique []string
	for _, email := range emails {
		key := email.Value()
		if strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("user search: %w: email is empty", httperr.ErrRefused)
		}
		if _, exists := records[key]; !exists {
			records[key] = nil
			unique = append(unique, key)
		}
	}
	for batch := range slices.Chunk(unique, searchLimit) {
		if err := c.searchEmailBatch(ctx, path, resource, batch, records); err != nil {
			return nil, err
		}
	}
	result := make([]SiteUser, len(emails))
	for i, email := range emails {
		switch found := records[email.Value()]; len(found) {
		case 0:
		case 1:
			result[i].UserMatch = found[0]
		default:
			result[i].UserMatch = UserMatch{Ambiguous: true}
			result[i].Candidates = slices.Clone(found)
			slices.SortFunc(result[i].Candidates, compareMatches)
		}
	}
	return result, nil
}

func compareMatches(a, b UserMatch) int {
	return cmp.Or(
		cmp.Compare(a.AccountID, b.AccountID), cmp.Compare(a.AccountStatus, b.AccountStatus),
		cmp.Compare(a.MembershipStatus, b.MembershipStatus), cmp.Compare(a.Status, b.Status),
		cmp.Compare(a.SiteAccess, b.SiteAccess),
	)
}

func (c *Client) searchEmailBatch(ctx context.Context, path, resource string, emails []string, records map[string][]UserMatch) error {
	body := struct {
		Emails []string `json:"emails"`
		Limit  int      `json:"limit"`
		Cursor string   `json:"cursor,omitempty"`
		Expand []string `json:"expand,omitempty"`
	}{Emails: emails, Limit: searchLimit}
	if resource != "" {
		body.Expand = []string{"productAccess"}
	} else {
		body.Expand = []string{"platformRoles"}
	}
	seen := map[string]bool{}
	for {
		var page struct {
			Data []struct {
				Email            string   `json:"email"`
				AccountID        string   `json:"accountId"`
				AccountStatus    string   `json:"accountStatus"`
				MembershipStatus string   `json:"membershipStatus"`
				Status           string   `json:"status"`
				PlatformRoles    []string `json:"platformRoles"`
				ProductAccess    []struct {
					ID string `json:"id"`
				} `json:"productAccess"`
			} `json:"data"`
			Links struct{ Next string } `json:"links"`
		}
		if err := c.Search(ctx, path, body, &page); err != nil {
			return err
		}
		if page.Data == nil {
			return fmt.Errorf("user search: %w: missing directory results", httperr.ErrBadResponse)
		}
		for _, user := range page.Data {
			if user.Email == "" {
				// An unattributable row could conflict with any match in this batch.
				// Isolate each address before trusting either a match or a miss.
				if len(emails) == 1 {
					records[emails[0]] = []UserMatch{{Incomplete: true}}
					return nil
				}
				for _, email := range emails {
					records[email] = nil
					if err := c.searchEmailBatch(ctx, path, resource, []string{email}, records); err != nil {
						return err
					}
				}
				return nil
			}
			match := UserMatch{AccountID: user.AccountID, AccountStatus: user.AccountStatus, MembershipStatus: user.MembershipStatus, Status: user.Status}
			if resource == "" {
				match.OrgAdmin = slices.Contains(user.PlatformRoles, "atlassian/org-admin")
			}
			if resource != "" && user.ProductAccess != nil {
				match.SiteAccess = "no"
				for _, product := range user.ProductAccess {
					if product.ID == "" {
						match.SiteAccess = ""
						continue
					}
					if product.ID == resource {
						match.SiteAccess = "yes"
						break
					}
				}
			}
			if rest.CheckSegment("account ID", user.AccountID) != nil {
				match = UserMatch{Incomplete: true}
			}
			for _, email := range emails {
				// A record returned twice is one record: only a different
				// one makes the email ambiguous.
				if strings.EqualFold(email, user.Email) && !slices.Contains(records[email], match) {
					records[email] = append(records[email], match)
				}
			}
		}
		body.Cursor = page.Links.Next
		if body.Cursor == "" {
			return nil
		}
		if seen[body.Cursor] {
			return fmt.Errorf("user search: %w: repeated page cursor", httperr.ErrBadResponse)
		}
		seen[body.Cursor] = true
	}
}
