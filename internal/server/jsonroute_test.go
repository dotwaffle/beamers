package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/store"
)

const (
	testJSONBuild  = "build-7"
	testJSONToken  = "crew-token"
	testJSONSecret = "secret-value-in-an-error"
)

var errTestAuthenticationDown = errors.New("authentication storage down")

type fakeAccountAuthenticator struct{ down bool }

func (authenticator fakeAccountAuthenticator) Authenticate(
	_ context.Context,
	token string,
) (auth.Account, error) {
	switch {
	case authenticator.down:
		return auth.Account{}, errTestAuthenticationDown
	case token == testJSONToken:
		return auth.Account{ID: 7, Name: "Ada"}, nil
	default:
		return auth.Account{}, auth.ErrInvalidSession
	}
}

type testJSONCommand struct {
	CommandID *string `json:"command_id"`
	Revision  *int    `json:"revision"`
	Note      string  `json:"note"`
}

func (input testJSONCommand) jsonCommandID() string { return *input.CommandID }

func decodeTestJSONCommand(request *http.Request, input *testJSONCommand) *jsonFailure {
	if failure := decodeJSONBody(request, input); failure != nil {
		return failure
	}
	switch {
	case input.CommandID == nil:
		return missingMember("command_id")
	case input.Revision == nil:
		return missingMember("revision")
	case *input.Revision < 0:
		return invalidMember("revision")
	}
	return nil
}

// jsonRouteHarness is a fake command route and a fake read route behind
// protectInterfaces and a test application.
type jsonRouteHarness struct {
	handler   http.Handler
	spans     *tracetest.SpanRecorder
	metrics   *sdkmetric.ManualReader
	mu        sync.Mutex
	calls     int
	result    error
	waitForIt bool
	app       *application
}

func newJSONRouteHarness(t *testing.T, authenticator accountAuthenticator) *jsonRouteHarness {
	t.Helper()
	harness := &jsonRouteHarness{
		spans:   tracetest.NewSpanRecorder(),
		metrics: sdkmetric.NewManualReader(),
	}
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(harness.metrics))
	responses, err := newJSONResponseCounter(meterProvider)
	if err != nil {
		t.Fatalf("create JSON response counter: %v", err)
	}
	dependencies := jsonDependencies{
		authentication: authenticator, buildVersion: testJSONBuild, responses: responses,
	}
	routes := newRouteMux()
	registerAccountJSON(routes, dependencies, accountJSONRoute[testJSONCommand, struct{}]{
		pattern: "/test/{id}", method: http.MethodPost,
		contract: routeContract{maxBodyBytes: 256, timeout: time.Second},
		decode:   decodeTestJSONCommand,
		handle: func(ctx context.Context, _ auth.Account, _ *http.Request, _ testJSONCommand) (struct{}, error) {
			harness.mu.Lock()
			harness.calls++
			result, wait := harness.result, harness.waitForIt
			harness.mu.Unlock()
			if wait {
				<-ctx.Done()
				return struct{}{}, ctx.Err()
			}
			return struct{}{}, result
		},
		errors: []jsonErrorRule{
			{err: store.ErrProgramRevision, status: http.StatusConflict, code: jsonCodeAborted, message: "state changed"},
			{err: errTestRefusal, status: http.StatusForbidden, code: jsonCodePermissionDenied, message: "refused"},
		},
		noContent: true,
	})
	registerAccountJSON(routes, dependencies, accountJSONRoute[int, map[string]int]{
		pattern: "/test/{id}/read", method: http.MethodGet,
		contract: routeContract{mutatesOnRead: true},
		decode: func(request *http.Request, eventID *int) *jsonFailure {
			var failure *jsonFailure
			*eventID, failure = decodeEventQuery(request)
			return failure
		},
		handle: func(_ context.Context, actor auth.Account, _ *http.Request, eventID int) (map[string]int, error) {
			harness.mu.Lock()
			harness.calls++
			harness.mu.Unlock()
			return map[string]int{"event_id": eventID, "viewer_account_id": actor.ID}, nil
		},
	})
	harness.app = &application{
		handler: routes, accepting: true,
		cancels:       make(map[uint64]context.CancelCauseFunc),
		persistent:    make(map[uint64]bool),
		drained:       closedChannel(),
		jsonResponses: responses,
	}
	protected := protectInterfaces(harness.app, interfacePolicy{
		listenerAddress: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080},
	})
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(harness.spans)).Tracer("test")
	harness.handler = http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		ctx, span := tracer.Start(request.Context(), "inbound")
		defer span.End()
		protected.ServeHTTP(response, request.WithContext(ctx))
	})
	return harness
}

var errTestRefusal = errors.New("refused for " + testJSONSecret)

func (harness *jsonRouteHarness) handlerCalls() int {
	harness.mu.Lock()
	defer harness.mu.Unlock()
	return harness.calls
}

// firstPartyJSONRequest is a request that passes every check before the
// decoder: the build header, same-origin Fetch Metadata and a Crew cookie.
func firstPartyJSONRequest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, "http://example.com"+target, strings.NewReader(body))
	request.RemoteAddr = "127.0.0.1:49152"
	request.Header.Set(clientBuildHeader, testJSONBuild)
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Origin", "http://example.com")
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: testJSONToken})
	return request
}

const validTestJSONCommand = `{"command_id":"command-1","revision":2}`

func (harness *jsonRouteHarness) serve(request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	harness.handler.ServeHTTP(response, request)
	return response
}

func assertJSONRouteError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) jsonError {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status = %d, want %d; body %s", response.Code, status, response.Body)
	}
	body := decodeJSONError(t, response)
	if body.Code != code {
		t.Fatalf("code = %q, want %q", body.Code, code)
	}
	if body.RequestID == "" || response.Header().Get(requestIDHeader) != body.RequestID {
		t.Fatalf("request ID body %q header %q", body.RequestID, response.Header().Get(requestIDHeader))
	}
	return body
}

func TestJSONRouteRefusesEachCheckInOrder(t *testing.T) {
	t.Parallel()
	type change func(*http.Request)
	without := func(header string) change {
		return func(request *http.Request) { request.Header.Del(header) }
	}
	with := func(header, value string) change {
		return func(request *http.Request) { request.Header.Set(header, value) }
	}
	cookie := func(value string) change {
		return func(request *http.Request) {
			request.Header.Del("Cookie")
			if value != "" {
				request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: value})
			}
		}
	}
	publicCookie := func(request *http.Request) {
		request.Header.Del("Cookie")
		request.AddCookie(&http.Cookie{Name: publicSessionCookieName, Value: testJSONToken})
	}
	cases := []struct {
		name    string
		method  string
		target  string
		body    string
		changes []change
		status  int
		code    string
	}{
		{name: "wrong method", method: http.MethodPut, target: "/test/1", status: 405, code: jsonCodeMethodNotAllowed},
		{name: "HEAD on a read", method: http.MethodHead, target: "/test/1/read?event_id=1", status: 405, code: jsonCodeMethodNotAllowed},
		{
			name: "wrong method before every other failure", method: http.MethodPut, target: "/test/1",
			changes: []change{without(clientBuildHeader), with("Sec-Fetch-Site", "cross-site"), cookie("")},
			status:  405, code: jsonCodeMethodNotAllowed,
		},
		{name: "missing build header", changes: []change{without(clientBuildHeader)}, status: 403, code: jsonCodePermissionDenied},
		{name: "same-site", changes: []change{with("Sec-Fetch-Site", "same-site")}, status: 403, code: jsonCodePermissionDenied},
		{name: "cross-site", changes: []change{with("Sec-Fetch-Site", "cross-site")}, status: 403, code: jsonCodePermissionDenied},
		{name: "user navigation", changes: []change{with("Sec-Fetch-Site", "none")}, status: 403, code: jsonCodePermissionDenied},
		{name: "foreign Origin", changes: []change{with("Origin", "http://sibling.example.com")}, status: 403, code: jsonCodePermissionDenied},
		{name: "prefetch", changes: []change{with("Sec-Purpose", "prefetch")}, status: 403, code: jsonCodePermissionDenied},
		{
			name: "foreign read", method: http.MethodGet, target: "/test/1/read?event_id=1",
			changes: []change{with("Sec-Fetch-Site", "same-site")}, status: 403, code: jsonCodePermissionDenied,
		},
		{name: "missing content type", changes: []change{without("Content-Type")}, status: 415, code: jsonCodeInvalidArgument},
		{name: "form content type", changes: []change{with("Content-Type", "application/x-www-form-urlencoded")}, status: 415, code: jsonCodeInvalidArgument},
		{
			name: "foreign request before a wrong build", changes: []change{with("Sec-Fetch-Site", "cross-site"), with(clientBuildHeader, "old")},
			status: 403, code: jsonCodePermissionDenied,
		},
		{name: "wrong build", changes: []change{with(clientBuildHeader, "old")}, status: 409, code: jsonCodeReloadRequired},
		{
			name: "missing build header on a read", method: http.MethodGet, target: "/test/1/read?event_id=1",
			changes: []change{without(clientBuildHeader)}, status: 403, code: jsonCodePermissionDenied,
		},
		{
			name: "wrong build on a read", method: http.MethodGet, target: "/test/1/read?event_id=1",
			changes: []change{with(clientBuildHeader, "old")}, status: 409, code: jsonCodeReloadRequired,
		},
		{
			name: "wrong build before authentication", changes: []change{with(clientBuildHeader, "old"), cookie("")},
			status: 409, code: jsonCodeReloadRequired,
		},
		{name: "no cookie", changes: []change{cookie("")}, status: 401, code: jsonCodeUnauthenticated},
		{name: "invalid session", changes: []change{cookie("unknown")}, status: 401, code: jsonCodeUnauthenticated},
		{name: "public session cookie", changes: []change{publicCookie}, status: 401, code: jsonCodeUnauthenticated},
		{name: "authentication before decoding", body: `{"x":1}`, changes: []change{cookie("")}, status: 401, code: jsonCodeUnauthenticated},
		{name: "unknown member", body: `{"command_id":"c","revision":1,"x":1}`, status: 400, code: jsonCodeInvalidArgument},
		{name: "case variant", body: `{"COMMAND_ID":"c","revision":1}`, status: 400, code: jsonCodeInvalidArgument},
		{name: "duplicate member", body: `{"command_id":"c","command_id":"d","revision":1}`, status: 400, code: jsonCodeInvalidArgument},
		{name: "trailing value", body: validTestJSONCommand + ` {}`, status: 400, code: jsonCodeInvalidArgument},
		{name: "number as string", body: `{"command_id":"c","revision":"1"}`, status: 400, code: jsonCodeInvalidArgument},
		{name: "fraction", body: `{"command_id":"c","revision":1.5}`, status: 400, code: jsonCodeInvalidArgument},
		{name: "top-level null", body: `null`, status: 400, code: jsonCodeInvalidArgument},
		{name: "top-level array", body: `[]`, status: 400, code: jsonCodeInvalidArgument},
		{name: "empty body", body: ``, status: 400, code: jsonCodeInvalidArgument},
		{name: "missing member", body: `{"command_id":"c"}`, status: 400, code: jsonCodeInvalidArgument},
		{name: "invalid member", body: `{"command_id":"c","revision":-1}`, status: 400, code: jsonCodeInvalidArgument},
		{name: "body over the limit", body: `{"command_id":"` + strings.Repeat("c", 300) + `","revision":1}`, status: 413, code: jsonCodeResourceExhausted},
	}
	for _, query := range []string{
		"event_id=1&event_id=2", "event_id=%zz", "event_id=%2B1", "event_id=+1", "event_id=-1",
		"event_id=01", "event_id=", "event_id=1&x=1", "", "event_id=1234567890123456789",
	} {
		cases = append(cases, struct {
			name    string
			method  string
			target  string
			body    string
			changes []change
			status  int
			code    string
		}{name: "query " + query, method: http.MethodGet, target: "/test/1/read?" + query, status: 400, code: jsonCodeInvalidArgument})
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			harness := newJSONRouteHarness(t, fakeAccountAuthenticator{})
			method, target, body := testCase.method, testCase.target, testCase.body
			if method == "" {
				method = http.MethodPost
			}
			if target == "" {
				target = "/test/1"
			}
			if body == "" && method == http.MethodPost && testCase.name != "empty body" {
				body = validTestJSONCommand
			}
			request := firstPartyJSONRequest(t, method, target, body)
			for _, change := range testCase.changes {
				change(request)
			}
			response := harness.serve(request)
			if method == http.MethodHead {
				if response.Code != testCase.status {
					t.Fatalf("HEAD status = %d, want %d", response.Code, testCase.status)
				}
			} else {
				assertJSONRouteError(t, response, testCase.status, testCase.code)
			}
			if testCase.status == http.StatusMethodNotAllowed && response.Header().Get("Allow") == "" {
				t.Fatal("405 without Allow")
			}
			if response.Header().Get(clientBuildHeader) != testJSONBuild ||
				response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("headers = %v", response.Header())
			}
			if calls := harness.handlerCalls(); calls != 0 {
				t.Fatalf("handler ran %d times for a refused request", calls)
			}
		})
	}
}

func TestJSONRouteRefusesWhenAuthenticationIsDown(t *testing.T) {
	t.Parallel()
	harness := newJSONRouteHarness(t, fakeAccountAuthenticator{down: true})
	response := harness.serve(firstPartyJSONRequest(t, http.MethodPost, "/test/1", validTestJSONCommand))
	assertJSONRouteError(t, response, http.StatusServiceUnavailable, jsonCodeUnavailable)
	if strings.Contains(response.Body.String(), errTestAuthenticationDown.Error()) {
		t.Fatal("error body repeats the cause")
	}
}

func TestJSONRouteAnswersSuccess(t *testing.T) {
	t.Parallel()
	harness := newJSONRouteHarness(t, fakeAccountAuthenticator{})
	answered := harness.serve(firstPartyJSONRequest(t, http.MethodPost, "/test/1", validTestJSONCommand))
	if answered.Code != http.StatusNoContent || answered.Body.Len() != 0 {
		t.Fatalf("command answer = %d %q, want 204 without a body", answered.Code, answered.Body)
	}
	// A request without Fetch Metadata and Origin, as a non-browser client
	// sends it, passes on the build header and the cookie.
	request := firstPartyJSONRequest(t, http.MethodGet, "/test/1/read?event_id=12", "")
	request.Header.Del("Sec-Fetch-Site")
	request.Header.Del("Origin")
	read := harness.serve(request)
	if read.Code != http.StatusOK || read.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("read answer = %d %v", read.Code, read.Header())
	}
	var body map[string]int
	if err := json.Unmarshal(read.Body.Bytes(), &body); err != nil ||
		body["event_id"] != 12 || body["viewer_account_id"] != 7 {
		t.Fatalf("read body = %s, %v", read.Body, err)
	}
	for _, response := range []*httptest.ResponseRecorder{answered, read} {
		if response.Header().Get("Cache-Control") != "no-store" ||
			response.Header().Get(clientBuildHeader) != testJSONBuild ||
			response.Header().Get(requestIDHeader) == "" {
			t.Fatalf("success headers = %v", response.Header())
		}
	}
}

func TestJSONRouteMapsHandlerErrorsThroughItsTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		err      error
		status   int
		code     string
		recorded bool
	}{
		{name: "unrecorded stale revision", err: store.ErrProgramRevision, status: 500, code: jsonCodeInternal},
		{
			name: "recorded stale revision", err: &command.RecordedError{Err: store.ErrProgramRevision},
			status: 409, code: jsonCodeAborted, recorded: true,
		},
		{name: "unrecorded refusal", err: errTestRefusal, status: 403, code: jsonCodePermissionDenied},
		{
			name: "recorded refusal", err: &command.RecordedError{Err: errTestRefusal},
			status: 403, code: jsonCodePermissionDenied, recorded: true,
		},
		{name: "unknown error", err: errors.New("opaque " + testJSONSecret), status: 500, code: jsonCodeInternal},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			harness := newJSONRouteHarness(t, fakeAccountAuthenticator{})
			harness.result = testCase.err
			response := harness.serve(firstPartyJSONRequest(t, http.MethodPost, "/test/1", validTestJSONCommand))
			body := assertJSONRouteError(t, response, testCase.status, testCase.code)
			if body.Recorded != testCase.recorded {
				t.Fatalf("recorded = %t, want %t", body.Recorded, testCase.recorded)
			}
			if strings.Contains(response.Body.String(), testJSONSecret) {
				t.Fatal("error body repeats the error text")
			}
		})
	}
}

func TestJSONRouteAnswersAnElapsedDeadline(t *testing.T) {
	t.Parallel()
	harness := newJSONRouteHarness(t, fakeAccountAuthenticator{})
	harness.waitForIt = true
	request := firstPartyJSONRequest(t, http.MethodPost, "/test/1", validTestJSONCommand)
	ctx, cancel := context.WithTimeout(request.Context(), 10*time.Millisecond)
	defer cancel()
	response := harness.serve(request.WithContext(ctx))
	assertJSONRouteError(t, response, http.StatusGatewayTimeout, jsonCodeDeadlineExceeded)
}

func TestJSONRouteRecordsSpanAndCounter(t *testing.T) {
	t.Parallel()
	harness := newJSONRouteHarness(t, fakeAccountAuthenticator{})
	ok := harness.serve(firstPartyJSONRequest(t, http.MethodPost, "/test/1", validTestJSONCommand))
	if ok.Code != http.StatusNoContent {
		t.Fatalf("command answer = %d", ok.Code)
	}
	refused := firstPartyJSONRequest(t, "BREW", "/test/1", validTestJSONCommand)
	harness.serve(refused)
	unmatched := firstPartyJSONRequest(t, http.MethodGet, "/missing", "")
	unmatched.Header.Set("Accept", "application/json")
	harness.serve(unmatched)
	harness.app.mu.Lock()
	harness.app.maintenance, harness.app.maintenanceKind = true, "restore"
	harness.app.mu.Unlock()
	harness.serve(firstPartyJSONRequest(t, http.MethodPost, "/test/1", validTestJSONCommand))

	spans := harness.spans.Ended()
	if len(spans) == 0 {
		t.Fatal("no span ended")
	}
	first := spans[0]
	if first.Name() != "POST /test/{id}" {
		t.Fatalf("span name = %q", first.Name())
	}
	attributes := map[attribute.Key]string{}
	for _, value := range first.Attributes() {
		attributes[value.Key] = value.Value.String()
	}
	if attributes["http.route"] != "/test/{id}" || attributes["beamers.request_id"] != ok.Header().Get(requestIDHeader) ||
		attributes["beamers.command_id"] != "command-1" {
		t.Fatalf("span attributes = %v", attributes)
	}

	var collected metricdata.ResourceMetrics
	if err := harness.metrics.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	seen := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, found := range scope.Metrics {
			if found.Name != jsonResponsesMetric {
				continue
			}
			sum, ok := found.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("metric data = %T", found.Data)
			}
			for _, point := range sum.DataPoints {
				key := ""
				for _, value := range point.Attributes.ToSlice() {
					if value.Key == "beamers.request_id" || value.Key == "beamers.command_id" {
						t.Fatalf("metric label %s", value.Key)
					}
					key += string(value.Key) + "=" + value.Value.String() + ";"
				}
				seen[key] += point.Value
			}
		}
	}
	for _, want := range []string{
		"beamers.code=ok;http.request.method=POST;http.route=/test/{id};",
		"beamers.code=method_not_allowed;http.request.method=_OTHER;http.route=/test/{id};",
		"beamers.code=not_found;http.request.method=GET;http.route=unmatched;",
		"beamers.code=maintenance;http.request.method=POST;http.route=/test/{id};",
	} {
		if seen[want] != 1 {
			t.Fatalf("counter %s = %d; all %v", want, seen[want], seen)
		}
	}
}

// TestJSONRouteRefusesAMutatingReadDuringADrain pins that a read route
// marked mutatesOnRead counts as a mutation: a drain refuses it with the
// JSON maintenance answer, before the handler runs.
func TestJSONRouteRefusesAMutatingReadDuringADrain(t *testing.T) {
	t.Parallel()
	harness := newJSONRouteHarness(t, fakeAccountAuthenticator{})
	harness.app.mu.Lock()
	harness.app.rejectMutations = true
	harness.app.mu.Unlock()
	response := harness.serve(firstPartyJSONRequest(t, http.MethodGet, "/test/1/read?event_id=1", ""))
	assertJSONRouteError(t, response, http.StatusServiceUnavailable, jsonCodeMaintenance)
	if calls := harness.handlerCalls(); calls != 0 {
		t.Fatalf("handler ran %d times during a drain", calls)
	}
}

// TestJSONRouteCountsRefusalsOfTheListener pins that the refusals that
// protectInterfaces writes for a JSON route are counted under the route.
func TestJSONRouteCountsRefusalsOfTheListener(t *testing.T) {
	t.Parallel()
	harness := newJSONRouteHarness(t, fakeAccountAuthenticator{})
	for _, policy := range []interfacePolicy{
		{listenerAddress: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 8080}},
		{listenerAddress: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, publicOnly: true},
	} {
		response := httptest.NewRecorder()
		protectInterfaces(harness.app, policy).ServeHTTP(
			response, firstPartyJSONRequest(t, http.MethodPost, "/test/1", validTestJSONCommand),
		)
		if response.Code != http.StatusForbidden && response.Code != http.StatusNotFound {
			t.Fatalf("listener refusal = %d", response.Code)
		}
	}
	var collected metricdata.ResourceMetrics
	if err := harness.metrics.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	seen := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, found := range scope.Metrics {
			sum, ok := found.Data.(metricdata.Sum[int64])
			if found.Name != jsonResponsesMetric || !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				code, _ := point.Attributes.Value("beamers.code")
				route, _ := point.Attributes.Value("http.route")
				seen[route.AsString()+" "+code.AsString()] += point.Value
			}
		}
	}
	if seen["/test/{id} permission_denied"] != 1 || seen["/test/{id} not_found"] != 1 {
		t.Fatalf("listener refusals counted = %v", seen)
	}
}

// TestJSONRouteRefusesAPublicSession pins that a public session in the Crew
// cookie answers 401 through the real authentication service, because
// protectInterfaces requires a Crew session on the route.
func TestJSONRouteRefusesAPublicSession(t *testing.T) {
	t.Parallel()
	app, crewToken, installation, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	public, err := installation.Authentication().Sessions().SignIn(
		t.Context(), "Administrator", "correct horse battery staple", auth.PublicSession,
	)
	if err != nil {
		t.Fatalf("sign in with a public session: %v", err)
	}
	registerAccountJSON(app.handler, jsonDependencies{
		authentication: installation.Authentication().Sessions(), buildVersion: testJSONBuild,
	}, accountJSONRoute[int, struct{}]{
		pattern: "/test/{id}/read", method: http.MethodGet,
		decode: func(request *http.Request, eventID *int) *jsonFailure {
			var failure *jsonFailure
			*eventID, failure = decodeEventQuery(request)
			return failure
		},
		handle: func(context.Context, auth.Account, *http.Request, int) (struct{}, error) {
			return struct{}{}, nil
		},
	})
	handler := protectInterfaces(app, interfacePolicy{
		listenerAddress: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080},
	})
	for token, status := range map[string]int{public.Token: http.StatusUnauthorized, crewToken: http.StatusOK} {
		request := firstPartyJSONRequest(t, http.MethodGet, "/test/1/read?event_id=1", "")
		request.Header.Del("Cookie")
		request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("status = %d, want %d", response.Code, status)
		}
	}
}

func TestDecodeJSONBodyAcceptsOnlyOneObject(t *testing.T) {
	t.Parallel()
	for body, refused := range map[string]bool{
		`{}`: false, "\n{\"note\":\"x\"}": false, `null`: true, `[]`: true, `"x"`: true, `1`: true, ``: true,
	} {
		var input struct {
			Note string `json:"note"`
		}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
		if failure := decodeJSONBody(request, &input); (failure != nil) != refused {
			t.Fatalf("decode %q = %+v, want refused %t", body, failure, refused)
		}
	}
}
