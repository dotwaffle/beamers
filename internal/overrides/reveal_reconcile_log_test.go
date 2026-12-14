package overrides

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/store"
)

// recordingHandler keeps every record that it receives.
type recordingHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (handler *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (handler *recordingHandler) Handle(_ context.Context, record slog.Record) error {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	handler.records = append(handler.records, record.Clone())
	return nil
}

func (handler *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return handler }

func (handler *recordingHandler) WithGroup(string) slog.Handler { return handler }

func (handler *recordingHandler) warnings() []slog.Record {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	var warned []slog.Record
	for _, record := range handler.records {
		if record.Level == slog.LevelWarn {
			warned = append(warned, record)
		}
	}
	return warned
}

func recordAttrs(record slog.Record) map[string]slog.Value {
	attrs := make(map[string]slog.Value)
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value
		return true
	})
	return attrs
}

// failRevealWrites makes each later update of a Prizegiving fail, so the
// reconcile of the Reveal coverage fails when it stores a pause.
func failRevealWrites(t *testing.T, fixture *prizegivingtest.Fixture) {
	t.Helper()
	fixture.Exec(t, `CREATE TRIGGER fail_reveal_write BEFORE UPDATE ON prizegivings
		BEGIN SELECT RAISE(ABORT, 'injected Reveal write failure'); END`)
}

func newObservedOverrideService(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
) (*Service, *recordingHandler, *sdkmetric.ManualReader) {
	t.Helper()
	handler := &recordingHandler{}
	reader := sdkmetric.NewManualReader()
	service, err := New(
		t.Context(), fixture.Storage, fixture.Clock.Now, nil,
		WithTelemetry(
			slog.New(handler),
			sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
		),
	)
	if err != nil {
		t.Fatalf("create Override service: %v", err)
	}
	return service, handler, reader
}

// requireReconcileWarning checks that handler holds one Warn record for a
// swallowed reconcile failure of operation, and that the counter holds one
// count for it.
func requireReconcileWarning(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	handler *recordingHandler,
	reader *sdkmetric.ManualReader,
	operation string,
	overrideID int,
) {
	t.Helper()
	warned := handler.warnings()
	if len(warned) != 1 {
		t.Fatalf("Warn records = %d, want 1", len(warned))
	}
	attrs := recordAttrs(warned[0])
	if got := attrs["operation"].String(); got != operation {
		t.Fatalf("operation = %q, want %q", got, operation)
	}
	if got := attrs["override_id"]; got.Kind() != slog.KindInt64 || int(got.Int64()) != overrideID {
		t.Fatalf("override_id = %v, want %d", got, overrideID)
	}
	if got := attrs["event_id"]; got.Kind() != slog.KindInt64 || int(got.Int64()) != fixture.EventID {
		t.Fatalf("event_id = %v, want %d", got, fixture.EventID)
	}
	if got := attrs["error"].String(); got == "" {
		t.Fatalf("error attribute is empty")
	}
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	var total int64
	for _, scope := range collected.ScopeMetrics {
		for _, found := range scope.Metrics {
			if found.Name != "beamers.overrides.reveal_reconcile_failures" {
				continue
			}
			sum, ok := found.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("counter data = %T, want a sum", found.Data)
			}
			for _, point := range sum.DataPoints {
				if value, _ := point.Attributes.Value("operation"); value.AsString() != operation {
					t.Fatalf("counter operation = %q, want %q", value.AsString(), operation)
				}
				total += point.Value
			}
		}
	}
	if total != 1 {
		t.Fatalf("reconcile failure count = %d, want 1", total)
	}
}

func emergencyInput(t *testing.T, fixture *prizegivingtest.Fixture, service *Service) PriorityInput {
	t.Helper()
	input := PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Evacuate", Confirmed: true, ConfirmationMethod: "Keyboard",
		CommandID: fixture.CommandID("emergency"),
	}
	preview, err := service.PreviewEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("preview Emergency Alert: %v", err)
	}
	input.PreviewFingerprint = preview.ConfirmationFingerprint
	return input
}

// TestSwallowedRevealReconcileFailureIsLogged forces the Reveal coverage
// reconcile of an Emergency Alert write to fail. The alert still commits,
// and the service logs one Warn record and counts the failure. The Command
// Receipt holds no trace of the failure.
func TestSwallowedRevealReconcileFailureIsLogged(t *testing.T) {
	setup := func(t *testing.T) (*prizegivingtest.Fixture, *Service, *recordingHandler, *sdkmetric.ManualReader, time.Time) {
		t.Helper()
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.AddProgramDisplay(t, 0)
		fixture.TakeAndReveal(t, 0)
		startedAt := fixture.Clock.Now()
		service, handler, reader := newObservedOverrideService(t, fixture)
		return fixture, service, handler, reader, startedAt
	}
	t.Run("activate", func(t *testing.T) {
		fixture, service, handler, reader, startedAt := setup(t)
		fixture.Clock.Set(startedAt.Add(time.Second))
		input := emergencyInput(t, fixture, service)
		failRevealWrites(t, fixture)
		activated, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
		if err != nil {
			t.Fatalf("activate Emergency Alert: %v", err)
		}
		if count := fixture.Count(t, `SELECT COUNT(*) FROM display_overrides WHERE id = ?`, activated.ID); count != 1 {
			t.Fatalf("committed Emergency Alerts = %d, want 1", count)
		}
		requireReconcileWarning(t, fixture, handler, reader, operationActivate, activated.ID)
		replayed, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
		if err != nil || replayed.ID != activated.ID || replayed.RevealReconcileError != "" {
			t.Fatalf("replayed activation = %+v, %v; want the recorded outcome without a failure", replayed, err)
		}
		if warned := len(handler.warnings()); warned != 1 {
			t.Fatalf("Warn records after a replay = %d, want 1", warned)
		}
	})
	t.Run("clear", func(t *testing.T) {
		fixture, service, handler, reader, startedAt := setup(t)
		fixture.Clock.Set(startedAt.Add(time.Second))
		activated, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, emergencyInput(t, fixture, service))
		if err != nil {
			t.Fatalf("activate Emergency Alert: %v", err)
		}
		if len(handler.warnings()) != 0 {
			t.Fatalf("Warn records before the fault = %d, want 0", len(handler.warnings()))
		}
		failRevealWrites(t, fixture)
		fixture.Clock.Set(startedAt.Add(2 * time.Second))
		cleared, err := service.Clear(t.Context(), fixture.Actor, ClearInput{
			EventID: fixture.EventID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
			Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: fixture.CommandID("clear"),
		})
		if err != nil || cleared.ClearedAt.IsZero() {
			t.Fatalf("clear Emergency Alert = %+v, %v; want a committed clear", cleared, err)
		}
		requireReconcileWarning(t, fixture, handler, reader, operationClear, activated.ID)
	})
	t.Run("degraded persist", func(t *testing.T) {
		fixture, service, handler, reader, startedAt := setup(t)
		acceptDegradedAlert(t, fixture, service, startedAt)
		failRevealWrites(t, fixture)
		fixture.Clock.Set(startedAt.Add(2 * time.Second))
		if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
			t.Fatalf("recover = %t, %v; want a recovery despite the failed reconcile", recovered, err)
		}
		if count := fixture.Count(t, `SELECT COUNT(*) FROM display_overrides WHERE event_id = ?`, fixture.EventID); count != 1 {
			t.Fatalf("persisted Emergency Alerts = %d, want 1", count)
		}
		warned := handler.warnings()
		if len(warned) != 1 {
			t.Fatalf("Warn records = %d, want 1", len(warned))
		}
		persistedID := int(recordAttrs(warned[0])["override_id"].Int64())
		requireReconcileWarning(t, fixture, handler, reader, operationDegradedPersist, persistedID)
	})
}
