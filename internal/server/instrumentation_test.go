package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestInstrumentInboundHTTPRecordsEveryPath confirms that otelhttp is the
// one instrumentation path. Each request gets exactly one server span,
// also on a path that a Connect service used before ADR 0062 removed it.
func TestInstrumentInboundHTTPRecordsEveryPath(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() {
		_ = tracerProvider.Shutdown(t.Context())
	})

	next := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusOK)
	})
	handler := instrumentInboundHTTP(Config{
		TracerProvider: tracerProvider,
		MeterProvider:  metricnoop.NewMeterProvider(),
		Propagator:     propagation.TraceContext{},
	}, "beamers.test", next)

	paths := []string{
		"/beamers.competition.v1.CompetitionService/GetCompetition",
		"/diagnostics",
	}
	for _, path := range paths {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, http.NoBody)
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}

	spans := recorder.Ended()
	if len(spans) != len(paths) {
		t.Fatalf("recorded %d spans, want %d, one for each request", len(spans), len(paths))
	}
	var recorded []string
	for _, span := range spans {
		for _, attribute := range span.Attributes() {
			if string(attribute.Key) == "url.path" {
				recorded = append(recorded, attribute.Value.AsString())
			}
		}
	}
	if !slices.Equal(recorded, paths) {
		t.Fatalf("recorded spans for paths %q, want %q", recorded, paths)
	}
}
