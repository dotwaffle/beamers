package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func programEntryRequest(t *testing.T, path, token string, headers map[string]string) *http.Request {
	t.Helper()
	request := localRequest(t, path)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	return request
}

// TestProgramStreamRefusesForeignRequestsBeforeOpening pins the Fetch
// Metadata rule of the Program event stream. Opening the stream marks the
// Control Owner connected, so the refusal comes before the stream opens:
// its plain body differs from the refusal of an unknown channel.
func TestProgramStreamRefusesForeignRequestsBeforeOpening(t *testing.T) {
	application, token, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	const path = "http://example.com/crew/program/41/events?event_id=1"
	cases := map[string]struct {
		headers map[string]string
		refused bool
	}{
		"non-browser client":   {},
		"same-origin":          {headers: map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://example.com"}},
		"same-site":            {headers: map[string]string{"Sec-Fetch-Site": "same-site"}, refused: true},
		"cross-site":           {headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, refused: true},
		"user navigation":      {headers: map[string]string{"Sec-Fetch-Site": "none"}, refused: true},
		"foreign Origin":       {headers: map[string]string{"Origin": "http://sibling.example.com"}, refused: true},
		"prefetch":             {headers: map[string]string{"Sec-Purpose": "prefetch;prerender"}, refused: true},
		"legacy prefetch":      {headers: map[string]string{"Purpose": "prefetch"}, refused: true},
		"same-origin prefetch": {headers: map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Purpose": "prefetch"}, refused: true},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			application.ServeHTTP(recorder, programEntryRequest(t, path, token, testCase.headers))
			body := strings.TrimSpace(recorder.Body.String())
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", recorder.Code)
			}
			want := "Program stream unavailable"
			if testCase.refused {
				want = "Program stream refused"
			}
			if body != want {
				t.Fatalf("body = %q, want %q", body, want)
			}
		})
	}
}

// TestProgramPageReadsWithoutMutating pins that the Program page no longer
// counts as a mutating read: while a drain refuses mutations, the page is
// still served.
func TestProgramPageReadsWithoutMutating(t *testing.T) {
	application, token, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	application.mu.Lock()
	application.rejectMutations = true
	application.mu.Unlock()
	recorder := httptest.NewRecorder()
	application.ServeHTTP(recorder, programEntryRequest(
		t, "http://example.com/crew/program/41?event_id=1", token, nil,
	))
	if recorder.Code == http.StatusServiceUnavailable {
		t.Fatalf("Program page during a drain = %d, want it served as a read", recorder.Code)
	}
}
