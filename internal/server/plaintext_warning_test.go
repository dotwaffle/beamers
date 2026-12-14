package server

import (
	"bytes"
	"crypto/tls"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/federation"
)

// TestAccountPagesWarnOverPlainHTTP proves the page warning of ADR 0065: an
// HTML page for sign-in, registration, recovery, Voting or uploads shows a
// warning when a network peer can read the request. Other pages, JSON
// responses and encrypted requests carry none.
func TestAccountPagesWarnOverPlainHTTP(t *testing.T) {
	t.Parallel()
	everyAddress := &net.TCPAddr{IP: net.IPv4zero, Port: 8080}
	loopback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	proxy := []netip.Prefix{netip.MustParsePrefix("192.0.2.10/32")}
	for _, test := range []struct {
		name      string
		policy    interfacePolicy
		target    string
		peer      string
		forwarded string
		json      bool
		demo      bool
		want      bool
	}{
		{name: "plain HTTP", policy: interfacePolicy{listenerAddress: everyAddress}, target: "http://beamers.test/sign-in", want: true},
		{name: "HTTPS", policy: interfacePolicy{listenerAddress: everyAddress}, target: "https://beamers.test/sign-in"},
		{name: "another page over plain HTTP", policy: interfacePolicy{listenerAddress: everyAddress}, target: "http://beamers.test/schedule"},
		{name: "JSON over plain HTTP", policy: interfacePolicy{listenerAddress: everyAddress}, target: "http://beamers.test/sign-in", json: true},
		{
			name:   "plain HTTP at a trusted proxy",
			policy: interfacePolicy{listenerAddress: everyAddress, trustedProxies: proxy},
			target: "http://beamers.test/sign-in", forwarded: "http", want: true,
		},
		{
			name:   "HTTPS at a trusted proxy",
			policy: interfacePolicy{listenerAddress: everyAddress, trustedProxies: proxy},
			target: "http://beamers.test/sign-in", forwarded: "https",
		},
		{
			name:   "a request from this host",
			policy: interfacePolicy{listenerAddress: loopback}, target: "http://localhost/sign-in",
			peer: "127.0.0.1:4000",
		},
		{
			name:   "a proxy on this host that is not trusted",
			policy: interfacePolicy{listenerAddress: loopback}, target: "http://beamers.test/sign-in",
			peer: "127.0.0.1:4000", forwarded: "http", want: true,
		},
		{
			// Demo mode has its own warning on every page.
			name:   "demo mode",
			policy: interfacePolicy{listenerAddress: everyAddress, demo: true}, target: "http://beamers.test/sign-in",
			demo: true,
		},
		{
			name:   "a remote peer on a loopback listener",
			policy: interfacePolicy{listenerAddress: loopback}, target: "http://beamers.test/sign-in",
			want: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			handler := protectTestRoutes(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
				if test.json {
					response.Header().Set("Content-Type", "application/json")
					_, _ = response.Write([]byte(`{"body":"<body>"}`))
					return
				}
				response.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = response.Write([]byte("<!doctype html><html><body><main>Form</main></body></html>"))
			}), map[string]routeContract{
				"/sign-in":  accountPageRoute(),
				"/schedule": browserPageRoute(),
			}, test.policy)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, test.target, http.NoBody)
			request.RemoteAddr = "192.0.2.10:1234"
			if test.peer != "" {
				request.RemoteAddr = test.peer
			}
			if request.URL.Scheme == "https" {
				request.TLS = &tls.ConnectionState{}
			}
			if test.forwarded != "" {
				request.Header.Set("X-Forwarded-Proto", test.forwarded)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusOK {
				t.Fatalf("response status = %d", response.Code)
			}
			if got := strings.Contains(body, plaintextPageWarning) && strings.Contains(body, `role="alert"`); got != test.want {
				t.Fatalf("page warning shown = %t, want %t; body %q", got, test.want, body)
			}
			// The warning is for the page only. ADR 0030 keeps its header for
			// the insecure modes.
			if header := response.Header().Get("Warning"); (header != "") != test.demo {
				t.Fatalf("Warning header = %q", header)
			}
		})
	}
}

// TestAccountErrorPagesWarnOverPlainHTTP proves that the page which replaces
// a refused request on an Account route also carries the warning.
func TestAccountErrorPagesWarnOverPlainHTTP(t *testing.T) {
	t.Parallel()
	handler := protectTestRoutes(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		http.Error(response, "forbidden", http.StatusForbidden)
	}), map[string]routeContract{"/sign-in": accountPageRoute()}, interfacePolicy{
		listenerAddress: &net.TCPAddr{IP: net.IPv4zero, Port: 8080},
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://beamers.test/sign-in", http.NoBody)
	request.RemoteAddr = "192.0.2.10:1234"
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != http.StatusForbidden || !strings.Contains(body, "<html") {
		t.Fatalf("refused request = %d %q, want the browser error page", response.Code, body)
	}
	if !strings.Contains(body, plaintextPageWarning) {
		t.Fatalf("browser error page has no plain HTTP warning: %q", body)
	}
}

// countingResponse counts the writes that reach the client.
type countingResponse struct {
	http.ResponseWriter
	writes int
}

func (response *countingResponse) WriteHeader(status int) {
	response.writes++
	response.ResponseWriter.WriteHeader(status)
}

func (response *countingResponse) Write(content []byte) (int, error) {
	response.writes++
	return response.ResponseWriter.Write(content)
}

// TestAPanicSendsNoBufferedWarningPage proves that a handler which panics
// under the warning wrapper sends nothing, so the server aborts the request.
func TestAPanicSendsNoBufferedWarningPage(t *testing.T) {
	t.Parallel()
	handler := protectTestRoutes(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = response.Write([]byte("<html><body>partial"))
		panic("handler fault")
	}), map[string]routeContract{"/sign-in": accountPageRoute()}, interfacePolicy{
		listenerAddress: &net.TCPAddr{IP: net.IPv4zero, Port: 8080},
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://beamers.test/sign-in", http.NoBody)
	request.RemoteAddr = "192.0.2.10:1234"
	request.Header.Set("Accept", "text/html")
	response := &countingResponse{ResponseWriter: httptest.NewRecorder()}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic did not reach the server")
			}
		}()
		handler.ServeHTTP(response, request)
	}()
	if response.writes != 0 {
		t.Fatalf("a handler that panicked sent %d writes, want none", response.writes)
	}
}

// TestAccountRoutesCarryThePlainHTTPWarning proves that the routes for
// sign-in, registration, recovery, the Profile, Voting and uploads are the
// ones that warn, and that a stream does not.
func TestAccountRoutesCarryThePlainHTTPWarning(t *testing.T) {
	t.Parallel()
	routes := newRouteMux()
	logger := slog.New(slog.DiscardHandler)
	if err := registerFrontendRoutes(routes, nil, nil, nil, nil, logger, nil); err != nil {
		t.Fatalf("register frontend routes: %v", err)
	}
	registerVotingRoutes(routes, nil, nil, nil, nil, nil, logger)
	registerEntryRoutes(routes, nil, nil, nil, nil, nil, nil, nil, nil, logger, nil)
	sceneID, err := federation.NewSceneID(federation.Config{
		ClientID: "client", ClientSecret: "secret",
		CallbackURL: "https://beamers.example/auth/federation/sceneid/callback",
	}, http.DefaultClient)
	if err != nil {
		t.Fatalf("create SceneID adapter: %v", err)
	}
	registry, err := federation.NewRegistry(sceneID)
	if err != nil {
		t.Fatalf("create federation registry: %v", err)
	}
	registerFederationRoutes(routes, nil, registry, nil, logger)
	for pattern, want := range map[string]bool{
		"/sign-in":            true,
		"/register":           true,
		"/recover":            true,
		"/profile":            true,
		"/voting":             true,
		"/voting/{sessionID}": true,
		"/my-participation":   true,
		"/submissions/{eventID}/entries/{entryID}/upload":         true,
		"/submissions/{eventID}/presentations/{sessionID}/upload": true,
		"/auth/federation/sceneid/begin":                          true,
		"/auth/federation/sceneid/callback":                       true,
		"/voting/{sessionID}/events":                              false,
		"/{$}":                                                    false,
		"/setup":                                                  false,
		"/backstage":                                              false,
	} {
		contract, registered := routes.contracts[pattern]
		if !registered {
			t.Errorf("route %q is not registered", pattern)
			continue
		}
		if contract.plaintextWarning != want {
			t.Errorf("route %q plain HTTP warning = %t, want %t", pattern, contract.plaintextWarning, want)
		}
	}
}

// TestStartupWarnsForEachPlainHTTPListener proves the startup warning of
// ADR 0065: one line for a non-loopback listener that serves the Account
// routes over plain HTTP, and none with TLS, on loopback, or with a trusted
// proxy.
func TestStartupWarnsForEachPlainHTTPListener(t *testing.T) {
	t.Parallel()
	everyAddress := &net.TCPAddr{IP: net.IPv4zero, Port: 8080}
	loopback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	proxy := []netip.Prefix{netip.MustParsePrefix("192.0.2.10/32")}
	for _, test := range []struct {
		name    string
		address net.Addr
		tls     bool
		proxies []netip.Prefix
		want    int
	}{
		{"plain HTTP on every address", everyAddress, false, nil, 1},
		{"TLS", everyAddress, true, nil, 0},
		{"loopback", loopback, false, nil, 0},
		{"trusted proxy", everyAddress, false, proxy, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var output bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&output, nil))
			warnPlaintextAccountRoutes(logger, test.address, test.tls, test.proxies)
			if got := strings.Count(output.String(), "level=WARN"); got != test.want {
				t.Fatalf("warnings = %d, want %d: %q", got, test.want, output.String())
			}
			if test.want == 1 && !strings.Contains(output.String(), test.address.String()) {
				t.Fatalf("warning does not name the listener: %q", output.String())
			}
		})
	}
}
