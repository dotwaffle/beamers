package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/dotwaffle/beamers/internal/operations"
)

func TestUpgradeMaintenanceRejectsUnregisteredRoutes(t *testing.T) {
	t.Parallel()
	application := newTestUpgradeApplication(t, applicationConfig{})
	paths := append([]string{
		"/admin/events?event=1",
		"/display/client.js",
		"/unknown",
	}, removedProcedurePaths...)
	for _, path := range paths {
		response := httptest.NewRecorder()
		application.ServeHTTP(
			response,
			httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody),
		)
		if response.Code != http.StatusNotFound ||
			response.Header().Get("X-Beamers-Maintenance") != "" {
			t.Errorf(
				"GET %s = %d, headers %v; want unclassified 404",
				path,
				response.Code,
				response.Header(),
			)
		}
	}
}

func TestLogAuthorityOmittedWarnsOnlyWithAReason(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	logAuthorityOmitted(t.Context(), logger, operations.UpgradeResult{})
	if logs.Len() != 0 {
		t.Fatalf("log without a reason = %s", logs.String())
	}
	logAuthorityOmitted(t.Context(), logger, operations.UpgradeResult{AuthorityOmitted: "the tls directory has no authority.pem"})
	if !strings.Contains(logs.String(), "holds no local certificate authority") ||
		!strings.Contains(logs.String(), "the tls directory has no authority.pem") {
		t.Fatalf("log with a reason = %s", logs.String())
	}
}

type maintenanceAnswer struct {
	status      int
	maintenance string
	contentType string
	code        string
}

func serveMaintenanceProbe(t *testing.T, handler http.Handler, method, path string) maintenanceAnswer {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody))
	answer := maintenanceAnswer{
		status:      response.Code,
		maintenance: response.Header().Get("X-Beamers-Maintenance"),
		contentType: response.Header().Get("Content-Type"),
	}
	if strings.HasPrefix(answer.contentType, "application/json") {
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s maintenance body is not JSON: %v", method, path, err)
		}
		answer.code = body.Code
	}
	return answer
}

func wantJSONMaintenance(kind string) maintenanceAnswer {
	return maintenanceAnswer{
		status: http.StatusServiceUnavailable, maintenance: kind,
		// The code is wire contract, so the test names it literally.
		contentType: "application/json", code: "maintenance",
	}
}

func wantHTMLMaintenance(kind string) maintenanceAnswer {
	return maintenanceAnswer{
		status: http.StatusServiceUnavailable, maintenance: kind,
		contentType: "text/html; charset=utf-8",
	}
}

// TestUpgradeShellAnswersDisplayRoutesWithMaintenance guards the Display
// path of the upgrade shell (ADR 0064). Each Display route answers upgrade
// maintenance, so the client keeps its frame and shows Stale. The JSON
// routes answer in the JSON form.
func TestUpgradeShellAnswersDisplayRoutesWithMaintenance(t *testing.T) {
	t.Parallel()
	application := newTestUpgradeApplication(t, applicationConfig{})
	for _, probe := range []struct {
		method, path string
		want         maintenanceAnswer
	}{
		{http.MethodGet, "/display/frame", wantJSONMaintenance("upgrade")},
		{http.MethodPost, "/display/acknowledgment", wantJSONMaintenance("upgrade")},
		{http.MethodGet, "/display", wantHTMLMaintenance("upgrade")},
		{http.MethodGet, "/display/events", wantHTMLMaintenance("upgrade")},
	} {
		if got := serveMaintenanceProbe(t, application, probe.method, probe.path); got != probe.want {
			t.Errorf("%s %s = %+v, want %+v", probe.method, probe.path, got, probe.want)
		}
	}
}

// TestUpgradeShellAnswersProgramJSONRoutesWithMaintenance guards that the
// upgrade shell registers every Program JSON route with the contract of the
// application, and answers it with JSON maintenance.
func TestUpgradeShellAnswersProgramJSONRoutesWithMaintenance(t *testing.T) {
	t.Parallel()
	served := newRouteMux()
	registerProgramJSONRoutes(served, jsonDependencies{}, programJSONHandlers{})
	application := newTestUpgradeApplication(t, applicationConfig{})
	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, "/crew/program/7/channel?event_id=1"},
		{http.MethodPost, "/crew/program/7/control"},
		{http.MethodPost, "/crew/program/7/select-preview"},
		{http.MethodPost, "/crew/program/7/take"},
		{http.MethodPost, "/crew/program/7/defer-entry"},
		{http.MethodPost, "/crew/program/7/result-action"},
	} {
		request := httptest.NewRequestWithContext(t.Context(), probe.method, probe.path, http.NoBody)
		want, registered := served.contract(request)
		got, shell := application.handler.contract(request)
		if !registered || !shell || got != want || !got.jsonErrors {
			t.Errorf("%s %s: upgrade shell contract %+v, %t; application contract %+v, %t",
				probe.method, probe.path, got, shell, want, registered)
		}
		if answer := serveMaintenanceProbe(t, application, probe.method, probe.path); answer != wantJSONMaintenance("upgrade") {
			t.Errorf("%s %s = %+v, want JSON upgrade maintenance", probe.method, probe.path, answer)
		}
	}
}

// TestEveryMaintenanceKindAnswersDisplayFrameRoutesInJSON covers the
// Restore and shutdown forms of the Display JSON routes.
func TestEveryMaintenanceKindAnswersDisplayFrameRoutesInJSON(t *testing.T) {
	t.Parallel()
	routes := testRouteMux(http.NotFoundHandler(), map[string]routeContract{
		"/display/frame":          displayFrameRoute(),
		"/display/acknowledgment": displayAcknowledgmentRoute(),
		"/display":                displayPageRoute(),
	})
	for kind, configure := range map[string]func(*application){
		"restore":  func(app *application) { app.maintenance, app.maintenanceKind = true, "restore" },
		"shutdown": func(app *application) { app.closing = true },
	} {
		app := &application{handler: routes}
		configure(app)
		for _, probe := range []struct {
			method, path string
			want         maintenanceAnswer
		}{
			{http.MethodGet, "/display/frame", wantJSONMaintenance(kind)},
			{http.MethodPost, "/display/acknowledgment", wantJSONMaintenance(kind)},
			{http.MethodGet, "/display", wantHTMLMaintenance(kind)},
		} {
			if got := serveMaintenanceProbe(t, app, probe.method, probe.path); got != probe.want {
				t.Errorf("%s: %s %s = %+v, want %+v", kind, probe.method, probe.path, got, probe.want)
			}
		}
	}
}

// TestShutdownDrainRefusesFrameRequests guards the drain contract of the
// frame route. While the drain refuses mutations, a frame request answers
// shutdown maintenance. The request stays a read, and other reads still
// run.
func TestShutdownDrainRefusesFrameRequests(t *testing.T) {
	t.Parallel()
	served := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	})
	app := &application{
		handler: testRouteMux(served, map[string]routeContract{
			"/display/frame": displayFrameRoute(),
			"/schedule":      publicRoute(),
		}),
		cancels:    map[uint64]context.CancelCauseFunc{},
		persistent: map[uint64]bool{},
		drained:    closedChannel(),
	}
	if got := serveMaintenanceProbe(t, app, http.MethodGet, "/display/frame"); got.status != http.StatusNoContent {
		t.Fatalf("frame before the drain = %+v, want 204", got)
	}
	app.beginInFlightDrain()
	if got, want := serveMaintenanceProbe(t, app, http.MethodGet, "/display/frame"), wantJSONMaintenance("shutdown"); got != want {
		t.Errorf("frame during the drain = %+v, want %+v", got, want)
	}
	if got := serveMaintenanceProbe(t, app, http.MethodGet, "/schedule"); got.status != http.StatusNoContent {
		t.Errorf("read during the drain = %+v, want 204", got)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/display/frame", http.NoBody)
	if requestMutates(request, displayFrameRoute()) {
		t.Error("a frame request is classified as a mutation")
	}
}

// newTestUpgradeApplication starts the upgrade shell for a test.
func newTestUpgradeApplication(t *testing.T, config applicationConfig) *application {
	t.Helper()
	application, err := newUpgradeApplication(config, nil)
	if err != nil {
		t.Fatalf("start the upgrade shell: %v", err)
	}
	return application
}

// TestUpgradeShellCountsJSONMaintenance guards that each JSON maintenance
// answer of the upgrade shell is counted under its route.
func TestUpgradeShellCountsJSONMaintenance(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	application := newTestUpgradeApplication(t, applicationConfig{Config: Config{
		MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	}})
	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, "/crew/program/7/channel?event_id=1"},
		{http.MethodPost, "/crew/program/7/take"},
		{http.MethodGet, "/display/frame"},
		{http.MethodGet, "/display"},
	} {
		serveMaintenanceProbe(t, application, probe.method, probe.path)
	}
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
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
				method, _ := point.Attributes.Value("http.request.method")
				seen[method.AsString()+" "+route.AsString()+" "+code.AsString()] += point.Value
			}
		}
	}
	want := map[string]int64{
		"GET /crew/program/{sessionID}/channel maintenance": 1,
		"POST /crew/program/{sessionID}/take maintenance":   1,
		"GET /display/frame maintenance":                    1,
	}
	if len(seen) != len(want) {
		t.Fatalf("JSON maintenance answers counted = %v, want %v", seen, want)
	}
	for key, count := range want {
		if seen[key] != count {
			t.Fatalf("JSON maintenance answers counted = %v, want %v", seen, want)
		}
	}
}

// TestUpgradeRoutesRefuseWithoutAPreparedUpgrade guards that the upgrade
// shell answers its preview and apply routes with a conflict when it holds
// no prepared upgrade, before it reads a session or a body.
func TestUpgradeRoutesRefuseWithoutAPreparedUpgrade(t *testing.T) {
	t.Parallel()
	application := newTestUpgradeApplication(t, applicationConfig{
		ListenerAddress: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080},
	})
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/admin/upgrade"},
		{http.MethodPost, "/admin/upgrade/apply"},
	} {
		response := httptest.NewRecorder()
		application.ServeHTTP(response, httptest.NewRequestWithContext(
			t.Context(), route.method, route.path,
			unreadBody{t: t, route: route.method + " " + route.path},
		))
		if response.Code != http.StatusConflict ||
			!strings.Contains(response.Body.String(), "upgrade is not available") {
			t.Errorf("%s %s = %d %q, want 409 upgrade is not available",
				route.method, route.path, response.Code, response.Body.String())
		}
	}
}

// unreadBody fails the test when a route reads the request body.
type unreadBody struct {
	t     *testing.T
	route string
}

func (body unreadBody) Read([]byte) (int, error) {
	body.t.Errorf("%s read the request body", body.route)
	return 0, io.ErrUnexpectedEOF
}

// TestApplyPreparedUpgradeRefusesWithoutAPreparedUpgrade guards that the
// application starts no upgrade after a shutdown starts, and none without
// a prepared upgrade.
func TestApplyPreparedUpgradeRefusesWithoutAPreparedUpgrade(t *testing.T) {
	t.Parallel()
	closing := newTestUpgradeApplication(t, applicationConfig{})
	closing.closing = true
	if _, err := closing.applyPreparedUpgrade(t.Context(), operations.UpgradeApproval{}); !errors.Is(err, errApplicationClosing) {
		t.Errorf("apply during a shutdown: error = %v, want %v", err, errApplicationClosing)
	}
	unprepared := newTestUpgradeApplication(t, applicationConfig{})
	if _, err := unprepared.applyPreparedUpgrade(t.Context(), operations.UpgradeApproval{}); err == nil ||
		!strings.Contains(err.Error(), "upgrade is not available") {
		t.Errorf("apply without a prepared upgrade: error = %v", err)
	}
}
