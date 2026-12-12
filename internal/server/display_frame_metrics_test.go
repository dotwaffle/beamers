package server

import (
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// TestDisplayFrameRoutesCountEveryOutcome guards the counters of ADR 0064.
// Each frame request and each acknowledgment adds one to its counter, with
// the outcome as the only attribute: "ok" or the error code for a frame,
// and the applied outcome or the error code for an acknowledgment.
func TestDisplayFrameRoutesCountEveryOutcome(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		if err := provider.Shutdown(t.Context()); err != nil {
			t.Errorf("shut down meter provider: %v", err)
		}
	})
	mux := newRouteMux()
	if err := registerDisplayFrameRoutes(
		mux, test.application.installation.Displays(), test.stream,
		slog.New(slog.DiscardHandler), loopbackListener(), provider,
	); err != nil {
		t.Fatalf("register Display frame routes: %v", err)
	}
	serve := func(method, path, credential, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		if credential != "" {
			request.AddCookie(&http.Cookie{Name: displayCookieName, Value: credential})
		}
		response := httptest.NewRecorder()
		mux.mux.ServeHTTP(response, request)
		return response
	}

	frame := serve(http.MethodGet, "/display/frame", test.credentials["left"], "")
	if frame.Code != http.StatusOK {
		t.Fatalf("frame status = %d", frame.Code)
	}
	var body displayFrameResponse
	if err := json.Unmarshal(frame.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	serve(http.MethodGet, "/display/frame", "unknown", "")
	acknowledgment := acknowledgmentBody(t, body.AcknowledgmentProof, false)
	serve(http.MethodPost, "/display/acknowledgment", test.credentials["left"], acknowledgment)
	serve(http.MethodPost, "/display/acknowledgment", test.credentials["left"], acknowledgment)
	serve(http.MethodPost, "/display/acknowledgment", test.credentials["left"], acknowledgmentBody(t, "forged", false))

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	want := map[string]map[string]int64{
		displayFramesCounter: {
			displayFrameOutcomeOK:     1,
			codeDisplayAuthentication: 1,
		},
		displayAcknowledgmentCount: {
			"ok":                      1,
			"retry":                   1,
			codeInvalidAcknowledgment: 1,
		},
	}
	got := map[string]map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, found := range scope.Metrics {
			sum, ok := found.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			counts := map[string]int64{}
			for _, point := range sum.DataPoints {
				outcome, present := point.Attributes.Value("outcome")
				if !present || point.Attributes.Len() != 1 {
					t.Errorf("%s data point attributes = %v, want only the outcome", found.Name, point.Attributes)
				}
				counts[outcome.AsString()] += point.Value
			}
			got[found.Name] = counts
		}
	}
	for name, counts := range want {
		if !maps.Equal(got[name], counts) {
			t.Errorf("%s = %v, want %v", name, got[name], counts)
		}
	}
}
