package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDisplayRPCIsGone guards the removal of the Display Connect service
// (ADR 0064). Its procedures are not routed, and a new Display gets its
// credential only on the /display path.
func TestDisplayRPCIsGone(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	for _, procedure := range []string{"GetSnapshot", "Acknowledge"} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			"/beamers.display.v1.DisplayService/"+procedure, strings.NewReader("{}"))
		request.Header.Set("Content-Type", "application/json")
		request.AddCookie(&http.Cookie{Name: displayCookieName, Value: test.credentials["left"]})
		response := httptest.NewRecorder()
		test.application.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want %d", procedure, response.Code, http.StatusNotFound)
		}
	}

	page := test.get(t, "/display", "", nil)
	cookies := page.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("Enrollment page set no cookie")
	}
	for _, cookie := range cookies {
		if cookie.Path != "/display" {
			t.Errorf("Enrollment cookie %s has path %q, want /display", cookie.Name, cookie.Path)
		}
	}
}
