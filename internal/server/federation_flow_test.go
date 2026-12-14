package server

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/dotwaffle/beamers/internal/federation"
)

// TestFederationFlowsKeepTabsAndProvidersApart proves that each flow has its
// own binding cookie, that a callback of another provider cannot finish a
// flow and leaves it usable, and that the adapter receives the nonce and the
// verifier of its own flow.
func TestFederationFlowsKeepTabsAndProvidersApart(t *testing.T) {
	t.Parallel()
	alpha := newStubFederationProvider("alpha", "https://alpha.example")
	beta := newStubFederationProvider("beta", "https://beta.example")
	server := newFederationTestServer(t, alpha, beta)

	client := federationBrowserClient(t)
	_, first := beginFederation(t, client, server.url, "alpha", nil)
	_, second := beginFederation(t, client, server.url, "alpha", nil)
	_, third := beginFederation(t, client, server.url, "beta", nil)
	if first == "" || second == "" || third == "" || first == second {
		t.Fatalf("states = %q, %q and %q", first, second, third)
	}
	alpha.mu.Lock()
	firstFlow, secondFlow := alpha.begun[first], alpha.begun[second]
	alpha.mu.Unlock()
	if firstFlow.Nonce == "" || firstFlow.Verifier == "" || firstFlow.Proof ||
		firstFlow.Nonce == secondFlow.Nonce || firstFlow.Verifier == secondFlow.Verifier {
		t.Fatalf("flows = %+v and %+v", firstFlow, secondFlow)
	}

	// The browser sends the cookie of the alpha flow to the beta callback.
	base, _ := url.Parse(server.url + federation.CallbackPath("alpha"))
	var binding *http.Cookie
	for _, cookie := range client.Jar.Cookies(base) {
		if cookie.Name == federationCookieName(first) {
			binding = cookie
		}
	}
	if binding == nil {
		t.Fatal("the first flow has no binding cookie")
	}
	crossClient := federationBrowserClient(t)
	betaURL, _ := url.Parse(server.url + federation.CallbackPath("beta"))
	crossClient.Jar.SetCookies(betaURL, []*http.Cookie{{
		Name: binding.Name, Value: binding.Value, Path: federation.CallbackPath("beta"),
	}})
	if response := finishFederation(t, crossClient, server.url, "beta", first, nil); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-provider callback status = %d", response.StatusCode)
	}

	// The second tab finishes first, and then the first tab.
	if response := finishFederation(t, client, server.url, "alpha", second, nil); response.StatusCode != http.StatusSeeOther {
		t.Fatalf("second tab callback status = %d", response.StatusCode)
	}
	if response := finishFederation(t, client, server.url, "alpha", first, nil); response.StatusCode != http.StatusSeeOther {
		t.Fatalf("first tab callback after a cross-provider attempt status = %d", response.StatusCode)
	}
	// The flow of the other provider in the same browser is still usable.
	if response := finishFederation(t, client, server.url, "beta", third, nil); response.StatusCode != http.StatusSeeOther {
		t.Fatalf("beta tab callback status = %d", response.StatusCode)
	}
}

// TestFederationCallbackDispatchesFromStoredPurpose proves that a link flow
// never signs in or creates an Account, even when the callback carries no
// session.
func TestFederationCallbackDispatchesFromStoredPurpose(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	provider.setFinish(func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{Issuer: "https://alpha.example", Subject: "link-subject"}, nil
	})
	server := newFederationTestServer(t, provider)
	signedIn, csrf := signedInFederationClient(t, server.url, server.administrator.Token)
	response, state := beginFederation(t, signedIn, server.url, "alpha", url.Values{
		"mode": {"link"}, "csrf_token": {csrf},
	})
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("begin link status = %d", response.StatusCode)
	}
	// The callback arrives without the session that started the flow.
	stranger := federationBrowserClient(t)
	callbackURL, _ := url.Parse(server.url + federation.CallbackPath("alpha"))
	for _, cookie := range signedIn.Jar.Cookies(callbackURL) {
		if cookie.Name == federationCookieName(state) {
			stranger.Jar.SetCookies(callbackURL, []*http.Cookie{{
				Name: cookie.Name, Value: cookie.Value, Path: federation.CallbackPath("alpha"),
			}})
		}
	}
	finished := finishFederation(t, stranger, server.url, "alpha", state, nil)
	if finished.StatusCode != http.StatusUnauthorized {
		t.Fatalf("link callback without session status = %d", finished.StatusCode)
	}
	if setsSession(finished) {
		t.Fatal("a link callback set a session")
	}
	if identityExists(t, server, "https://alpha.example", "link-subject") {
		t.Fatal("a link callback without session created an identity")
	}
}

// TestFederationCallbackRefusesIdentityOfAnotherIssuer proves that an
// identity from outside the configured issuer creates nothing.
func TestFederationCallbackRefusesIdentityOfAnotherIssuer(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	provider.setFinish(func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{Issuer: "https://elsewhere.example", Subject: "subject"}, nil
	})
	server := newFederationTestServer(t, provider)
	client := federationBrowserClient(t)
	_, state := beginFederation(t, client, server.url, "alpha", nil)
	response := finishFederation(t, client, server.url, "alpha", state, nil)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("callback with another issuer status = %d", response.StatusCode)
	}
	if identityExists(t, server, "https://elsewhere.example", "subject") {
		t.Fatal("an identity of another issuer was created")
	}
}

// TestFederationBeginBoundsPendingFlowsPerClient proves that one client
// cannot hold more than its share of pending sign-in flows, and that a
// start that the provider cannot serve holds no place.
func TestFederationBeginBoundsPendingFlowsPerClient(t *testing.T) {
	t.Parallel()
	provider := newStubFederationProvider("alpha", "https://alpha.example")
	server := newFederationTestServer(t, provider)
	client := federationBrowserClient(t)
	limit := defaultFederationPoolLimits[federationSignInPool].perClient

	provider.mu.Lock()
	provider.beginErr = federation.ErrUnavailable
	provider.mu.Unlock()
	for attempt := range limit + 1 {
		response, _ := beginFederation(t, client, server.url, "alpha", nil)
		if response.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("begin %d with an unavailable provider status = %d", attempt, response.StatusCode)
		}
	}
	provider.mu.Lock()
	provider.beginErr = nil
	provider.mu.Unlock()
	for attempt := range limit {
		if response, _ := beginFederation(t, client, server.url, "alpha", nil); response.StatusCode != http.StatusSeeOther {
			t.Fatalf("begin %d status = %d", attempt, response.StatusCode)
		}
	}
	response, _ := beginFederation(t, client, server.url, "alpha", nil)
	if response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Retry-After") == "" {
		t.Fatalf("begin over the per-client limit status = %d, Retry-After %q",
			response.StatusCode, response.Header.Get("Retry-After"))
	}
	// A signed-in Account still starts a link: the reserved pool is apart.
	signedIn, csrf := signedInFederationClient(t, server.url, server.administrator.Token)
	link, _ := beginFederation(t, signedIn, server.url, "alpha", url.Values{
		"mode": {"link"}, "csrf_token": {csrf},
	})
	if link.StatusCode != http.StatusSeeOther {
		t.Fatalf("link start beside a full sign-in share status = %d", link.StatusCode)
	}
}
