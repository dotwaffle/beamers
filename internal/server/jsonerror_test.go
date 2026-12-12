package server

import (
	"context"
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

// jsonTestApplication serves one JSON route and one HTML page route behind
// protectInterfaces and the application lifecycle checks.
func jsonTestApplication(setup func(*application)) http.Handler {
	jsonContract := crewRoute()
	jsonContract.jsonErrors = true
	routes := newRouteMux()
	ok := func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	}
	routes.HandleFunc("/crew/json/{id}", jsonContract, ok)
	routes.HandleFunc("/crew/page", backstagePageRoute(), ok)
	app := &application{
		handler: routes, accepting: true,
		cancels:    make(map[uint64]context.CancelCauseFunc),
		persistent: make(map[uint64]bool),
		drained:    closedChannel(),
	}
	if setup != nil {
		setup(app)
	}
	return protectInterfaces(app, interfacePolicy{
		listenerAddress: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080},
	})
}

func TestJSONRoutesMintTheirOwnRequestID(t *testing.T) {
	t.Parallel()
	handler := protectTestRoutes(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if requestIDFrom(request) == "" {
			t.Error("handler sees no request ID")
		}
		response.WriteHeader(http.StatusNoContent)
	}), map[string]routeContract{"/crew/json": {kind: crewInterface, jsonErrors: true}},
		interfacePolicy{listenerAddress: &net.TCPAddr{IP: net.IPv4zero, Port: 8080}})

	seen := map[string]bool{}
	for range 2 {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/crew/json", http.NoBody)
		request.Header.Set(requestIDHeader, "inbound-id")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		body := decodeJSONError(t, response)
		if body.RequestID == "" || body.RequestID == "inbound-id" ||
			response.Header().Get(requestIDHeader) != body.RequestID {
			t.Fatalf("request ID body %q, header %q", body.RequestID, response.Header().Get(requestIDHeader))
		}
		seen[body.RequestID] = true
	}
	if len(seen) != 2 {
		t.Fatalf("two requests got request IDs %v, want two distinct IDs", seen)
	}

	// A route without the marker mints no ID.
	plain := protectTestRoutes(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	}), map[string]routeContract{"/crew/plain": crewRoute()},
		interfacePolicy{listenerAddress: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/crew/plain", http.NoBody)
	response := httptest.NewRecorder()
	plain.ServeHTTP(response, request)
	if got := response.Header().Get(requestIDHeader); got != "" {
		t.Fatalf("plain route request ID = %q, want none", got)
	}
}

func TestUnmatchedPathsAnswerJSONWhenTheRequestPrefersIt(t *testing.T) {
	t.Parallel()
	handler := jsonTestApplication(nil)
	cases := []struct {
		accept      string
		contentType string
	}{
		{accept: "application/json", contentType: "application/json"},
		{accept: "application/json, text/html;q=0", contentType: "application/json"},
		{accept: "text/html, application/json", contentType: "text/html; charset=utf-8"},
		{accept: "", contentType: "text/plain; charset=utf-8"},
	}
	for _, test := range cases {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/nowhere", http.NoBody)
		if test.accept != "" {
			request.Header.Set("Accept", test.accept)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("Accept %q: status = %d, want %d", test.accept, response.Code, http.StatusNotFound)
		}
		if got := response.Header().Get("Content-Type"); got != test.contentType {
			t.Fatalf("Accept %q: Content-Type = %q, want %q", test.accept, got, test.contentType)
		}
		if got := response.Header().Get("X-Beamers-Maintenance"); got != "" {
			t.Fatalf("Accept %q: maintenance header %q on an unmatched path", test.accept, got)
		}
		if test.contentType == "application/json" {
			body := decodeJSONError(t, response)
			if body.Code != jsonCodeNotFound || body.RequestID == "" {
				t.Fatalf("Accept %q: body = %+v", test.accept, body)
			}
		}
	}
}

func TestApplicationUnmatchedPathAnswersJSON(t *testing.T) {
	t.Parallel()
	app := &application{handler: newRouteMux()}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/nowhere", http.NoBody)
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNotFound)
	}
	if body := decodeJSONError(t, response); body.Code != jsonCodeNotFound || body.RequestID == "" {
		t.Fatalf("body = %+v", body)
	}
}

func TestPublicListenerRefusesJSONRoutesInJSON(t *testing.T) {
	t.Parallel()
	handler := protectTestRoutes(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	}), map[string]routeContract{"/crew/json": {kind: crewInterface, jsonErrors: true}},
		interfacePolicy{listenerAddress: &net.TCPAddr{IP: net.IPv4zero, Port: 8081}, publicOnly: true})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/crew/json", http.NoBody)
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNotFound)
	}
	body := decodeJSONError(t, response)
	if body.Code != jsonCodeNotFound || body.RequestID == "" ||
		response.Header().Get(requestIDHeader) != body.RequestID {
		t.Fatalf("body = %+v, header %q", body, response.Header().Get(requestIDHeader))
	}
}

func TestLifecycleRefusalsAnswerJSONRoutesInJSON(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		method string
		setup  func(*application)
		kind   string
	}{
		{name: "shutdown", method: http.MethodGet, kind: "shutdown",
			setup: func(app *application) { app.closing = true }},
		{name: "maintenance", method: http.MethodGet, kind: "restore",
			setup: func(app *application) { app.maintenance = true }},
		{name: "maintenance POST", method: http.MethodPost, kind: "backup",
			setup: func(app *application) { app.maintenance, app.maintenanceKind = true, "backup" }},
		{name: "drain", method: http.MethodPost, kind: "shutdown",
			setup: func(app *application) { app.rejectMutations = true }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			handler := jsonTestApplication(test.setup)
			request := httptest.NewRequestWithContext(t.Context(), test.method, "/crew/json/1", http.NoBody)
			request.Header.Set("Accept", "text/html")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusServiceUnavailable)
			}
			if response.Header().Get("X-Beamers-Maintenance") != test.kind ||
				response.Header().Get("Retry-After") != "1" {
				t.Fatalf("headers = %v", response.Header())
			}
			body := decodeJSONError(t, response)
			if body.Code != jsonCodeMaintenance || body.RequestID == "" ||
				body.RequestID != response.Header().Get(requestIDHeader) {
				t.Fatalf("body = %+v", body)
			}

			// The HTML page route keeps the maintenance page.
			request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/crew/page", http.NoBody)
			response = httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if test.name != "drain" &&
				response.Header().Get("Content-Type") != "text/html; charset=utf-8" {
				t.Fatalf("page route maintenance Content-Type = %q", response.Header().Get("Content-Type"))
			}
		})
	}
}
