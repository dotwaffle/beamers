package acceptance_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var authorityLink = regexp.MustCompile(`/backstage/administration/authority\?change=(grant|revoke)&(?:amp;)?account_id=(\d+)`)

// TestAdministratorGrantsAndRevokesAuthorityWithAFreshProof follows an
// Administrator who makes a second Account an Administrator and removes that
// authority again. Each change needs the password of the Administrator.
func TestAdministratorGrantsAndRevokesAuthorityWithAFreshProof(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	defer server.stop(t)
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	const administrationPath = "/backstage/administration"
	page := getFrontendPage(t, administrator, server.address, administrationPath)
	created := postFrontendForm(t, administrator, server.address, administrationPath, url.Values{
		"csrf_token":     {requireFrontendCSRF(t, page)},
		"action":         {"create-account"},
		"command_id":     {"create-second-administrator"},
		"account_handle": {"grace"},
		"display_name":   {"Grace Second"},
		"password":       {"second correct horse battery staple"},
	})
	if created.status != http.StatusSeeOther {
		t.Fatalf("create Account = %d %q", created.status, created.body)
	}
	page = getFrontendPage(t, administrator, server.address, administrationPath)
	var grantPath string
	for _, link := range authorityLink.FindAllStringSubmatch(page.body, -1) {
		if link[1] == "grant" {
			grantPath = "/backstage/administration/authority?change=grant&account_id=" + link[2]
		}
	}
	if grantPath == "" {
		t.Fatalf("administration page has no grant link: %q", page.body)
	}
	accountID := grantPath[strings.LastIndex(grantPath, "=")+1:]
	targetName := "Grace Second"

	submit := func(change, password string) frontendResponse {
		t.Helper()
		confirm := getFrontendPage(
			t, administrator, server.address,
			"/backstage/administration/authority?change="+change+"&account_id="+accountID,
		)
		if confirm.status != http.StatusOK || !strings.Contains(confirm.body, targetName) {
			t.Fatalf("%s page = %d %q", change, confirm.status, confirm.body)
		}
		values := url.Values{
			"csrf_token": {requireFrontendCSRF(t, confirm)},
			"command_id": {frontendNamedValues(confirm.body, "command_id").Get("command_id")},
			"change":     {change},
			"account_id": {accountID},
		}
		if password != "" {
			values.Set("password", password)
		}
		return postFrontendForm(t, administrator, server.address, "/backstage/administration/authority", values)
	}

	// No proof, then a wrong password: both refused.
	if missing := submit("grant", ""); missing.status != http.StatusUnauthorized {
		t.Fatalf("grant without a proof = %d %q", missing.status, missing.body)
	}
	wrong := submit("grant", "not the password of ada")
	if wrong.status != http.StatusUnauthorized {
		t.Fatalf("grant with a wrong password = %d %q", wrong.status, wrong.body)
	}
	assertAccessibleFormErrors(t, wrong, map[string]string{
		"authority-password": "The password is not correct.",
	})

	if granted := submit("grant", "correct horse battery staple"); granted.status != http.StatusSeeOther {
		t.Fatalf("grant = %d %q", granted.status, granted.body)
	}
	page = getFrontendPage(t, administrator, server.address, administrationPath)
	if !strings.Contains(page.body, "change=revoke&amp;account_id="+accountID) &&
		!strings.Contains(page.body, "change=revoke&account_id="+accountID) {
		t.Fatalf("administration page after the grant has no revoke link for the Account: %q", page.body)
	}
	if again := submit("grant", "correct horse battery staple"); again.status != http.StatusConflict {
		t.Fatalf("repeated grant = %d %q", again.status, again.body)
	}
	if revoked := submit("revoke", "correct horse battery staple"); revoked.status != http.StatusSeeOther {
		t.Fatalf("revoke = %d %q", revoked.status, revoked.body)
	}

	// The Administrator is now the last usable one.
	page = getFrontendPage(t, administrator, server.address, administrationPath)
	var ownID string
	for _, link := range authorityLink.FindAllStringSubmatch(page.body, -1) {
		if link[1] == "revoke" {
			ownID = link[2]
		}
	}
	if ownID == "" {
		t.Fatalf("administration page has no revoke link: %q", page.body)
	}
	accountID, targetName = ownID, "Ada Admin"
	if last := submit("revoke", "correct horse battery staple"); last.status != http.StatusConflict ||
		!strings.Contains(last.body, "last usable Administrator") {
		t.Fatalf("revoke the last Administrator = %d %q", last.status, last.body)
	}
}
