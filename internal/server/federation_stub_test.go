package server

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/federation"
	"github.com/dotwaffle/beamers/internal/operations"
)

// stubFederationProvider is a provider adapter that records each flow and
// returns the identity that the test sets.
type stubFederationProvider struct {
	id, issuer    string
	label         string
	allowCreation bool

	mu       sync.Mutex
	begun    map[string]federation.Flow
	finished []federation.Flow
	beginErr error
	finish   func(federation.Callback, federation.Flow) (federation.Identity, error)
}

func newStubFederationProvider(id, issuer string) *stubFederationProvider {
	provider := &stubFederationProvider{
		id: id, issuer: issuer, allowCreation: true,
		begun: make(map[string]federation.Flow),
	}
	provider.finish = func(federation.Callback, federation.Flow) (federation.Identity, error) {
		return federation.Identity{Issuer: issuer, Subject: "subject", DisplayName: "Stub Person"}, nil
	}
	return provider
}

func (provider *stubFederationProvider) ID() string     { return provider.id }
func (provider *stubFederationProvider) Issuer() string { return provider.issuer }
func (provider *stubFederationProvider) CallbackPath() string {
	return federation.CallbackPath(provider.id)
}

func (provider *stubFederationProvider) Public() federation.PublicProvider {
	return federation.PublicProvider{
		ID: provider.id, Label: cmp.Or(provider.label, "Stub "+provider.id), AllowAccountCreation: provider.allowCreation,
	}
}

func (provider *stubFederationProvider) Begin(_ context.Context, flow federation.Flow) (string, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.beginErr != nil {
		return "", provider.beginErr
	}
	provider.begun[flow.State] = flow
	return "https://" + provider.id + ".idp.example/authorize?state=" + url.QueryEscape(flow.State), nil
}

func (provider *stubFederationProvider) Finish(
	_ context.Context,
	callback federation.Callback,
	flow federation.Flow,
) (federation.Identity, error) {
	provider.mu.Lock()
	begun, found := provider.begun[flow.State]
	provider.finished = append(provider.finished, flow)
	finish := provider.finish
	provider.mu.Unlock()
	if !found || begun != flow {
		return federation.Identity{}, errors.New("flow values differ from the values of Begin")
	}
	return finish(callback, flow)
}

func (provider *stubFederationProvider) setFinish(
	finish func(federation.Callback, federation.Flow) (federation.Identity, error),
) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.finish = finish
}

type federationTestServer struct {
	url           string
	installation  *operations.Installation
	administrator auth.Session
	limiter       *authFailureLimiter
}

func newFederationTestServer(t *testing.T, providers ...federation.Provider) federationTestServer {
	t.Helper()
	registry, err := federation.NewRegistry(providers...)
	if err != nil {
		t.Fatalf("create federation registry: %v", err)
	}
	dataDir := t.TempDir()
	if err = operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	installation, err := operations.OpenInstallation(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := installation.Close(); closeErr != nil {
			t.Errorf("close installation: %v", closeErr)
		}
	})
	bootstrap, err := installation.Authentication().Accounts().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	administrator, err := installation.Authentication().Accounts().BootstrapAdministrator(
		t.Context(), bootstrap, "Ada Admin", "administrator password", auth.CrewSession,
	)
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	limiter := newAuthFailureLimiter(time.Now, nil)
	mux := newRouteMux()
	logger := slog.New(slog.DiscardHandler)
	registerFederationRoutes(mux, installation.Authentication(), registry, limiter, logger)
	if err = registerFrontendRoutes(mux, installation.Authentication(), limiter, nil, nil, logger, registry); err != nil {
		t.Fatalf("register frontend routes: %v", err)
	}
	registerAdministrationRoutes(mux, installation.Authentication(), nil, nil, nil, logger, limiter, registry)
	beamers := httptest.NewServer(protectInterfaces(mux, interfacePolicy{
		listenerAddress: &net.TCPAddr{IP: net.ParseIP("127.0.0.1")},
	}))
	t.Cleanup(beamers.Close)
	return federationTestServer{
		url: beamers.URL, installation: installation, administrator: administrator, limiter: limiter,
	}
}

// federationReply is the status, the headers and the cookies of a response
// whose body is closed.
type federationReply struct {
	StatusCode int
	Header     http.Header
	cookies    []*http.Cookie
}

func replyOf(response *http.Response) federationReply {
	return federationReply{
		StatusCode: response.StatusCode, Header: response.Header, cookies: response.Cookies(),
	}
}

// doFederationReply sends one request and closes the response body.
func doFederationReply(t *testing.T, client *http.Client, method, target, body string) federationReply {
	t.Helper()
	response := doFederationRequest(t, client, method, target, body)
	defer func() { _ = response.Body.Close() }()
	return replyOf(response)
}

// beginFederation starts a flow and returns its state. A mode of link or
// proof posts the form of a signed-in Account.
func beginFederation(
	t *testing.T,
	client *http.Client,
	baseURL, providerID string,
	form url.Values,
) (federationReply, string) {
	t.Helper()
	method, body := http.MethodGet, ""
	if form != nil {
		method, body = http.MethodPost, form.Encode()
	}
	target := baseURL + federation.BeginPath(providerID)
	request, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatalf("create begin request: %v", err)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", baseURL)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("begin federation: %v", err)
	}
	_ = response.Body.Close()
	reply := replyOf(response)
	location, err := url.Parse(reply.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse authorization location: %v", err)
	}
	return reply, location.Query().Get("state")
}

func finishFederation(
	t *testing.T,
	client *http.Client,
	baseURL, providerID, state string,
	extra url.Values,
) federationReply {
	t.Helper()
	query := url.Values{"state": {state}, "code": {"good-code"}}
	maps.Copy(query, extra)
	return doFederationReply(
		t, client, http.MethodGet,
		baseURL+federation.CallbackPath(providerID)+"?"+query.Encode(), "",
	)
}

func signedInFederationClient(t *testing.T, baseURL, sessionToken string) (*http.Client, string) {
	t.Helper()
	client := federationBrowserClient(t)
	base, _ := url.Parse(baseURL)
	csrf := strings.Repeat("A", 43)
	client.Jar.SetCookies(base, []*http.Cookie{
		{Name: sessionCookieName, Value: sessionToken, Path: "/"},
		{Name: csrfCookieName, Value: csrf, Path: "/"},
	})
	return client, csrf
}

// setsSession reports whether a reply sets a session cookie.
func setsSession(reply federationReply) bool {
	for _, cookie := range reply.cookies {
		if cookie.Name == sessionCookieName && cookie.Value != "" {
			return true
		}
	}
	return false
}

func identityExists(t *testing.T, server federationTestServer, issuer, subject string) bool {
	t.Helper()
	_, _, err := server.installation.Authentication().Federation().FederatedSignIn(
		t.Context(),
		auth.FederatedSignInInput{
			Provider: "probe", Issuer: issuer, Subject: subject, DisplayName: "Probe",
			Purpose: auth.PublicSession,
		},
	)
	switch {
	case errors.Is(err, auth.ErrRegistrationClosed):
		return false
	case err != nil:
		t.Fatalf("probe identity: %v", err)
	}
	return true
}
