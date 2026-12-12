package acceptance_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var hostSetupTokenLine = regexp.MustCompile(`(?m)^ {2}(\S+)$`)

// TestHostRecoveryRestoresAdministratorAccess follows an operator who lost
// each Administrator credential: the host command issues a setup token, and
// the setup token page sets a new password once.
func TestHostRecoveryRestoresAdministratorAccess(t *testing.T) {
	_, server := startAuthenticatedAdministratorWithPublicListener(t)
	dataDir, bin := server.dataDir, server.bin
	server.stop(t)

	output := runBeamersOutput(t, bin, "admin", "recover", "--data-dir", dataDir, "--account", "ada admin")
	found := hostSetupTokenLine.FindStringSubmatch(output)
	if found == nil {
		t.Fatalf("admin recover printed no setup token: %q", output)
	}
	token := found[1]
	runBeamersFails(t, bin, "admin", "recover", "--data-dir", dataDir, "--account", "nobody")

	server = startBeamersWithPublicListener(t, bin, dataDir)
	defer server.stop(t)
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	client := authenticatedClient(t)
	client.CheckRedirect = noRedirect

	publicPage := getFrontendPage(t, client, server.publicAddress, "/host-setup")
	if publicPage.status != http.StatusNotFound {
		t.Fatalf("setup token page on the public listener = %d, want 404", publicPage.status)
	}
	page := getFrontendPage(t, client, server.address, "/host-setup")
	if page.status != http.StatusOK || strings.Contains(page.body, token) {
		t.Fatalf("setup token page = %d", page.status)
	}
	short := postFrontendForm(t, client, server.address, "/host-setup", url.Values{
		"csrf_token": {requireFrontendCSRF(t, page)},
		"command_id": {frontendNamedValues(page.body, "command_id").Get("command_id")},
		"token":      {token},
		"password":   {"short"},
	})
	if short.status != http.StatusUnprocessableEntity {
		t.Fatalf("redeem with a short password = %d %q", short.status, short.body)
	}
	assertAccessibleFormErrors(t, short, map[string]string{
		"host-setup-password": "Enter a password of 12 to 1024 characters.",
	})
	if strings.Contains(short.body, token) {
		t.Error("the page returned the setup token")
	}
	redeemed := postFrontendForm(t, client, server.address, "/host-setup", url.Values{
		"csrf_token": {requireFrontendCSRF(t, short)},
		"command_id": {frontendNamedValues(short.body, "command_id").Get("command_id")},
		"token":      {token},
		"password":   {"host recovered horse battery staple"},
	})
	if redeemed.status != http.StatusSeeOther || redeemed.header.Get("Location") != "/" {
		t.Fatalf("redeem setup token = %d %q", redeemed.status, redeemed.body)
	}
	backstage := getFrontendPage(t, client, server.address, "/backstage")
	if backstage.status != http.StatusOK {
		t.Fatalf("Backstage after redemption = %d, want a signed-in Administrator", backstage.status)
	}

	reuseClient := authenticatedClient(t)
	reuseClient.CheckRedirect = noRedirect
	reusePage := getFrontendPage(t, reuseClient, server.address, "/host-setup")
	reused := postFrontendForm(t, reuseClient, server.address, "/host-setup", url.Values{
		"csrf_token": {requireFrontendCSRF(t, reusePage)},
		"command_id": {frontendNamedValues(reusePage.body, "command_id").Get("command_id")},
		"token":      {token},
		"password":   {"another recovered horse battery staple"},
	})
	if reused.status != http.StatusUnauthorized {
		t.Fatalf("reuse setup token = %d %q", reused.status, reused.body)
	}
	assertAccessibleFormErrors(t, reused, map[string]string{
		"host-setup-token": "The setup token is not valid. Ask the host operator for a new one.",
	})

	for password, want := range map[string]int{
		"correct horse battery staple":        http.StatusUnauthorized,
		"host recovered horse battery staple": http.StatusSeeOther,
	} {
		signInClient := authenticatedClient(t)
		signInClient.CheckRedirect = noRedirect
		signInPage := getFrontendPage(t, signInClient, server.address, "/sign-in")
		signIn := postFrontendForm(t, signInClient, server.address, "/sign-in", url.Values{
			"csrf_token": {requireFrontendCSRF(t, signInPage)},
			"handle":     {"ada admin"},
			"password":   {password},
		})
		if signIn.status != want {
			t.Errorf("sign in with %q = %d, want %d", password, signIn.status, want)
		}
	}
}
