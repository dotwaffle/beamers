package overrides

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"

	"github.com/dotwaffle/beamers/internal/store"
)

// Operations that can swallow a Reveal coverage reconcile failure. They
// are the values of the operation attribute.
const (
	operationActivate        = "activate"
	operationClear           = "clear"
	operationDegradedPersist = "degraded_persist"
)

// Option sets an optional part of the Service.
type Option func(*Service)

// WithTelemetry sets the logger and the meter provider of the Service. A
// nil value selects a discard logger or a no-op meter provider.
func WithTelemetry(logger *slog.Logger, meterProvider metric.MeterProvider) Option {
	return func(service *Service) {
		service.logger = logger
		service.meterProvider = meterProvider
	}
}

// overridesTelemetry holds the outputs of the Service.
type overridesTelemetry struct {
	logger                  *slog.Logger
	revealReconcileFailures metric.Int64Counter
}

func newOverridesTelemetry(
	logger *slog.Logger,
	meterProvider metric.MeterProvider,
) (overridesTelemetry, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if meterProvider == nil {
		meterProvider = metricnoop.NewMeterProvider()
	}
	failures, err := meterProvider.Meter("github.com/dotwaffle/beamers/internal/overrides").
		Int64Counter("beamers.overrides.reveal_reconcile_failures",
			metric.WithDescription("Reveal coverage reconciles of an Emergency Alert write that failed and did not fail the alert."),
			metric.WithUnit("{failure}"),
		)
	if err != nil {
		return overridesTelemetry{logger: logger}, err
	}
	return overridesTelemetry{logger: logger, revealReconcileFailures: failures}, nil
}

// revealReconcileFailed records a Reveal coverage reconcile failure that
// the store swallowed for a committed write. It does nothing when the
// write did not swallow one.
func (telemetry overridesTelemetry) revealReconcileFailed(
	ctx context.Context,
	operation string,
	written store.DisplayOverride,
) {
	if written.RevealReconcileError == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	telemetry.logger.LogAttrs(ctx, slog.LevelWarn,
		"Reveal coverage reconcile failed; the Emergency Alert write committed without it",
		slog.String("component", "overrides"),
		slog.String("operation", operation),
		slog.Int("override_id", written.ID),
		slog.Int("event_id", written.EventID),
		slog.String("error", written.RevealReconcileError))
	telemetry.revealReconcileFailures.Add(ctx, 1,
		metric.WithAttributes(attribute.String("operation", operation)))
}
