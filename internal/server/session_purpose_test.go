package server

import (
	"crypto/rand"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

const purposeTestPassword = "administrator correct horse"

// purposeTestRoutes returns a public sign-in route, a public route and a Crew
// route over a real authentication service with one Administrator. The two
// routes answer with "administrator" or "attendee" for the session that the
// request carries.
func purposeTestRoutes(t *testing.T, policy interfacePolicy) http.Handler {
	t.Helper()
	dataDir := t.TempDir()
	host := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(host, dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(host, dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close storage: %v", closeErr)
		}
	})
	service, err := auth.New(storage, auth.Config{
		Now: time.Now, Random: rand.Reader, BootstrapTTL: time.Hour, SessionTTL: time.Hour,
		RecoveryTokenTTL: 15 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create authentication service: %v", err)
	}
	bootstrap, err := service.Accounts().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	if _, err = service.Accounts().BootstrapAdministrator(
		t.Context(), bootstrap, "Ada Admin", purposeTestPassword, auth.CrewSession,
	); err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}

	signIn := func(response http.ResponseWriter, request *http.Request) {
		session, signInErr := service.Sessions().SignIn(
			request.Context(), "Ada Admin", purposeTestPassword, requestSessionPurpose(request),
		)
		if signInErr != nil {
			http.Error(response, signInErr.Error(), http.StatusInternalServerError)
			return
		}
		setSessionCookie(response, request, session)
	}
	whoAmI := func(response http.ResponseWriter, request *http.Request) {
		cookie, cookieErr := sessionCookie(request)
		if cookieErr != nil {
			http.Error(response, "no session cookie", http.StatusUnauthorized)
			return
		}
		account, authErr := service.Sessions().Authenticate(request.Context(), cookie.Value)
		if authErr != nil {
			http.Error(response, "no session", http.StatusUnauthorized)
			return
		}
		if account.Administrator {
			_, _ = response.Write([]byte("administrator"))
			return
		}
		_, _ = response.Write([]byte("attendee"))
	}
	routes := newRouteMux()
	routes.HandleFunc("/sign-in", publicRoute(), signIn)
	routes.HandleFunc("/public", publicRoute(), whoAmI)
	routes.HandleFunc("/crew", crewRoute(), whoAmI)
	return protectInterfaces(routes, policy)
}

// purposeTestRequest sends one request from a remote client and returns the
// response.
func purposeTestRequest(
	t *testing.T,
	handler http.Handler,
	method, target string,
	cookies ...*http.Cookie,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody)
	request.RemoteAddr = "192.0.2.10:1234"
	if request.URL.Scheme == "https" {
		request.TLS = &tls.ConnectionState{}
	}
	if method == http.MethodPost {
		request.Header.Set("Origin", request.URL.Scheme+"://"+request.URL.Host)
	}
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func purposeTestSessionCookie(t *testing.T, recorder *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	response := recorder.Result()
	defer func() { _ = response.Body.Close() }()
	cookies := response.Cookies()
	if response.StatusCode != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("sign-in response = %d with %d cookies, want one session cookie",
			response.StatusCode, len(cookies))
	}
	return cookies[0]
}

func purposeTestAnswer(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	if recorder.Code == http.StatusUnauthorized {
		return "signed out"
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("response status = %d", recorder.Code)
	}
	return recorder.Body.String()
}

// TestPlainHTTPSignInNeverCarriesCrewAuthority proves the session rules of
// ADR 0065 through the interface policy: a sign-in over plain HTTP gives a
// public session, a Crew route accepts only a Crew session, and a public
// session token gains nothing when it travels in the Crew cookie.
func TestPlainHTTPSignInNeverCarriesCrewAuthority(t *testing.T) {
	t.Parallel()
	handler := purposeTestRoutes(t, interfacePolicy{
		listenerAddress: &net.TCPAddr{IP: net.IPv4zero, Port: 8080},
	})

	public := purposeTestSessionCookie(t, purposeTestRequest(
		t, handler, http.MethodPost, "http://beamers.test/sign-in",
	))
	if public.Name != publicSessionCookieName || public.Secure {
		t.Fatalf("plain HTTP sign-in cookie = %q secure %t, want the public cookie", public.Name, public.Secure)
	}
	crew := purposeTestSessionCookie(t, purposeTestRequest(
		t, handler, http.MethodPost, "https://beamers.test/sign-in",
	))
	if crew.Name != sessionCookieName || !crew.Secure {
		t.Fatalf("HTTPS sign-in cookie = %q secure %t, want the Secure Crew cookie", crew.Name, crew.Secure)
	}
	replayed := &http.Cookie{Name: sessionCookieName, Value: public.Value}

	for _, test := range []struct {
		name    string
		target  string
		cookies []*http.Cookie
		want    string
	}{
		{"public session on a public route", "http://beamers.test/public", []*http.Cookie{public}, "attendee"},
		{"public session on a Crew route", "https://beamers.test/crew", []*http.Cookie{public}, "signed out"},
		{"public token in the Crew cookie on a Crew route", "https://beamers.test/crew", []*http.Cookie{replayed}, "signed out"},
		{"public token in the Crew cookie on a public route", "https://beamers.test/public", []*http.Cookie{replayed}, "attendee"},
		{"Crew session on a Crew route", "https://beamers.test/crew", []*http.Cookie{crew}, "administrator"},
		{"Crew session on a public route", "https://beamers.test/public", []*http.Cookie{crew}, "administrator"},
		{"both sessions on a public route", "https://beamers.test/public", []*http.Cookie{public, crew}, "administrator"},
		{"both sessions on a Crew route", "https://beamers.test/crew", []*http.Cookie{public, crew}, "administrator"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := purposeTestAnswer(t, purposeTestRequest(t, handler, http.MethodGet, test.target, test.cookies...))
			if got != test.want {
				t.Fatalf("answer = %q, want %q", got, test.want)
			}
		})
	}
}

// TestSessionPurposeFollowsTheCrewTransportRules proves which transports
// start a Crew session.
func TestSessionPurposeFollowsTheCrewTransportRules(t *testing.T) {
	t.Parallel()
	everyAddress := &net.TCPAddr{IP: net.IPv4zero, Port: 8080}
	loopback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	proxy := netip.MustParsePrefix("192.0.2.10/32")
	for _, test := range []struct {
		name      string
		policy    interfacePolicy
		target    string
		forwarded string
		want      string
	}{
		{"plain HTTP", interfacePolicy{listenerAddress: everyAddress}, "http://beamers.test/sign-in", "", publicSessionCookieName},
		{"HTTPS", interfacePolicy{listenerAddress: everyAddress}, "https://beamers.test/sign-in", "", sessionCookieName},
		{"loopback listener", interfacePolicy{listenerAddress: loopback}, "http://beamers.test/sign-in", "", sessionCookieName},
		{
			"insecure Crew mode", interfacePolicy{listenerAddress: everyAddress, allowInsecureCrew: true},
			"http://beamers.test/sign-in", "", sessionCookieName,
		},
		{
			"insecure Display mode", interfacePolicy{listenerAddress: everyAddress, allowInsecureDisplay: true},
			"http://beamers.test/sign-in", "", publicSessionCookieName,
		},
		{
			"insecure Crew mode on the public listener",
			interfacePolicy{listenerAddress: everyAddress, allowInsecureCrew: true, publicOnly: true},
			"http://beamers.test/sign-in", "", publicSessionCookieName,
		},
		{
			"HTTPS at a trusted proxy",
			interfacePolicy{listenerAddress: everyAddress, trustedProxies: []netip.Prefix{proxy}},
			"http://beamers.test/sign-in", "https", sessionCookieName,
		},
		{
			"plain HTTP at a trusted proxy",
			interfacePolicy{listenerAddress: everyAddress, trustedProxies: []netip.Prefix{proxy}},
			"http://beamers.test/sign-in", "http", publicSessionCookieName,
		},
		{
			"forwarded HTTPS from an untrusted peer", interfacePolicy{listenerAddress: everyAddress},
			"http://beamers.test/sign-in", "https", publicSessionCookieName,
		},
		{
			"a second forwarded scheme at a trusted proxy",
			interfacePolicy{listenerAddress: everyAddress, trustedProxies: []netip.Prefix{proxy}},
			"http://beamers.test/sign-in", "https\nhttp", publicSessionCookieName,
		},
		{
			"a forwarded scheme list at a trusted proxy",
			interfacePolicy{listenerAddress: everyAddress, trustedProxies: []netip.Prefix{proxy}},
			"http://beamers.test/sign-in", "https, http", publicSessionCookieName,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			handler := purposeTestRoutes(t, test.policy)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, test.target, http.NoBody)
			request.RemoteAddr = "192.0.2.10:1234"
			if request.URL.Scheme == "https" {
				request.TLS = &tls.ConnectionState{}
			}
			scheme := request.URL.Scheme
			// Each line of forwarded is one X-Forwarded-Proto header line.
			for line := range strings.SplitSeq(test.forwarded, "\n") {
				if line != "" {
					request.Header.Add("X-Forwarded-Proto", line)
				}
			}
			if len(test.policy.trustedProxies) != 0 && test.forwarded == "https" {
				scheme = "https"
			}
			request.Header.Set("Origin", scheme+"://"+request.URL.Host)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			cookie := purposeTestSessionCookie(t, recorder)
			if cookie.Name != test.want {
				t.Fatalf("session cookie = %q, want %q", cookie.Name, test.want)
			}
		})
	}
}

// TestSignOutSeesEachSessionCookie proves that a sign-out finds each session
// token of a request, also when the request carries two cookies of one name.
func TestSignOutSeesEachSessionCookie(t *testing.T) {
	t.Parallel()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/sign-out", http.NoBody)
	for _, cookie := range []*http.Cookie{
		{Name: sessionCookieName, Value: "crew-one"},
		{Name: sessionCookieName, Value: "crew-two"},
		{Name: publicSessionCookieName, Value: "public-one"},
		{Name: publicSessionCookieName, Value: "public-two"},
		{Name: csrfCookieName, Value: "not-a-session"},
	} {
		request.AddCookie(cookie)
	}
	got := sessionTokens(request)
	want := []string{"crew-one", "crew-two", "public-one", "public-two"}
	if !slices.Equal(got, want) {
		t.Fatalf("session tokens = %v, want %v", got, want)
	}

	// The standard parser gives up on a request with very many cookies. A
	// sign-out must still find the session.
	crowded := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/sign-out", http.NoBody)
	for index := range 4000 {
		crowded.AddCookie(&http.Cookie{Name: "filler" + strconv.Itoa(index), Value: "x"})
	}
	crowded.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "crew-one"})
	if len(crowded.Cookies()) != 0 {
		t.Fatal("the standard parser read a request with 4000 cookies; the test needs more")
	}
	if got = sessionTokens(crowded); !slices.Equal(got, []string{"crew-one"}) {
		t.Fatalf("session tokens of a request with very many cookies = %v", got)
	}
	// The standard parser accepts a space before "=", so a sign-out must
	// find that session too.
	spaced := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/sign-out", http.NoBody)
	spaced.Header.Set("Cookie", sessionCookieName+" =crew-one; "+publicSessionCookieName+" = public-one")
	if cookie, err := spaced.Cookie(sessionCookieName); err != nil || cookie.Value != "crew-one" {
		t.Fatalf("the standard parser read %v, %v; the test needs it to accept the name", cookie, err)
	}
	if got = sessionTokens(spaced); !slices.Equal(got, []string{"crew-one", "public-one"}) {
		t.Fatalf("session tokens with a space before the equals sign = %v", got)
	}
}
