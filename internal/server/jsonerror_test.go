package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// decodeJSONError reads the one error form of a JSON route and fails the
// test when the body is not exactly that form.
func decodeJSONError(t *testing.T, response *httptest.ResponseRecorder) jsonError {
	t.Helper()
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("error Content-Type = %q, want application/json", got)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("error Cache-Control = %q, want no-store", got)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &members); err != nil {
		t.Fatalf("error body is not one JSON object: %v", err)
	}
	for name := range members {
		switch name {
		case "code", "message", "request_id", "recorded":
		default:
			t.Fatalf("error body has unexpected member %q", name)
		}
	}
	var body jsonError
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	return body
}

func TestWriteJSONErrorWritesTheOneErrorForm(t *testing.T) {
	t.Parallel()
	response := httptest.NewRecorder()
	response.Header().Set("Content-Length", "99")
	writeJSONError(response, http.StatusConflict, jsonError{
		Code: "aborted", Message: "fixed message", RequestID: "request-1", Recorded: true,
	})
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusConflict)
	}
	if got := response.Header().Get("Content-Length"); got != "" {
		t.Fatalf("stale Content-Length = %q", got)
	}
	if got := response.Header().Get(requestIDHeader); got != "request-1" {
		t.Fatalf("request ID header = %q", got)
	}
	body := decodeJSONError(t, response)
	if body != (jsonError{
		Code: "aborted", Message: "fixed message", RequestID: "request-1", Recorded: true,
	}) {
		t.Fatalf("error body = %+v", body)
	}

	// recorded is absent, not false, when no receipt records the refusal.
	response = httptest.NewRecorder()
	writeJSONError(response, http.StatusInternalServerError, jsonError{
		Code: jsonCodeInternal, Message: "request failed",
	})
	var members map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &members); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if _, present := members["recorded"]; present {
		t.Fatalf("unrecorded error body = %s, want no recorded member", response.Body.String())
	}
}

func TestServeRouteErrorAnswersJSONRoutesInJSON(t *testing.T) {
	t.Parallel()
	contract := crewRoute()
	contract.jsonErrors = true
	handler := protectTestRoutes(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	}), map[string]routeContract{"/crew/json": contract, "/crew/page": backstagePageRoute()},
		interfacePolicy{listenerAddress: &net.TCPAddr{IP: net.IPv4zero, Port: 8080}})

	// Plain HTTP on a network listener refuses a Crew route. The JSON route
	// answers in the JSON form even when the request prefers HTML.
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/crew/json", http.NoBody)
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("JSON route over plain HTTP = %d, want %d", response.Code, http.StatusForbidden)
	}
	body := decodeJSONError(t, response)
	if body.Code != jsonCodePermissionDenied || body.Message != "secure transport required" ||
		body.Recorded {
		t.Fatalf("JSON route error = %+v", body)
	}

	// A route without the marker keeps the HTML recovery page.
	request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/crew/page", http.NoBody)
	request.Header.Set("Accept", "text/html")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if got := response.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("page route error Content-Type = %q, want the recovery page", got)
	}
}
