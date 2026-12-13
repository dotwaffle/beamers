package programcontrol

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// TimedRevealConfig holds the outputs and the clocks of the timed Reveal
// reconciler.
type TimedRevealConfig struct {
	Logger         *slog.Logger
	MeterProvider  metric.MeterProvider
	TracerProvider trace.TracerProvider
	// After returns a channel that receives after the duration. The default
	// is time.After.
	After func(time.Duration) <-chan time.Time
	// Monotonic returns a reading that the reconciler uses only for
	// durations. The default is time.Now, which keeps the monotonic reading.
	Monotonic func() time.Time
}

const (
	// timedRevealRescan is the longest wait between two scans.
	timedRevealRescan = 60 * time.Second
	// timedRevealHeldCheck is the wait while a timed Reveal is held.
	timedRevealHeldCheck = time.Second
	// timedRevealMaxBackoff is the longest retry wait.
	timedRevealMaxBackoff = 10 * time.Second
)

// Test seams. A test sets them through export_test.go.
var (
	// scanHook runs after each scan and before the reconciler uses it. It
	// can change the scan, for example to fail the entry of a Ceremony.
	scanHook func(*store.TimedRevealScan)
	// passHook runs before each pass. When it returns an outcome or an
	// error, that is the result of the pass, and the pass does not run.
	passHook func(sessionID int) (results.TimedRevealOutcome, error)
	// passTimeout is the deadline of each pass of the reconciler.
	passTimeout = 10 * time.Second
)

// wakeTimedReveals asks the reconciler for a scan now. It never blocks: a
// wake that comes during a scan or a pass stays in the buffer.
func (service *Service) wakeTimedReveals() {
	select {
	case service.timedRevealWake <- struct{}{}:
	default:
	}
}

// timedRevealBackoff returns the retry wait after the given number of
// failures: 1, 2, 4, 8 s, then 10 s.
func timedRevealBackoff(failures int) time.Duration {
	if failures >= 5 {
		return timedRevealMaxBackoff
	}
	return time.Second << max(failures-1, 0)
}

// ceremonyRetry is the retry state of one Ceremony.
type ceremonyRetry struct {
	attempts int
	retryAt  time.Time
	class    string
	// stage is "scan" or "pass". A scan-stage entry defers the scan of the
	// Ceremony. A pass-stage entry gates only its pass.
	stage string
}

// itemKey names one timed Reveal of one Result Item.
type itemKey struct {
	eventID, sessionID int
	ref                store.PrizegivingResultItemRef
	startedAt          time.Time
}

// timedRevealReconciler is the state of one run. Only the run goroutine
// uses it.
type timedRevealReconciler struct {
	service   *Service
	config    TimedRevealConfig
	telemetry timedRevealTelemetry
	retry     map[int]ceremonyRetry
	completed map[itemKey]bool
	// scanFailures counts the failed reads of the whole scan in a row.
	scanFailures int
}

// RunTimedReveals publishes completed timed Reveals with no reader. It scans
// the eligible Ceremonies of the Active Event, runs a host pass for each
// Ceremony with outstanding work, and waits for the next deadline, a retry
// time, a wake, or the safety rescan. It blocks until ctx ends, then
// returns the cause.
func (service *Service) RunTimedReveals(ctx context.Context, config TimedRevealConfig) error {
	if config.After == nil {
		config.After = time.After
	}
	if config.Monotonic == nil {
		config.Monotonic = time.Now
	}
	telemetry, err := newTimedRevealTelemetry(config)
	if err != nil {
		// The reconciler runs without metrics rather than not at all.
		telemetry.logger.LogAttrs(ctx, slog.LevelWarn,
			"timed Reveal metrics unavailable; the reconciler runs without them",
			slog.String("component", "program"), slog.String("error", err.Error()))
		config.MeterProvider = metricnoop.NewMeterProvider()
		if telemetry, err = newTimedRevealTelemetry(config); err != nil {
			return err
		}
	}
	reconciler := &timedRevealReconciler{
		service: service, config: config, telemetry: telemetry,
		retry: make(map[int]ceremonyRetry), completed: make(map[itemKey]bool),
	}
	ctx = systemactor.NewContext(ctx, systemactor.HostMaintenance)
	telemetry.logger.LogAttrs(ctx, slog.LevelInfo, "timed Reveal reconciler started",
		slog.String("component", "program"))
	for ctx.Err() == nil {
		wait := reconciler.iterate(ctx)
		if ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-service.timedRevealWake:
		case <-config.After(wait):
		}
	}
	cause := context.Cause(ctx)
	telemetry.logger.LogAttrs(context.WithoutCancel(ctx), slog.LevelInfo, "timed Reveal reconciler stopped",
		slog.String("component", "program"), slog.String("cause", cause.Error()))
	return cause
}

// timedRevealWork is the outstanding work of one Ceremony.
type timedRevealWork struct {
	sessionID int
	// oldest is the earliest derived completion of the outstanding items.
	oldest time.Time
}

// iterate runs one scan and its passes, and returns the next wait.
func (reconciler *timedRevealReconciler) iterate(ctx context.Context) time.Duration {
	service := reconciler.service
	wall := service.now().UTC()
	mono := reconciler.config.Monotonic()
	deferred := make(map[int]bool)
	for sessionID, entry := range reconciler.retry {
		if entry.stage == "scan" && entry.retryAt.After(mono) {
			deferred[sessionID] = true
		}
	}
	scan, err := service.storage.Program().LoadTimedRevealCandidates(ctx, store.TimedRevealScanParams{
		At: wall, Deferred: deferred,
	})
	scanned := reconciler.config.Monotonic()
	reconciler.telemetry.scanned(ctx, scanned.Sub(mono), err)
	if scanHook != nil {
		scanHook(&scan)
	}
	if err != nil {
		reconciler.scanFailures++
		reconciler.telemetry.logger.LogAttrs(ctx, slog.LevelWarn, "timed Reveal scan failed",
			slog.String("component", "program"), slog.Int("attempt", reconciler.scanFailures),
			slog.String("error_class", results.TimedRevealErrorClass(err)))
		return timedRevealBackoff(reconciler.scanFailures)
	}
	reconciler.scanFailures = 0
	present := make(map[int]bool, len(scan.Ceremonies))
	for _, entry := range scan.Ceremonies {
		present[entry.SessionID] = true
		if entry.Err != nil {
			reconciler.telemetry.entryErrors(ctx)
			reconciler.fail(ctx, scan.EventID, entry.SessionID, "scan",
				results.TimedRevealErrorClass(entry.Err), scanned)
		}
	}
	reconciler.notifyCompletions(scan)
	work := reconciler.outstanding(scan, mono)
	for _, found := range work {
		if ctx.Err() != nil {
			return 0
		}
		if entry, waiting := reconciler.retry[found.sessionID]; waiting && entry.retryAt.After(mono) {
			continue
		}
		reconciler.pass(ctx, scan.EventID, found)
	}
	return reconciler.nextWait(scan, present, wall, mono)
}

// notifyCompletions notifies the Display and Program hubs once when a
// timed Reveal is derived as complete for the first time since it was
// last seen incomplete or absent.
func (reconciler *timedRevealReconciler) notifyCompletions(scan store.TimedRevealScan) {
	next := make(map[itemKey]bool, len(reconciler.completed))
	kept := make(map[int]bool)
	notify := false
	for _, entry := range scan.Ceremonies {
		if entry.Deferred || entry.Err != nil {
			kept[entry.SessionID] = true
			continue
		}
		for _, state := range entry.States {
			if state.RevealStartedAt.IsZero() {
				continue
			}
			key := itemKey{
				eventID: scan.EventID, sessionID: entry.SessionID,
				ref: state.Ref, startedAt: state.RevealStartedAt,
			}
			complete := state.Status == prizegivingvalue.StageRevealed
			if complete && !reconciler.completed[key] {
				notify = true
			}
			next[key] = complete
		}
	}
	for key, complete := range reconciler.completed {
		if kept[key.sessionID] && key.eventID == scan.EventID {
			next[key] = complete
		}
	}
	reconciler.completed = next
	if notify {
		reconciler.service.notifyOutput(false)
	}
}

// outstanding returns the Ceremonies with outstanding work, oldest work
// first. It removes the retry entry of a Ceremony that a clean scan finds
// at or after its retry time.
func (reconciler *timedRevealReconciler) outstanding(
	scan store.TimedRevealScan,
	mono time.Time,
) []timedRevealWork {
	var work []timedRevealWork
	for _, entry := range scan.Ceremonies {
		if entry.Deferred || entry.Err != nil {
			continue
		}
		items := results.OutstandingInScan(entry)
		if len(items) == 0 {
			if retry, found := reconciler.retry[entry.SessionID]; found && !retry.retryAt.After(mono) {
				delete(reconciler.retry, entry.SessionID)
			}
			continue
		}
		found := timedRevealWork{sessionID: entry.SessionID}
		for _, state := range entry.States {
			if !slices.ContainsFunc(items, func(item results.ResultItemRef) bool {
				return sameIdentity(item, state.Ref)
			}) || state.RevealCompletedAt.IsZero() {
				continue
			}
			if found.oldest.IsZero() || state.RevealCompletedAt.Before(found.oldest) {
				found.oldest = state.RevealCompletedAt
			}
		}
		work = append(work, found)
	}
	slices.SortStableFunc(work, func(first, second timedRevealWork) int {
		return first.oldest.Compare(second.oldest)
	})
	return work
}

func sameIdentity(item results.ResultItemRef, ref store.PrizegivingResultItemRef) bool {
	return string(item.Kind) == string(ref.Kind) &&
		item.CompetitionSessionID == ref.CompetitionSessionID &&
		item.AwardKey == ref.AwardKey
}

// pass runs one host pass for one Ceremony and updates its retry entry.
func (reconciler *timedRevealReconciler) pass(
	ctx context.Context,
	eventID int,
	work timedRevealWork,
) {
	_, span := reconciler.telemetry.tracer.Start(
		context.WithoutCancel(ctx), "program.timed_reveal.pass",
		trace.WithNewRoot(),
		trace.WithAttributes(attribute.Int("event_id", eventID), attribute.Int("session_id", work.sessionID)),
	)
	defer span.End()
	var (
		outcome results.TimedRevealOutcome
		err     error
	)
	if passHook != nil {
		outcome, err = passHook(work.sessionID)
	}
	if outcome == "" && err == nil {
		outcome, err = reconciler.service.publications.CompleteTimedReveals(ctx, results.CompleteTimedRevealsInput{
			EventID: eventID, SessionID: work.sessionID,
			Deadline: time.Now().Add(passTimeout), Caller: results.CallerReconciler,
		})
	}
	end := reconciler.config.Monotonic()
	switch {
	case err != nil:
		span.SetStatus(codes.Error, "timed Reveal pass failed")
		span.SetAttributes(attribute.String("outcome", "error"))
		reconciler.fail(ctx, eventID, work.sessionID, "pass", results.TimedRevealErrorClass(err), end)
	case outcome == results.TimedRevealPublished:
		span.SetAttributes(attribute.String("outcome", string(outcome)))
		delete(reconciler.retry, work.sessionID)
		delay := max(reconciler.service.now().UTC().Sub(work.oldest), 0)
		reconciler.telemetry.published(ctx, delay)
		reconciler.telemetry.logger.LogAttrs(ctx, slog.LevelDebug, "timed Reveal published",
			slog.String("component", "program"), slog.Int("event_id", eventID),
			slog.Int("session_id", work.sessionID), slog.Duration("delay", delay))
	case outcome == results.TimedRevealNotApplicable:
		span.SetAttributes(attribute.String("outcome", string(outcome)))
		reconciler.fail(ctx, eventID, work.sessionID, "pass", "ineligible", end)
	default:
		span.SetAttributes(attribute.String("outcome", string(outcome)))
		reconciler.fail(ctx, eventID, work.sessionID, "pass", "disagreement", end)
	}
}

// fail makes or advances the retry entry of one Ceremony. Its retry time
// counts from end, the monotonic reading at the end of the failed attempt.
func (reconciler *timedRevealReconciler) fail(
	ctx context.Context,
	eventID, sessionID int,
	stage, class string,
	end time.Time,
) {
	entry := reconciler.retry[sessionID]
	previous := entry.class
	entry.attempts++
	entry.retryAt = end.Add(timedRevealBackoff(entry.attempts))
	entry.class, entry.stage = class, stage
	reconciler.retry[sessionID] = entry
	level := slog.LevelDebug
	if entry.attempts == 1 || class != previous {
		level = slog.LevelWarn
	}
	reconciler.telemetry.logger.LogAttrs(ctx, level, "timed Reveal attempt failed",
		slog.String("component", "program"), slog.Int("event_id", eventID),
		slog.Int("session_id", sessionID), slog.String("stage", stage),
		slog.Int("attempt", entry.attempts), slog.String("error_class", class))
}

// nextWait returns the wait until the next scan: the earliest deadline of
// a pending timed Reveal, 1 s while a Reveal is held, the retry time of a
// present Ceremony, or the safety rescan. It is never negative.
func (reconciler *timedRevealReconciler) nextWait(
	scan store.TimedRevealScan,
	present map[int]bool,
	wall, mono time.Time,
) time.Duration {
	end := reconciler.config.Monotonic()
	elapsed := end.Sub(mono)
	wait := timedRevealRescan
	for _, entry := range scan.Ceremonies {
		for _, state := range entry.States {
			if state.Status != prizegivingvalue.StageRevealing || state.RevealStartedAt.IsZero() {
				continue
			}
			if !state.RevealPausedAt.IsZero() {
				wait = min(wait, timedRevealHeldCheck)
				continue
			}
			deadline := state.RevealStartedAt.Add(state.RevealDuration + state.RevealPausedDuration)
			wait = min(wait, deadline.Sub(wall)-elapsed)
		}
	}
	for sessionID, entry := range reconciler.retry {
		if present[sessionID] {
			wait = min(wait, entry.retryAt.Sub(end))
		}
	}
	return max(wait, 0)
}

// timedRevealTelemetry holds the outputs of one run.
type timedRevealTelemetry struct {
	logger        *slog.Logger
	tracer        trace.Tracer
	scans         metric.Int64Counter
	scanErrors    metric.Int64Counter
	delay         metric.Float64Histogram
	scanDurations metric.Float64Histogram
}

func newTimedRevealTelemetry(config TimedRevealConfig) (timedRevealTelemetry, error) {
	telemetry := timedRevealTelemetry{logger: config.Logger}
	if telemetry.logger == nil {
		telemetry.logger = slog.New(slog.DiscardHandler)
	}
	tracerProvider := config.TracerProvider
	if tracerProvider == nil {
		tracerProvider = tracenoop.NewTracerProvider()
	}
	telemetry.tracer = tracerProvider.Tracer("github.com/dotwaffle/beamers/internal/programcontrol")
	meterProvider := config.MeterProvider
	if meterProvider == nil {
		meterProvider = metricnoop.NewMeterProvider()
	}
	meter := meterProvider.Meter("github.com/dotwaffle/beamers/internal/programcontrol")
	var err error
	if telemetry.scans, err = meter.Int64Counter("beamers.program.timed_reveal.scans",
		metric.WithDescription("Scans for timed Reveals by outcome."), metric.WithUnit("{scan}"),
	); err != nil {
		return timedRevealTelemetry{logger: telemetry.logger}, err
	}
	if telemetry.scanErrors, err = meter.Int64Counter("beamers.program.timed_reveal.scan_entry_errors",
		metric.WithDescription("Ceremony entries of timed Reveal scans that failed to load."),
		metric.WithUnit("{ceremony}"),
	); err != nil {
		return timedRevealTelemetry{logger: telemetry.logger}, err
	}
	if telemetry.delay, err = meter.Float64Histogram("beamers.program.timed_reveal.delay",
		metric.WithDescription("Time from the completion of a timed Reveal to its publication by the reconciler."),
		metric.WithUnit("s"),
	); err != nil {
		return timedRevealTelemetry{logger: telemetry.logger}, err
	}
	if telemetry.scanDurations, err = meter.Float64Histogram("beamers.program.timed_reveal.scan_duration",
		metric.WithDescription("Duration of one scan for timed Reveals."), metric.WithUnit("s"),
	); err != nil {
		return timedRevealTelemetry{logger: telemetry.logger}, err
	}
	return telemetry, nil
}

func (telemetry timedRevealTelemetry) scanned(ctx context.Context, duration time.Duration, err error) {
	ctx = context.WithoutCancel(ctx)
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	telemetry.scans.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	telemetry.scanDurations.Record(ctx, duration.Seconds())
}

func (telemetry timedRevealTelemetry) entryErrors(ctx context.Context) {
	telemetry.scanErrors.Add(context.WithoutCancel(ctx), 1)
}

func (telemetry timedRevealTelemetry) published(ctx context.Context, delay time.Duration) {
	telemetry.delay.Record(context.WithoutCancel(ctx), delay.Seconds())
}

// ErrTimedRevealsStopped is the cause of a reconciler run that its owner
// stopped.
var ErrTimedRevealsStopped = errors.New("timed Reveal reconciler stopped")
