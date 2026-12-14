package server

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/federation"
)

func federationPage(t *testing.T, client *http.Client, target string) string {
	t.Helper()
	response := doFederationRequest(t, client, http.MethodGet, target, "")
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, %v", target, response.StatusCode, err)
	}
	return string(body)
}

func TestFederationPagesOfferEachConfiguredProvider(t *testing.T) {
	sceneID := newStubFederationProvider("sceneid", federation.SceneIDIssuer)
	conference := newStubFederationProvider("conference", "https://login.conference.example")
	conference.allowCreation = false
	server := newFederationTestServer(t, sceneID, conference)
	anonymous := federationBrowserClient(t)

	signIn := federationPage(t, anonymous, server.url+"/sign-in")
	for _, want := range []string{
		`href="/auth/federation/sceneid/begin?return_to=%2F">Sign in with Stub sceneid</a>`,
		`href="/auth/federation/conference/begin?return_to=%2F">Sign in with Stub conference</a>`,
	} {
		if !strings.Contains(signIn, want) {
			t.Fatalf("sign-in page does not contain %s", want)
		}
	}
	register := federationPage(t, anonymous, server.url+"/register")
	if !strings.Contains(register, `href="/auth/federation/sceneid/begin">Create Account with Stub sceneid</a>`) ||
		strings.Contains(register, "Create Account with Stub conference") {
		t.Fatal("register page does not offer exactly the providers that may create an Account")
	}
	client, _ := signedInFederationClient(t, server.url, server.administrator.Token)
	profile := federationPage(t, client, server.url+"/profile")
	for _, want := range []string{
		`<form method="post" action="/auth/federation/sceneid/begin">`,
		`<form method="post" action="/auth/federation/conference/begin">`,
		"Link Stub conference",
	} {
		if !strings.Contains(profile, want) {
			t.Fatalf("profile page does not contain %s", want)
		}
	}
}

// TestFederationPagesEscapeTheProviderLabel proves that each page shows a
// provider label with markup as text.
func TestFederationPagesEscapeTheProviderLabel(t *testing.T) {
	conference := newStubFederationProvider("conference", "https://login.conference.example")
	conference.label = `<b id="injected">Conference</b> & "Co"`
	server := newFederationTestServer(t, conference)
	linkAdministrator(t, server, "conference", conference.issuer)
	anonymous := federationBrowserClient(t)
	client, _, authority, _ := authorityPage(t, server)
	pages := map[string]string{
		"sign-in":   federationPage(t, anonymous, server.url+"/sign-in"),
		"register":  federationPage(t, anonymous, server.url+"/register"),
		"profile":   federationPage(t, client, server.url+"/profile"),
		"authority": federationPage(t, client, authority),
	}
	for name, page := range pages {
		if strings.Contains(page, `<b id="injected">`) {
			t.Fatalf("%s page shows the markup of the provider label", name)
		}
		if !strings.Contains(page, "&lt;b id=") {
			t.Fatalf("%s page does not show the provider label as text", name)
		}
	}
}

func TestFederationAuthorityOffersProofsOfLinkedConfiguredProviders(t *testing.T) {
	sceneID := newStubFederationProvider("sceneid", federation.SceneIDIssuer)
	conference := newStubFederationProvider("conference", "https://login.conference.example")
	server := newFederationTestServer(t, sceneID, conference)
	authentication := server.installation.Authentication()
	target, _, err := authentication.Federation().FederatedSignIn(t.Context(), auth.FederatedSignInInput{
		Provider: "conference", Issuer: conference.issuer, Subject: "target", DisplayName: "Target Person",
		AllowAccountCreation: true, Purpose: auth.PublicSession,
	})
	if err != nil {
		t.Fatalf("create target Account: %v", err)
	}
	client, _ := signedInFederationClient(t, server.url, server.administrator.Token)
	authority := server.url + "/backstage/administration/authority?change=grant&account_id=" + strconv.Itoa(target.Account.ID)

	// An Administrator with no Federated Identity has no provider proof.
	if page := federationPage(t, client, authority); strings.Contains(page, "Authenticate with Stub") {
		t.Fatal("authority page offers a provider proof without a Federated Identity")
	}
	// A provider that is no longer configured offers nothing.
	if _, err = authentication.Federation().LinkFederatedIdentity(
		t.Context(), server.administrator.Account, "removed", "https://removed.example", "admin", "link-removed",
	); err != nil {
		t.Fatalf("link identity of a removed provider: %v", err)
	}
	if page := federationPage(t, client, authority); strings.Contains(page, "Authenticate with Stub") ||
		strings.Contains(page, "/auth/federation/removed/") {
		t.Fatal("authority page offers a proof for the identity of a removed provider")
	}
	// Only an OpenID Connect identity: its provider is offered, and SceneID
	// is not.
	if _, err = authentication.Federation().LinkFederatedIdentity(
		t.Context(), server.administrator.Account, "conference", conference.issuer, "admin", "link-conference",
	); err != nil {
		t.Fatalf("link OpenID Connect identity: %v", err)
	}
	page := federationPage(t, client, authority)
	if !strings.Contains(page, `<form method="post" action="/auth/federation/conference/begin">`) ||
		!strings.Contains(page, "Authenticate with Stub conference") ||
		strings.Contains(page, "Authenticate with Stub sceneid") {
		t.Fatal("authority page does not offer exactly the proof of the linked configured provider")
	}
}

var offeredProofForm = regexp.MustCompile(`<form method="post" action="/auth/federation/([^/"]+)/begin">`)

// authorityPage creates a target Account and returns the client of the
// Administrator and the URL of the page that grants authority to the target.
func authorityPage(t *testing.T, server federationTestServer) (*http.Client, string, string, int) {
	t.Helper()
	target, _, err := server.installation.Authentication().Federation().FederatedSignIn(
		t.Context(), auth.FederatedSignInInput{
			Provider: "target", Issuer: "https://target.example", Subject: "target",
			DisplayName: "Target Person", AllowAccountCreation: true, Purpose: auth.PublicSession,
		},
	)
	if err != nil {
		t.Fatalf("create target Account: %v", err)
	}
	client, csrf := signedInFederationClient(t, server.url, server.administrator.Token)
	return client, csrf,
		server.url + "/backstage/administration/authority?change=grant&account_id=" + strconv.Itoa(target.Account.ID),
		target.Account.ID
}

func linkAdministrator(t *testing.T, server federationTestServer, provider, issuer string) {
	t.Helper()
	if _, err := server.installation.Authentication().Federation().LinkFederatedIdentity(
		t.Context(), server.administrator.Account, provider, issuer, "administrator", "link-"+provider,
	); err != nil {
		t.Fatalf("link identity at %s: %v", issuer, err)
	}
}

func offeredProofs(page string) []string {
	var providers []string
	for _, match := range offeredProofForm.FindAllStringSubmatch(page, -1) {
		providers = append(providers, match[1])
	}
	return providers
}

// TestFederationAuthorityMatchesProofsByIssuer proves that the proof options
// follow the issuer of a linked identity and not the provider ID stored with
// the link.
func TestFederationAuthorityMatchesProofsByIssuer(t *testing.T) {
	t.Run("renamed provider keeps its issuer", func(t *testing.T) {
		server := newFederationTestServer(t, newStubFederationProvider("renamed", "https://login.example"))
		linkAdministrator(t, server, "original", "https://login.example")
		client, _, authority, _ := authorityPage(t, server)
		if offered := offeredProofs(federationPage(t, client, authority)); !slices.Equal(offered, []string{"renamed"}) {
			t.Fatalf("offered proofs = %v, want [renamed]", offered)
		}
	})
	t.Run("same provider ID at another issuer", func(t *testing.T) {
		server := newFederationTestServer(t, newStubFederationProvider("conference", "https://new.example"))
		linkAdministrator(t, server, "conference", "https://old.example")
		client, _, authority, _ := authorityPage(t, server)
		if offered := offeredProofs(federationPage(t, client, authority)); len(offered) != 0 {
			t.Fatalf("offered proofs = %v, want none", offered)
		}
	})
}

// TestFederationAuthorityKeepsProviderSectionsApart proves that a provider
// ID equal to the name of another section of the page gives no duplicate
// element ID.
func TestFederationAuthorityKeepsProviderSectionsApart(t *testing.T) {
	server := newFederationTestServer(t,
		newStubFederationProvider("security-key", "https://keys.example"),
		newStubFederationProvider("password", "https://passwords.example"),
	)
	linkAdministrator(t, server, "security-key", "https://keys.example")
	linkAdministrator(t, server, "password", "https://passwords.example")
	client, _, authority, _ := authorityPage(t, server)
	page := federationPage(t, client, authority)
	if offered := offeredProofs(page); !slices.Equal(offered, []string{"security-key", "password"}) {
		t.Fatalf("offered proofs = %v", offered)
	}
	for id, want := range map[string]int{
		"authority-provider-security-key": 1,
		"authority-provider-password":     1,
		// The password field of the Administrator.
		"authority-password": 1,
		// The Administrator has no WebAuthn Credential.
		"authority-security-key": 0,
	} {
		if got := strings.Count(page, `id="`+id+`"`); got != want {
			t.Errorf("elements with id %q = %d, want %d", id, got, want)
		}
	}
}

// TestFederationAuthorityShowsTheProofExpiry proves that the page shows the
// expiry of a proof that its time of authentication shortens.
func TestFederationAuthorityShowsTheProofExpiry(t *testing.T) {
	provider := newStubFederationProvider("conference", "https://login.example")
	authTime := time.Now().Add(-4 * time.Minute).Truncate(time.Second)
	provider.setFinish(func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{
			Issuer: "https://login.example", Subject: "administrator", AuthTime: authTime,
		}, nil
	})
	server := newFederationTestServer(t, provider)
	linkAdministrator(t, server, "conference", "https://login.example")
	client, csrf, authority, targetID := authorityPage(t, server)
	begun, state := beginFederation(t, client, server.url, "conference", url.Values{
		"mode": {"proof"}, "csrf_token": {csrf}, "change": {"grant"}, "account_id": {strconv.Itoa(targetID)},
	})
	if begun.StatusCode != http.StatusSeeOther {
		t.Fatalf("begin proof status = %d", begun.StatusCode)
	}
	if proven := finishFederation(t, client, server.url, "conference", state, nil); proven.StatusCode != http.StatusSeeOther {
		t.Fatalf("proof callback status = %d", proven.StatusCode)
	}
	page := federationPage(t, client, authority)
	expiry := authTime.Add(5 * time.Minute).UTC().Format(time.RFC3339)
	if !strings.Contains(page, `Confirm the change before <time datetime="`+expiry+`">`+expiry+`</time>.`) {
		t.Fatalf("authority page does not show the proof expiry %s", expiry)
	}
}
