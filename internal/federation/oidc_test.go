package federation

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/federation/federationtest"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *testClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *testClock) Advance(duration time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(duration)
}

func newTestIssuer(t *testing.T) (*federationtest.Issuer, *testClock) {
	t.Helper()
	issuer, err := federationtest.NewIssuer("beamers-client", "host-only-secret")
	if err != nil {
		t.Fatalf("start fake issuer: %v", err)
	}
	t.Cleanup(issuer.Close)
	clock := &testClock{now: time.Now().UTC().Truncate(time.Second)}
	issuer.SetClock(clock.Now)
	return issuer, clock
}

func newTestOIDC(t *testing.T, issuer *federationtest.Issuer, clock *testClock) *OIDC {
	t.Helper()
	adapter, err := NewOIDC(OIDCConfig{
		ID: "conference", Label: "Conference", Issuer: issuer.URL(),
		ClientID: issuer.ClientID, ClientSecret: issuer.ClientSecret,
		CallbackURL:          "http://127.0.0.1/auth/federation/conference/callback",
		AllowAccountCreation: true,
	}, &http.Client{Timeout: 5 * time.Second}, clock.Now)
	if err != nil {
		t.Fatalf("create OpenID Connect adapter: %v", err)
	}
	return adapter
}

var testFlowCounter struct {
	sync.Mutex
	next int
}

func newTestFlow(proof bool) Flow {
	testFlowCounter.Lock()
	defer testFlowCounter.Unlock()
	testFlowCounter.next++
	suffix := strings.Repeat("v", 43) + string(rune('a'+testFlowCounter.next%26))
	return Flow{
		State: "state-" + suffix, Nonce: "nonce-" + suffix, Verifier: suffix, Proof: proof,
	}
}

// signInAt runs one flow through the fake provider.
func signInAt(t *testing.T, adapter *OIDC, issuer *federationtest.Issuer, flow Flow) (Identity, error) {
	t.Helper()
	authorizationURL, err := adapter.Begin(t.Context(), flow)
	if err != nil {
		return Identity{}, err
	}
	query, err := issuer.Authorize(authorizationURL)
	if err != nil {
		t.Fatalf("authorize at fake issuer: %v", err)
	}
	_, issuerPresent := query["iss"]
	return adapter.Finish(t.Context(), Callback{
		Code: query.Get("code"), Issuer: query.Get("iss"), IssuerPresent: issuerPresent,
	}, flow)
}

func TestOIDCSignsInWithPKCEAndNonce(t *testing.T) {
	t.Parallel()
	issuer, clock := newTestIssuer(t)
	adapter := newTestOIDC(t, issuer, clock)
	issuer.SetIdentity(federationtest.Identity{Subject: " Padded Subject ", Name: "Conference Person"})
	flow := newTestFlow(false)
	authorizationURL, err := adapter.Begin(t.Context(), flow)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	found, _ := url.Parse(authorizationURL)
	query := found.Query()
	if query.Get("state") != flow.State || query.Get("nonce") != flow.Nonce ||
		query.Get("code_challenge_method") != "S256" || query.Get("code_challenge") == "" ||
		query.Get("code_challenge") == flow.Verifier || query.Has("code_verifier") ||
		query.Has("client_secret") || query.Has("prompt") || query.Get("scope") != "openid profile" {
		t.Fatalf("authorization URL = %s", authorizationURL)
	}
	identity, err := signInAt(t, adapter, issuer, flow)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	if identity != (Identity{
		Issuer: issuer.URL(), Subject: " Padded Subject ", DisplayName: "Conference Person",
	}) {
		t.Fatalf("identity = %+v", identity)
	}
	if counts := issuer.Counts(); counts.Token != 1 || counts.Discovery != 1 {
		t.Fatalf("requests = %+v", counts)
	}
	issuer.SetIdentity(federationtest.Identity{Subject: "username-only", PreferredUsername: "conference-handle"})
	identity, err = signInAt(t, adapter, issuer, newTestFlow(false))
	if err != nil || identity.DisplayName != "conference-handle" {
		t.Fatalf("preferred_username fallback = %+v, %v", identity, err)
	}
}

func TestOIDCProofSendsPromptLoginAndNeedsAuthTime(t *testing.T) {
	t.Parallel()
	issuer, clock := newTestIssuer(t)
	adapter := newTestOIDC(t, issuer, clock)
	if _, err := signInAt(t, adapter, issuer, newTestFlow(true)); err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("proof without auth_time error = %v", err)
	}
	if prompt, _ := issuer.LastAuthorization(); prompt != "login" {
		t.Fatalf("proof prompt = %q", prompt)
	}
	authTime := clock.Now().Add(-time.Minute)
	issuer.SetIdentity(federationtest.Identity{Subject: "admin", AuthTime: authTime})
	identity, err := signInAt(t, adapter, issuer, newTestFlow(true))
	if err != nil || !identity.AuthTime.Equal(authTime) {
		t.Fatalf("proof identity = %+v, %v", identity, err)
	}
}

// issuedAt returns the iat claim that the fake issuer sets.
func issuedAt(claims map[string]any) int64 {
	value, _ := claims["iat"].(int64)
	return value
}

func TestOIDCRefusesInvalidResponses(t *testing.T) {
	t.Parallel()
	setClaims := func(change func(map[string]any)) func(*federationtest.Options) {
		return func(options *federationtest.Options) { options.Claims = change }
	}
	for name, test := range map[string]struct {
		options func(*federationtest.Options)
		finish  func(Callback, Flow) (Callback, Flow)
		accept  bool
	}{
		"issuer claim": {options: setClaims(func(claims map[string]any) { claims["iss"] = "https://other.example" })},
		"audience":     {options: setClaims(func(claims map[string]any) { claims["aud"] = "other-client" })},
		"several audiences without azp": {options: setClaims(func(claims map[string]any) {
			claims["aud"] = []string{"beamers-client", "other-client"}
		})},
		"several audiences with azp": {options: setClaims(func(claims map[string]any) {
			claims["aud"] = []string{"beamers-client", "other-client"}
			claims["azp"] = "beamers-client"
		}), accept: true},
		"azp of another client": {options: setClaims(func(claims map[string]any) { claims["azp"] = "other-client" })},
		"expired beyond skew": {options: setClaims(func(claims map[string]any) {
			claims["exp"] = issuedAt(claims) - 61
		})},
		"expired within skew": {options: setClaims(func(claims map[string]any) {
			claims["exp"] = issuedAt(claims) - 59
		}), accept: true},
		"not before beyond skew": {options: setClaims(func(claims map[string]any) {
			claims["nbf"] = issuedAt(claims) + 61
		})},
		"not before within skew": {options: setClaims(func(claims map[string]any) {
			claims["nbf"] = issuedAt(claims) + 59
		}), accept: true},
		"issuer claim in capitals": {options: setClaims(func(claims map[string]any) {
			claims["ISS"] = claims["iss"]
			delete(claims, "iss")
		})},
		"audience claim also in capitals": {options: setClaims(func(claims map[string]any) {
			claims["AUD"] = claims["aud"]
		})},
		"not before after the year 2262": {options: setClaims(func(claims map[string]any) {
			claims["nbf"] = 1e10
		})},
		"expiry after the year 9999": {options: setClaims(func(claims map[string]any) {
			claims["exp"] = maxNumericDate + 1
		})},
		"no expiry":         {options: setClaims(func(claims map[string]any) { delete(claims, "exp") })},
		"no issue time":     {options: setClaims(func(claims map[string]any) { delete(claims, "iat") })},
		"no subject":        {options: setClaims(func(claims map[string]any) { delete(claims, "sub") })},
		"empty subject":     {options: setClaims(func(claims map[string]any) { claims["sub"] = "" })},
		"numeric subject":   {options: setClaims(func(claims map[string]any) { claims["sub"] = 42 })},
		"long subject":      {options: setClaims(func(claims map[string]any) { claims["sub"] = strings.Repeat("s", 1025) })},
		"no nonce":          {options: setClaims(func(claims map[string]any) { delete(claims, "nonce") })},
		"other nonce":       {options: setClaims(func(claims map[string]any) { claims["nonce"] = "replayed" })},
		"unsigned":          {options: func(options *federationtest.Options) { options.UnsignedAlgorithm = "none" }},
		"client secret MAC": {options: func(options *federationtest.Options) { options.UnsignedAlgorithm = "HS256" }},
		"unknown key":       {options: func(options *federationtest.Options) { options.UnpublishedKey = true }},
		"bad signature":     {options: func(options *federationtest.Options) { options.AlterSignature = true }},
		"no ID Token":       {options: func(options *federationtest.Options) { options.OmitIDToken = true }},
		"client secret in the form": {
			options: func(options *federationtest.Options) { options.TokenAuthMethods = []string{"client_secret_post"} },
			accept:  true,
		},
		"verifier of another flow": {finish: func(callback Callback, flow Flow) (Callback, Flow) {
			flow.Verifier += "x"
			return callback, flow
		}},
		"iss parameter of another issuer": {finish: func(callback Callback, flow Flow) (Callback, Flow) {
			callback.Issuer, callback.IssuerPresent = "https://other.example", true
			return callback, flow
		}},
		"advertised iss parameter missing": {
			options: func(options *federationtest.Options) { options.IssuerParameter = true },
			finish: func(callback Callback, flow Flow) (Callback, Flow) {
				callback.Issuer, callback.IssuerPresent = "", false
				return callback, flow
			},
		},
		"advertised iss parameter present": {
			options: func(options *federationtest.Options) { options.IssuerParameter = true },
			accept:  true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			issuer, clock := newTestIssuer(t)
			if test.options != nil {
				issuer.SetOptions(test.options)
			}
			adapter := newTestOIDC(t, issuer, clock)
			flow := newTestFlow(false)
			authorizationURL, err := adapter.Begin(t.Context(), flow)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			query, err := issuer.Authorize(authorizationURL)
			if err != nil {
				t.Fatalf("authorize: %v", err)
			}
			_, issuerPresent := query["iss"]
			callback := Callback{Code: query.Get("code"), Issuer: query.Get("iss"), IssuerPresent: issuerPresent}
			if test.finish != nil {
				callback, flow = test.finish(callback, flow)
			}
			_, err = adapter.Finish(t.Context(), callback, flow)
			t.Logf("finish error: %v", err)
			switch {
			case test.accept && err != nil:
				t.Fatalf("valid response refused: %v", err)
			case !test.accept && err == nil:
				t.Fatal("invalid response accepted")
			case errors.Is(err, ErrUnavailable):
				t.Fatalf("a refused response counts as an outage: %v", err)
			}
		})
	}
}

func TestOIDCDiscoveryRefusesUnsafeProviders(t *testing.T) {
	t.Parallel()
	for name, options := range map[string]func(*federationtest.Options){
		"another issuer":        func(options *federationtest.Options) { options.DiscoveryIssuer = "https://other.example" },
		"issuer with a slash":   func(options *federationtest.Options) { options.DiscoveryIssuer = "SLASH" },
		"unsupported algorithm": func(options *federationtest.Options) { options.Algorithms = []string{"HS256", "RS384", "none"} },
		"no S256":               func(options *federationtest.Options) { options.ChallengeMethods = []string{"plain"} },
		"oversized":             func(options *federationtest.Options) { options.DiscoveryPadding = maxProviderResponseBytes },
		"server error":          func(options *federationtest.Options) { options.DiscoveryStatus = http.StatusInternalServerError },
		"not found":             func(options *federationtest.Options) { options.DiscoveryStatus = http.StatusNotFound },
		"plaintext authorization endpoint": func(options *federationtest.Options) {
			options.Endpoints = map[string]string{"authorization_endpoint": "http://login.conference.example/authorize"}
		},
		"plaintext token endpoint": func(options *federationtest.Options) {
			options.Endpoints = map[string]string{"token_endpoint": "http://login.conference.example/token"}
		},
		"plaintext key set": func(options *federationtest.Options) {
			options.Endpoints = map[string]string{"jwks_uri": "http://login.conference.example/jwks"}
		},
		"redirect":                func(options *federationtest.Options) { options.MoveDiscovery = true },
		"no client secret method": func(options *federationtest.Options) { options.TokenAuthMethods = []string{"private_key_jwt"} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			issuer, clock := newTestIssuer(t)
			issuer.SetOptions(func(found *federationtest.Options) {
				options(found)
				if found.DiscoveryIssuer == "SLASH" {
					found.DiscoveryIssuer = issuer.URL() + "/"
				}
			})
			adapter := newTestOIDC(t, issuer, clock)
			if _, err := adapter.Begin(t.Context(), newTestFlow(false)); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("begin error = %v, want %v", err, ErrUnavailable)
			}
		})
	}
}

func TestOIDCDiscoveryBacksOffAndRecovers(t *testing.T) {
	t.Parallel()
	issuer, clock := newTestIssuer(t)
	unavailable, _ := newTestIssuer(t)
	unavailable.SetOptions(func(options *federationtest.Options) { options.DiscoveryStatus = http.StatusServiceUnavailable })
	adapter := newTestOIDC(t, issuer, clock)
	other := newTestOIDC(t, unavailable, clock)
	issuer.SetOptions(func(options *federationtest.Options) { options.DiscoveryStatus = http.StatusServiceUnavailable })

	// Each wait is bounded, so a discovery that never ends fails the test.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := adapter.Begin(ctx, newTestFlow(false)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("begin during outage error = %v", err)
	}
	issuer.SetOptions(func(options *federationtest.Options) { options.DiscoveryStatus = 0 })
	if _, err := adapter.Begin(ctx, newTestFlow(false)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("begin during backoff error = %v", err)
	}
	if counts := issuer.Counts(); counts.Discovery != 1 {
		t.Fatalf("discovery requests during backoff = %d, want 1", counts.Discovery)
	}
	clock.Advance(oidcMinimumBackoff)
	var group sync.WaitGroup
	errs := make([]error, 8)
	for index := range errs {
		group.Go(func() {
			_, errs[index] = adapter.Begin(t.Context(), newTestFlow(false))
		})
	}
	group.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("begin after recovery: %v", err)
		}
	}
	if counts := issuer.Counts(); counts.Discovery != 2 {
		t.Fatalf("discovery requests after recovery = %d, want 2", counts.Discovery)
	}
	// Each provider is isolated: the other provider stays unavailable.
	if _, err := other.Begin(t.Context(), newTestFlow(false)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("other provider error = %v", err)
	}
}

func TestOIDCKeySetCacheRotationAndOutage(t *testing.T) {
	t.Parallel()
	issuer, clock := newTestIssuer(t)
	issuer.SetOptions(func(options *federationtest.Options) {
		options.Algorithms = []string{"RS256", "ES256", "EdDSA"}
	})
	adapter := newTestOIDC(t, issuer, clock)
	for attempt := range 2 {
		if _, err := signInAt(t, adapter, issuer, newTestFlow(false)); err != nil {
			t.Fatalf("sign in %d: %v", attempt, err)
		}
	}
	if counts := issuer.Counts(); counts.KeySet != 1 {
		t.Fatalf("key set requests with a warm cache = %d, want 1", counts.KeySet)
	}
	for _, algorithm := range []string{"ES256", "EdDSA"} {
		if err := issuer.RotateKey(algorithm); err != nil {
			t.Fatalf("rotate key: %v", err)
		}
		if _, err := signInAt(t, adapter, issuer, newTestFlow(false)); err != nil {
			t.Fatalf("sign in after rotation to %s: %v", algorithm, err)
		}
	}
	if counts := issuer.Counts(); counts.KeySet != 3 {
		t.Fatalf("key set requests after two rotations = %d, want 3", counts.KeySet)
	}
	if err := issuer.RotateKey("RS256"); err != nil {
		t.Fatalf("rotate key: %v", err)
	}
	issuer.SetOptions(func(options *federationtest.Options) { options.KeySetStatus = http.StatusBadGateway })
	if _, err := signInAt(t, adapter, issuer, newTestFlow(false)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("sign in during a key set outage error = %v, want %v", err, ErrUnavailable)
	}
}

func TestOIDCNeverRetriesTheCodeExchange(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		options     func(*federationtest.Options)
		unavailable bool
	}{
		"invalid grant": {options: func(options *federationtest.Options) {
			options.TokenStatus, options.TokenError = http.StatusBadRequest, "invalid_grant"
		}},
		"refused client": {options: func(options *federationtest.Options) {
			options.TokenStatus, options.TokenError = http.StatusUnauthorized, "invalid_client"
		}, unavailable: true},
		"forbidden": {options: func(options *federationtest.Options) {
			options.TokenStatus = http.StatusForbidden
		}, unavailable: true},
		"rate limit": {options: func(options *federationtest.Options) {
			options.TokenStatus = http.StatusTooManyRequests
		}, unavailable: true},
		"bad request without an error code": {options: func(options *federationtest.Options) {
			options.TokenStatus = http.StatusBadRequest
		}},
		"invalid request": {options: func(options *federationtest.Options) {
			options.TokenStatus, options.TokenError = http.StatusBadRequest, "invalid_request"
		}},
		"client fault in a bad request": {options: func(options *federationtest.Options) {
			options.TokenStatus, options.TokenError = http.StatusBadRequest, "invalid_client"
		}, unavailable: true},
		"provider fault in a bad request": {options: func(options *federationtest.Options) {
			options.TokenStatus, options.TokenError = http.StatusBadRequest, "temporarily_unavailable"
		}, unavailable: true},
		"provider fault": {options: func(options *federationtest.Options) {
			options.TokenStatus = http.StatusServiceUnavailable
		}, unavailable: true},
		"redirect": {options: func(options *federationtest.Options) {
			options.TokenRedirect = true
		}, unavailable: true},
		"oversized response": {options: func(options *federationtest.Options) {
			options.TokenPadding = maxProviderResponseBytes
		}, unavailable: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			issuer, clock := newTestIssuer(t)
			adapter := newTestOIDC(t, issuer, clock)
			issuer.SetOptions(test.options)
			_, err := signInAt(t, adapter, issuer, newTestFlow(false))
			if err == nil || errors.Is(err, ErrUnavailable) != test.unavailable {
				t.Fatalf("exchange error = %v, want unavailable %t", err, test.unavailable)
			}
			if counts := issuer.Counts(); counts.Token != 1 {
				t.Fatalf("token requests = %d, want 1", counts.Token)
			}
		})
	}
}

// TestOIDCKeySetFailuresAreOutages proves that each failure to fetch the
// key set is an outage of the provider, and that the error has no text of
// the response.
func TestOIDCKeySetFailuresAreOutages(t *testing.T) {
	t.Parallel()
	const marker = "key-set-response-marker"
	for name, test := range map[string]struct {
		options func(*federationtest.Options)
		timeout time.Duration
	}{
		"not found": {options: func(options *federationtest.Options) {
			options.KeySetStatus, options.KeySetBody = http.StatusNotFound, marker
		}},
		"not found with a key set body": {options: func(options *federationtest.Options) {
			options.KeySetStatus, options.KeySetBody = http.StatusNotFound, `{"keys": []}`
		}},
		"forbidden": {options: func(options *federationtest.Options) {
			options.KeySetStatus = http.StatusForbidden
		}},
		"server error": {options: func(options *federationtest.Options) {
			options.KeySetStatus, options.KeySetBody = http.StatusBadGateway, marker
		}},
		"not a key set": {options: func(options *federationtest.Options) {
			options.KeySetBody = marker
		}},
		"keys that are not objects": {options: func(options *federationtest.Options) {
			options.KeySetBody = `{"keys": ["` + marker + `"]}`
		}},
		"no keys member": {options: func(options *federationtest.Options) {
			options.KeySetBody = `{"marker": "` + marker + `"}`
		}},
		"redirect": {options: func(options *federationtest.Options) {
			options.KeySetRedirect = true
		}},
		"oversized response": {options: func(options *federationtest.Options) {
			options.KeySetPadding = maxProviderResponseBytes
		}},
		"no answer": {options: func(options *federationtest.Options) {
			options.KeySetDelay = time.Minute
		}, timeout: 500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			issuer, clock := newTestIssuer(t)
			issuer.SetOptions(test.options)
			adapter, err := NewOIDC(OIDCConfig{
				ID: "conference", Label: "Conference", Issuer: issuer.URL(),
				ClientID: issuer.ClientID, ClientSecret: issuer.ClientSecret,
				CallbackURL: "http://127.0.0.1/auth/federation/conference/callback",
			}, &http.Client{Timeout: cmp.Or(test.timeout, 5*time.Second)}, clock.Now)
			if err != nil {
				t.Fatalf("create OpenID Connect adapter: %v", err)
			}
			_, err = signInAt(t, adapter, issuer, newTestFlow(false))
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("sign in error = %v, want %v", err, ErrUnavailable)
			}
			if strings.Contains(err.Error(), marker) {
				t.Fatal("the error shows the key set response")
			}
		})
	}
}

// TestOIDCKeySetSkipsUnsupportedKeys proves that a key set with a key of a
// type or a curve that go-jose does not support still signs in with its
// other keys.
func TestOIDCKeySetSkipsUnsupportedKeys(t *testing.T) {
	t.Parallel()
	issuer, clock := newTestIssuer(t)
	issuer.SetOptions(func(options *federationtest.Options) {
		options.ExtraKeys = []string{
			`{"kty": "EC", "crv": "secp256k1", "alg": "ES256K", "kid": "secp256k1-key",` +
				` "x": "` + strings.Repeat("A", 43) + `", "y": "` + strings.Repeat("A", 43) + `"}`,
			`{"kty": "OKP", "crv": "Ed448", "kid": "ed448-key", "x": "` + strings.Repeat("A", 76) + `"}`,
		}
	})
	adapter := newTestOIDC(t, issuer, clock)
	if _, err := signInAt(t, adapter, issuer, newTestFlow(false)); err != nil {
		t.Fatalf("sign in with unsupported keys in the key set: %v", err)
	}
}

// TestOIDCKeySetFetchError proves that keySetClient gives a typed error
// without the response body for each failed fetch.
func TestOIDCKeySetFetchError(t *testing.T) {
	t.Parallel()
	const marker = "key-set-response-marker"
	issuer, _ := newTestIssuer(t)
	issuer.SetOptions(func(options *federationtest.Options) {
		options.KeySetStatus, options.KeySetBody = http.StatusNotFound, marker
	})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, issuer.URL()+"/jwks", http.NoBody)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	response, err := keySetClient(boundedClient(&http.Client{})).Do(request)
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("a key set status of 404 was accepted")
	}
	if !keySetFailure(err) || strings.Contains(err.Error(), marker) {
		t.Fatalf("key set error = %v, want a keySetFetchError without the body", err)
	}
}

// TestOIDCClientHasATimeout proves that a client without a timeout gets the
// default timeout, because go-oidc fetches the key set without the context
// of the callback.
func TestOIDCClientHasATimeout(t *testing.T) {
	t.Parallel()
	adapter, err := NewOIDC(OIDCConfig{
		ID: "conference", Label: "Conference", Issuer: "https://login.conference.example",
		ClientID: "client", ClientSecret: "secret",
		CallbackURL: "https://beamers.example/auth/federation/conference/callback",
	}, &http.Client{}, time.Now)
	if err != nil {
		t.Fatalf("create OpenID Connect adapter: %v", err)
	}
	if adapter.client.Timeout != defaultProviderTimeout {
		t.Fatalf("client timeout = %v, want %v", adapter.client.Timeout, defaultProviderTimeout)
	}
}

func TestOIDCConfigurationIsValidated(t *testing.T) {
	t.Parallel()
	valid := OIDCConfig{
		ID: "conference", Label: "Conference", Issuer: "https://login.conference.example",
		ClientID: "client", ClientSecret: "secret",
		CallbackURL: "https://beamers.example/auth/federation/conference/callback",
	}
	client := &http.Client{}
	if _, err := NewOIDC(valid, client, time.Now); err != nil {
		t.Fatalf("valid configuration refused: %v", err)
	}
	for name, change := range map[string]func(*OIDCConfig){
		"reserved SceneID ID": func(config *OIDCConfig) {
			config.ID = "sceneid"
			config.CallbackURL = "https://beamers.example/auth/federation/sceneid/callback"
		},
		"reserved PeeringDB ID": func(config *OIDCConfig) {
			config.ID = "peeringdb"
			config.CallbackURL = "https://beamers.example/auth/federation/peeringdb/callback"
		},
		"SceneID issuer": func(config *OIDCConfig) { config.Issuer = "https://id.scene.org" },
		"SceneID issuer in another spelling": func(config *OIDCConfig) {
			config.Issuer = "https://ID.Scene.org/oauth"
		},
		"SceneID issuer with a trailing dot": func(config *OIDCConfig) {
			config.Issuer = "https://id.scene.org./"
		},
		"invalid ID":       func(config *OIDCConfig) { config.ID = "Conference" },
		"empty label":      func(config *OIDCConfig) { config.Label = "" },
		"control in label": func(config *OIDCConfig) { config.Label = "Con\nference" },
		"long label":       func(config *OIDCConfig) { config.Label = strings.Repeat("L", 65) },
		"plaintext issuer": func(config *OIDCConfig) { config.Issuer = "http://login.conference.example" },
		"issuer query":     func(config *OIDCConfig) { config.Issuer = "https://login.conference.example?tenant=1" },
		"no client ID":     func(config *OIDCConfig) { config.ClientID = "" },
		"no client secret": func(config *OIDCConfig) { config.ClientSecret = "" },
		"callback of other ID": func(config *OIDCConfig) {
			config.CallbackURL = "https://beamers.example/auth/federation/other/callback"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := valid
			change(&config)
			_, err := NewOIDC(config, client, time.Now)
			if err == nil {
				t.Fatal("invalid configuration accepted")
			}
			if strings.Contains(err.Error(), config.ClientSecret) && config.ClientSecret != "" {
				t.Fatal("the error shows the client secret")
			}
		})
	}
	peeringDB, err := NewPeeringDB(Config{
		ClientID: "client", ClientSecret: "secret",
		CallbackURL: "https://beamers.example/auth/federation/peeringdb/callback",
	}, client, time.Now)
	if err != nil || peeringDB.ID() != PeeringDBProviderID || peeringDB.Issuer() != PeeringDBIssuer ||
		peeringDB.Public().Label != "PeeringDB" {
		t.Fatalf("PeeringDB preset = %+v, %v", peeringDB, err)
	}
}
