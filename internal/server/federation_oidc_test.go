package server

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/federation"
	"github.com/dotwaffle/beamers/internal/federation/federationtest"
)

func newFakeOIDCProvider(t *testing.T, id string) (*federation.OIDC, *federationtest.Issuer) {
	t.Helper()
	issuer, err := federationtest.NewIssuer(id+"-client", id+"-host-secret")
	if err != nil {
		t.Fatalf("start fake issuer: %v", err)
	}
	t.Cleanup(issuer.Close)
	adapter, err := federation.NewOIDC(federation.OIDCConfig{
		ID: id, Label: "Login " + id, Issuer: issuer.URL(),
		ClientID: issuer.ClientID, ClientSecret: issuer.ClientSecret,
		CallbackURL:          "http://127.0.0.1" + federation.CallbackPath(id),
		AllowAccountCreation: true,
	}, &http.Client{Timeout: 5 * time.Second}, time.Now)
	if err != nil {
		t.Fatalf("create OpenID Connect adapter: %v", err)
	}
	return adapter, issuer
}

// oidcRoundTrip begins a flow, lets the fake issuer consent, and returns
// the callback response.
func oidcRoundTrip(
	t *testing.T,
	client *http.Client,
	baseURL, providerID string,
	issuer *federationtest.Issuer,
	form url.Values,
) federationReply {
	t.Helper()
	method, body := http.MethodGet, ""
	if form != nil {
		method, body = http.MethodPost, form.Encode()
	}
	begun := doFederationReply(t, client, method, baseURL+federation.BeginPath(providerID), body)
	if begun.StatusCode != http.StatusSeeOther {
		t.Fatalf("begin %s = %d", providerID, begun.StatusCode)
	}
	query, err := issuer.Authorize(begun.Header.Get("Location"))
	if err != nil {
		t.Fatalf("authorize at fake issuer: %v", err)
	}
	return doFederationReply(
		t, client, http.MethodGet, baseURL+federation.CallbackPath(providerID)+"?"+query.Encode(), "",
	)
}

func TestOpenIDConnectProvidersBesideSceneID(t *testing.T) {
	sceneID, err := federation.NewSceneID(federation.Config{
		ClientID: "scene-client", ClientSecret: "scene-host-secret",
		CallbackURL:          "https://beamers.example/auth/federation/sceneid/callback",
		AllowAccountCreation: true,
	}, http.DefaultClient)
	if err != nil {
		t.Fatalf("create SceneID adapter: %v", err)
	}
	venue, venueIssuer := newFakeOIDCProvider(t, "venue")
	conference, conferenceIssuer := newFakeOIDCProvider(t, "conference")
	server := newFederationTestServer(t, sceneID, venue, conference)

	public := doFederationRequest(t, http.DefaultClient, http.MethodGet, server.url+"/auth/federation/providers", "")
	body, _ := io.ReadAll(public.Body)
	_ = public.Body.Close()
	if string(body) != `[{"id":"sceneid","label":"SceneID","allow_account_creation":true},`+
		`{"id":"venue","label":"Login venue","allow_account_creation":true},`+
		`{"id":"conference","label":"Login conference","allow_account_creation":true}]`+"\n" {
		t.Fatalf("public providers = %s", body)
	}

	// One subject at two issuers is two Federated Identities and two
	// Accounts.
	venueIssuer.SetIdentity(federationtest.Identity{Subject: "same-subject", Name: "Venue Person"})
	conferenceIssuer.SetIdentity(federationtest.Identity{Subject: "same-subject", Name: "Conference Person"})
	venueClient := federationBrowserClient(t)
	if response := oidcRoundTrip(t, venueClient, server.url, "venue", venueIssuer, nil); response.StatusCode != http.StatusSeeOther {
		t.Fatalf("venue sign-in = %d", response.StatusCode)
	}
	conferenceClient := federationBrowserClient(t)
	if response := oidcRoundTrip(t, conferenceClient, server.url, "conference", conferenceIssuer, nil); response.StatusCode != http.StatusSeeOther {
		t.Fatalf("conference sign-in = %d", response.StatusCode)
	}
	venueAccount := authenticatedFederationAccount(t, server.installation, venueClient, server.url)
	conferenceAccount := authenticatedFederationAccount(t, server.installation, conferenceClient, server.url)
	if venueAccount.ID == conferenceAccount.ID || venueAccount.Name != "Venue Person" {
		t.Fatalf("Accounts = %+v and %+v, want two", venueAccount, conferenceAccount)
	}
	if !identityExists(t, server, venueIssuer.URL(), "same-subject") ||
		!identityExists(t, server, conferenceIssuer.URL(), "same-subject") {
		t.Fatal("the two Federated Identities are not keyed by their issuers")
	}

	// A proof counts only with a recent auth_time.
	client, csrf := signedInFederationClient(t, server.url, server.administrator.Token)
	venueIssuer.SetIdentity(federationtest.Identity{Subject: "administrator", AuthTime: time.Now()})
	linked := oidcRoundTrip(t, client, server.url, "venue", venueIssuer, url.Values{
		"mode": {"link"}, "csrf_token": {csrf},
	})
	if linked.StatusCode != http.StatusSeeOther {
		t.Fatalf("link = %d", linked.StatusCode)
	}
	proofForm := url.Values{
		"mode": {"proof"}, "csrf_token": {csrf},
		"change": {"grant"}, "account_id": {strconv.Itoa(venueAccount.ID)},
	}
	proofs := server.installation.Authentication().Proofs()
	venueIssuer.SetIdentity(federationtest.Identity{Subject: "administrator", AuthTime: time.Now().Add(-time.Hour)})
	stale := oidcRoundTrip(t, client, server.url, "venue", venueIssuer, proofForm)
	if stale.StatusCode != http.StatusUnauthorized ||
		proofs.HasFreshProof(server.administrator.Token, auth.AuthorityGrant, venueAccount.ID) {
		t.Fatalf("proof with a stale auth_time = %d", stale.StatusCode)
	}
	if prompt, _ := venueIssuer.LastAuthorization(); prompt != "login" {
		t.Fatalf("proof prompt = %q, want login", prompt)
	}
	venueIssuer.SetIdentity(federationtest.Identity{Subject: "administrator", AuthTime: time.Now()})
	fresh := oidcRoundTrip(t, client, server.url, "venue", venueIssuer, proofForm)
	if fresh.StatusCode != http.StatusSeeOther ||
		!proofs.HasFreshProof(server.administrator.Token, auth.AuthorityGrant, venueAccount.ID) {
		t.Fatalf("proof with a fresh auth_time = %d", fresh.StatusCode)
	}
	if setsSession(fresh) {
		t.Fatal("a proof callback set a session")
	}

	// The proof through the conference provider fails: the Administrator
	// has no identity there.
	conferenceIssuer.SetIdentity(federationtest.Identity{Subject: "administrator", AuthTime: time.Now()})
	other := oidcRoundTrip(t, client, server.url, "conference", conferenceIssuer, url.Values{
		"mode": {"proof"}, "csrf_token": {csrf},
		"change": {"revoke"}, "account_id": {strconv.Itoa(venueAccount.ID)},
	})
	if other.StatusCode != http.StatusUnauthorized ||
		proofs.HasFreshProof(server.administrator.Token, auth.AuthorityRevoke, venueAccount.ID) {
		t.Fatalf("proof without an identity at the provider = %d", other.StatusCode)
	}
}

// TestOpenIDConnectProviderFaultsAreNotCharged proves that a fault of the
// provider uses no failure budget, and that a refused grant does.
func TestOpenIDConnectProviderFaultsAreNotCharged(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		options func(*federationtest.Options)
		charged int
	}{
		"token rate limit": {options: func(options *federationtest.Options) {
			options.TokenStatus = http.StatusTooManyRequests
		}},
		"refused client": {options: func(options *federationtest.Options) {
			options.TokenStatus, options.TokenError = http.StatusUnauthorized, "invalid_client"
		}},
		"key set not found": {options: func(options *federationtest.Options) {
			options.KeySetStatus = http.StatusNotFound
		}},
		"invalid grant": {options: func(options *federationtest.Options) {
			options.TokenStatus, options.TokenError = http.StatusBadRequest, "invalid_grant"
		}, charged: 1},
		"invalid request": {options: func(options *federationtest.Options) {
			options.TokenStatus, options.TokenError = http.StatusBadRequest, "invalid_request"
		}, charged: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, issuer := newFakeOIDCProvider(t, "conference")
			server := newFederationTestServer(t, adapter)
			issuer.SetOptions(test.options)
			client := federationBrowserClient(t)
			if status := oidcRoundTrip(t, client, server.url, "conference", issuer, nil).StatusCode; status != http.StatusUnauthorized {
				t.Fatalf("callback status = %d", status)
			}
			if count := clientFailures(server); count != test.charged {
				t.Fatalf("client failures = %d, want %d", count, test.charged)
			}
		})
	}
}
