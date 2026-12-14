package acceptance_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/federation/federationtest"
)

// oidcTestProvider is a fake OpenID Connect issuer in the test process and
// the provider file that configures Beamers for it.
type oidcTestProvider struct {
	id     string
	issuer *federationtest.Issuer
	file   string
}

func newOIDCTestProvider(t *testing.T, id string, allowCreation bool) oidcTestProvider {
	t.Helper()
	issuer, err := federationtest.NewIssuer(id+"-client", id+"-host-secret")
	if err != nil {
		t.Fatalf("start fake issuer %s: %v", id, err)
	}
	t.Cleanup(issuer.Close)
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "client-secret")
	if err = os.WriteFile(secretFile, []byte(issuer.ClientSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write client secret file: %v", err)
	}
	content, err := json.Marshal(map[string]any{
		"id": id, "label": "Login " + id, "issuer": issuer.URL(),
		"client_id": issuer.ClientID, "client_secret_file": secretFile,
		"callback_url":           "http://127.0.0.1/auth/federation/" + id + "/callback",
		"allow_account_creation": allowCreation,
	})
	if err != nil {
		t.Fatalf("encode provider file: %v", err)
	}
	file := filepath.Join(dir, id+".json")
	if err = os.WriteFile(file, content, 0o600); err != nil {
		t.Fatalf("write provider file: %v", err)
	}
	return oidcTestProvider{id: id, issuer: issuer, file: file}
}

func noRedirectClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create cookie jar: %v", err)
	}
	return &http.Client{
		Jar:     jar,
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// oidcReply is the status and the redirect target of a response whose body
// is closed. A zero status means that the request was not sent.
type oidcReply struct {
	status   int
	location string
}

func oidcRequest(
	ctx context.Context,
	t *testing.T,
	client *http.Client,
	method, target string,
	form url.Values,
) oidcReply {
	t.Helper()
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	if form != nil {
		found, _ := url.Parse(target)
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", found.Scheme+"://"+found.Host)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	_ = response.Body.Close()
	return oidcReply{status: response.StatusCode, location: response.Header.Get("Location")}
}

// oidcFlow begins a flow at Beamers, lets the fake issuer consent, and
// replays the callback against the announced address of Beamers. It
// returns the begin status and the callback reply.
func oidcFlow(
	ctx context.Context,
	t *testing.T,
	client *http.Client,
	address string,
	provider oidcTestProvider,
	form url.Values,
) (int, oidcReply) {
	t.Helper()
	method := http.MethodGet
	if form != nil {
		method = http.MethodPost
	}
	begun := oidcRequest(ctx, t, client, method, "http://"+address+"/auth/federation/"+provider.id+"/begin", form)
	if begun.status != http.StatusSeeOther {
		return begun.status, oidcReply{}
	}
	query, err := provider.issuer.Authorize(begun.location)
	if err != nil {
		t.Fatalf("authorize at fake issuer: %v", err)
	}
	callback := oidcRequest(
		ctx, t, client, http.MethodGet,
		"http://"+address+"/auth/federation/"+provider.id+"/callback?"+query.Encode(), nil,
	)
	return begun.status, callback
}

func sessionName(ctx context.Context, t *testing.T, client *http.Client, address string) string {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/auth/session", http.NoBody)
	if err != nil {
		t.Fatalf("create session request: %v", err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("GET /auth/session: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return ""
	}
	var session struct {
		Name string `json:"name"`
	}
	if err = json.UnmarshalRead(response.Body, &session); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	return session.Name
}

// TestOpenIDConnectProvidersSignInLinkAndProve runs the binary with two
// configured OpenID Connect providers and a third that is unavailable. It
// follows sign-in with and without Account creation, a closed Registration
// Policy, a link, and an Administrator proof that needs a recent
// authentication.
func TestOpenIDConnectProvidersSignInLinkAndProve(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	conference := newOIDCTestProvider(t, "conference", true)
	venue := newOIDCTestProvider(t, "venue", false)
	offline := newOIDCTestProvider(t, "offline", true)
	offline.issuer.SetOptions(func(options *federationtest.Options) {
		options.DiscoveryStatus = http.StatusServiceUnavailable
	})
	administrator, server := startAuthenticatedAdministratorWithListeners(
		t, false,
		"--oidc-provider", conference.file,
		"--oidc-provider", venue.file,
		"--oidc-provider", offline.file,
	)
	defer server.stop(t)
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	assertGETResponse(t, http.DefaultClient, server.address, "/auth/federation/providers", http.StatusOK,
		`[{"id":"conference","label":"Login conference","allow_account_creation":true},`+
			`{"id":"venue","label":"Login venue","allow_account_creation":false},`+
			`{"id":"offline","label":"Login offline","allow_account_creation":true}]`+"\n")
	signIn := getFrontendPage(t, noRedirectClient(t), server.address, "/sign-in")
	for _, label := range []string{"Sign in with Login conference", "Sign in with Login venue"} {
		if !strings.Contains(signIn.body, label) {
			t.Fatalf("sign-in page has no %q", label)
		}
	}

	// A provider that may create Accounts creates one.
	conference.issuer.SetIdentity(federationtest.Identity{Subject: "grace", Name: "Grace Conference"})
	grace := noRedirectClient(t)
	if _, callback := oidcFlow(ctx, t, grace, server.address, conference, nil); callback.status != http.StatusSeeOther {
		t.Fatal("sign-in through the conference provider did not finish")
	}
	if name := sessionName(ctx, t, grace, server.address); name != "Grace Conference" {
		t.Fatalf("conference session name = %q", name)
	}

	// A provider that may not create Accounts signs in only linked
	// identities.
	venue.issuer.SetIdentity(federationtest.Identity{Subject: "stranger", Name: "Venue Stranger"})
	stranger := noRedirectClient(t)
	if _, callback := oidcFlow(ctx, t, stranger, server.address, venue, nil); callback.status != http.StatusForbidden {
		t.Fatal("venue created an Account without the creation policy")
	}

	// The Administrator links a venue identity and signs in with it.
	csrf := browserCSRFToken(t, administrator, server.address, "/profile")
	venue.issuer.SetIdentity(federationtest.Identity{Subject: "ada", Name: "Ada at the venue"})
	if _, callback := oidcFlow(ctx, t, administrator, server.address, venue, url.Values{
		"mode": {"link"}, "csrf_token": {csrf},
	}); callback.status != http.StatusSeeOther {
		t.Fatal("link of the venue identity did not finish")
	}
	linked := noRedirectClient(t)
	if _, callback := oidcFlow(ctx, t, linked, server.address, venue, nil); callback.status != http.StatusSeeOther {
		t.Fatal("sign-in with the linked venue identity did not finish")
	}
	if name := sessionName(ctx, t, linked, server.address); name != "Ada Admin" {
		t.Fatalf("linked venue session name = %q, want the Administrator", name)
	}

	// A closed Registration Policy stops a new Account, but not a known
	// identity.
	closed := postFrontendForm(t, administrator, server.address, "/admin/registration", url.Values{
		"csrf_token": {csrf}, "registration_open": {"false"},
	})
	if closed.status != http.StatusSeeOther {
		t.Fatalf("close registration = %d", closed.status)
	}
	conference.issuer.SetIdentity(federationtest.Identity{Subject: "late", Name: "Late Person"})
	if _, callback := oidcFlow(ctx, t, noRedirectClient(t), server.address, conference, nil); callback.status != http.StatusForbidden {
		t.Fatal("a closed Registration Policy did not stop a new Account")
	}
	conference.issuer.SetIdentity(federationtest.Identity{Subject: "grace", Name: "Grace Conference"})
	if _, callback := oidcFlow(ctx, t, noRedirectClient(t), server.address, conference, nil); callback.status != http.StatusSeeOther {
		t.Fatal("a closed Registration Policy stopped a known identity")
	}

	// A proof through the venue needs a recent authentication. With one,
	// the grant needs no password.
	page := getFrontendPage(t, administrator, server.address, "/backstage/administration")
	var accountID string
	for _, link := range authorityLink.FindAllStringSubmatch(page.body, -1) {
		if link[1] == "grant" {
			accountID = link[2]
		}
	}
	if accountID == "" {
		t.Fatal("administration page has no grant link")
	}
	authorityPath := "/backstage/administration/authority?change=grant&account_id=" + accountID
	confirm := getFrontendPage(t, administrator, server.address, authorityPath)
	if !strings.Contains(confirm.body, "Authenticate with Login venue") ||
		strings.Contains(confirm.body, "Authenticate with Login conference") {
		t.Fatal("authority page does not offer exactly the venue proof")
	}
	proofForm := url.Values{
		"mode": {"proof"}, "csrf_token": {csrf}, "change": {"grant"}, "account_id": {accountID},
	}
	venue.issuer.SetIdentity(federationtest.Identity{Subject: "ada", AuthTime: time.Now().Add(-time.Hour)})
	if _, callback := oidcFlow(ctx, t, administrator, server.address, venue, proofForm); callback.status != http.StatusUnauthorized {
		t.Fatal("a proof with an old authentication was accepted")
	}
	if prompt, _ := venue.issuer.LastAuthorization(); prompt != "login" {
		t.Fatalf("proof prompt = %q, want login", prompt)
	}
	venue.issuer.SetIdentity(federationtest.Identity{Subject: "ada", AuthTime: time.Now()})
	_, proven := oidcFlow(ctx, t, administrator, server.address, venue, proofForm)
	if proven.status != http.StatusSeeOther || proven.location != authorityPath {
		t.Fatal("a proof with a recent authentication did not return to the authority page")
	}
	confirm = getFrontendPage(t, administrator, server.address, authorityPath)
	granted := postFrontendForm(t, administrator, server.address, "/backstage/administration/authority", url.Values{
		"csrf_token": {requireFrontendCSRF(t, confirm)},
		"command_id": {frontendNamedValues(confirm.body, "command_id").Get("command_id")},
		"change":     {"grant"},
		"account_id": {accountID},
	})
	if granted.status != http.StatusSeeOther {
		t.Fatalf("grant with an OpenID Connect proof = %d %q", granted.status, granted.body)
	}

	// An unavailable issuer stops only its own provider.
	if status, _ := oidcFlow(ctx, t, noRedirectClient(t), server.address, offline, nil); status != http.StatusServiceUnavailable {
		t.Fatalf("begin at an unavailable issuer = %d, want 503", status)
	}
	if status, _ := oidcFlow(ctx, t, noRedirectClient(t), server.address, conference, nil); status != http.StatusSeeOther {
		t.Fatalf("begin at the conference issuer during the outage = %d", status)
	}
}
