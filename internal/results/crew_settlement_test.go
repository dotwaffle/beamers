package results_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
)

// observedTelemetry captures the logs, the metrics, and the spans of the
// timed Reveal passes and crew settlements.
type observedTelemetry struct {
	reader *sdkmetric.ManualReader
	spans  *tracetest.SpanRecorder
	mu     sync.Mutex
	logs   bytes.Buffer
}

func (observed *observedTelemetry) Write(data []byte) (int, error) {
	observed.mu.Lock()
	defer observed.mu.Unlock()
	return observed.logs.Write(data)
}

func (observed *observedTelemetry) log() string {
	observed.mu.Lock()
	defer observed.mu.Unlock()
	return observed.logs.String()
}

func observeTelemetry(t *testing.T, fixture *prizegivingtest.Fixture) *observedTelemetry {
	t.Helper()
	observed := &observedTelemetry{reader: sdkmetric.NewManualReader(), spans: tracetest.NewSpanRecorder()}
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(observed.reader))
	if err := fixture.Results.SetTimedRevealTelemetry(results.TimedRevealTelemetry{
		Logger:         slog.New(slog.NewJSONHandler(observed, &slog.HandlerOptions{Level: slog.LevelDebug})),
		MeterProvider:  provider,
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(observed.spans)),
	}); err != nil {
		t.Fatalf("set telemetry: %v", err)
	}
	return observed
}

// sum returns the sum of the points of one counter whose attributes hold
// every pair of match.
func (observed *observedTelemetry) sum(t *testing.T, name string, match ...attribute.KeyValue) int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := observed.reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	var total int64
	for _, scope := range collected.ScopeMetrics {
		for _, found := range scope.Metrics {
			if found.Name != name {
				continue
			}
			data, ok := found.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s is %T", name, found.Data)
			}
		points:
			for _, point := range data.DataPoints {
				for _, pair := range match {
					if value, present := point.Attributes.Value(pair.Key); !present || value != pair.Value {
						continue points
					}
				}
				total += point.Value
			}
		}
	}
	return total
}

// delay returns the number and the sum of the points of the delay histogram.
func (observed *observedTelemetry) delay(t *testing.T) (uint64, float64) {
	t.Helper()
	name := delayHistogram
	var collected metricdata.ResourceMetrics
	if err := observed.reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	var count uint64
	var sum float64
	for _, scope := range collected.ScopeMetrics {
		for _, found := range scope.Metrics {
			if found.Name != name {
				continue
			}
			data, ok := found.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("%s is %T", name, found.Data)
			}
			for _, point := range data.DataPoints {
				count += point.Count
				sum += point.Sum
			}
		}
	}
	return count, sum
}

// countPasses counts the transactions of host passes until the test ends.
func countPasses(t *testing.T) *atomic.Int64 {
	t.Helper()
	calls := &atomic.Int64{}
	results.SetPassSeams(t, nil, nil, func(
		ctx context.Context,
		plan command.Plan[results.Publication],
	) (results.Publication, error) {
		calls.Add(1)
		return results.ExecutePass(ctx, plan)
	}, nil)
	return calls
}

// alwaysDue makes the crew check always report one due Result Item, and
// counts the checks.
func alwaysDue(t *testing.T) *atomic.Int64 {
	t.Helper()
	checks := &atomic.Int64{}
	due := results.ResultItemRef{Kind: results.ResultItemCompetition, CompetitionSessionID: 1, DisplayOrder: 1}
	results.SetTimedRevealsDueFault(t, func() ([]results.ResultItemRef, error) {
		checks.Add(1)
		return []results.ResultItemRef{due}, nil
	})
	return checks
}

func receiptsOf(t *testing.T, fixture *prizegivingtest.Fixture, commandID string) int {
	t.Helper()
	return fixture.Count(t, `SELECT count(*) FROM command_receipts WHERE command_id = ?`, commandID)
}

// requireHostPublished checks that one host pass published and that no
// publication records an Account.
func requireHostPublished(t *testing.T, fixture *prizegivingtest.Fixture) {
	t.Helper()
	if got := accountPublications(t, fixture); got != 0 {
		t.Fatalf("publications with an Account creator = %d, want 0", got)
	}
	if got := fixture.HostReceipts(t); got != 1 {
		t.Fatalf("host receipts = %d, want 1", got)
	}
}

func TestReplayOfACompletedRevealLetsTheHostPublish(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	replay := fixture.ResultAction(t, 0, programcontrol.ResultReplayReveal)
	if _, err := fixture.Program.ActOnResult(t.Context(), fixture.Actor, replay); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	requireHostPublished(t, fixture)
	if publication := fixture.Publication(t, 0); publication.Revision != 1 || len(publication.Items) != 1 {
		t.Fatalf("publication = %+v, want revision 1 with A", publication)
	}
	if got := receiptsOf(t, fixture, replay.CommandID); got != 1 {
		t.Fatalf("Replay receipts = %d, want 1", got)
	}
}

func TestRevealOfTheNextItemLetsTheHostPublishTheLastOne(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	fixture.TakeItem(t, 0, 1)
	fixture.Act(t, 0, programcontrol.ResultReveal)
	requireHostPublished(t, fixture)
	publication := fixture.Publication(t, 0)
	if len(publication.Items) != 1 ||
		publication.Items[0].CompetitionSessionID != fixture.Ceremonies[0].Competitions[0] {
		t.Fatalf("publication items = %+v, want A", publication.Items)
	}
}

func TestSettleDueStopsAfterThreePasses(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.Take(t, 0)
	passes := countPasses(t)
	checks := alwaysDue(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reveal := fixture.ResultAction(t, 0, programcontrol.ResultReveal)
	_, err := fixture.Program.ActOnResult(ctx, fixture.Actor, reveal)
	if !errors.Is(err, programcontrol.ErrTimedRevealSettlement) || command.Recorded(err) {
		t.Fatalf("Result action = %v, want the unrecorded settlement error", err)
	}
	if passes.Load() != 3 || checks.Load() != 4 {
		t.Fatalf("passes = %d, checks = %d, want 3 and 4", passes.Load(), checks.Load())
	}
	if got := receiptsOf(t, fixture, reveal.CommandID); got != 0 {
		t.Fatalf("Result action receipts = %d, want 0", got)
	}
}

func TestSettleDueKeepsTheExpectedRevisions(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	// The input holds the revisions that the operator saw before the pass.
	replay := fixture.ResultAction(t, 0, programcontrol.ResultReplayReveal)
	passes := countPasses(t)
	if _, err := fixture.Program.ActOnResult(t.Context(), fixture.Actor, replay); err != nil {
		t.Fatalf("Replay after a pass: %v", err)
	}
	if passes.Load() != 1 {
		t.Fatalf("passes = %d, want 1", passes.Load())
	}
}

// TestResultActionReadsTheClockAfterTheWriter holds the writer while the
// clock passes the deadline of A. A Take is refused while a Reveal runs, so
// the Replay is of A itself: it arrives while A is Revealing, and it finds A
// due at the writer clock.
func TestResultActionReadsTheClockAfterTheWriter(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(time.Second))
	replay := fixture.ResultAction(t, 0, programcontrol.ResultReplayReveal)
	holder, err := fixture.Storage.BeginCommand(prizegivingtest.HostContext(t.Context()))
	if err != nil {
		t.Fatalf("hold the writer: %v", err)
	}
	// The Replay arrives before the deadline of A: it reads its identity
	// time, then waits for the writer. The clock then moves past the
	// deadline.
	arrived := fixture.Clock.NextRead()
	done := make(chan error, 1)
	go func() {
		_, actErr := fixture.Program.ActOnResult(t.Context(), fixture.Actor, replay)
		done <- actErr
	}()
	<-arrived
	fixture.Clock.Set(revealedAt.Add(revealDuration))
	_ = holder.Rollback()
	if actErr := <-done; actErr != nil {
		t.Fatalf("Replay: %v", actErr)
	}
	if got := accountPublications(t, fixture); got != 0 {
		t.Fatalf("publications with an Account creator = %d, want 0", got)
	}
	if got := fixture.HostReceipts(t); got != 1 {
		t.Fatalf("host receipts = %d, want 1", got)
	}
}

// TestHostConflictIsNotARecordedCrewRefusal makes the first host pass
// collide with an Account receipt. The crew command then fails unrecorded,
// and the same command succeeds after the next pass. The log of the failed
// pass names the crew command and the pass.
func TestHostConflictIsNotARecordedCrewRefusal(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	observed := observeTelemetry(t, fixture)
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	seedAccountReceipt(t, fixture, "complete-timed-reveal-fixed")
	var calls atomic.Int64
	results.SetPassSeams(t, nil, nil, nil, func() string {
		if calls.Add(1) == 1 {
			return "fixed"
		}
		return "fresh"
	})
	replay := fixture.ResultAction(t, 0, programcontrol.ResultReplayReveal)
	_, err := fixture.Program.ActOnResult(t.Context(), fixture.Actor, replay)
	if !errors.Is(err, programcontrol.ErrTimedRevealSettlement) || command.Recorded(err) ||
		errors.Is(err, programcontrol.ErrCommandConflict) {
		t.Fatalf("Result action = %v, want only the unrecorded settlement error", err)
	}
	if got := receiptsOf(t, fixture, replay.CommandID); got != 0 {
		t.Fatalf("Result action receipts = %d, want 0", got)
	}
	requireLog(t, observed, "host pass failed inside a crew command",
		`"command_id":"`+replay.CommandID+`"`, `"host_command_id":"complete-timed-reveal-fixed"`)
	if _, err = fixture.Program.ActOnResult(t.Context(), fixture.Actor, replay); err != nil {
		t.Fatalf("repeated Result action: %v", err)
	}
	requireHostPublished(t, fixture)
}

// lateContext reports a deadline, but its Done channel does not close at
// that deadline. It stands for a request whose timer has not fired yet.
type lateContext struct {
	context.Context //nolint:containedctx // The type is a context that wraps another.
	deadline        time.Time
}

func (ctx lateContext) Deadline() (time.Time, bool) { return ctx.deadline, true }

// TestRequestDeadlineDuringAPassIsNotASettlementError holds the host pass
// until the deadline of the Result action. The action returns the deadline
// error, so the route answers deadline_exceeded and not 503. This is also
// true when the pass ends on its own timer before the request reports its
// end.
func TestRequestDeadlineDuringAPassIsNotASettlementError(t *testing.T) {
	requests := map[string]func(t *testing.T) (context.Context, context.CancelFunc){
		"request ends": func(t *testing.T) (context.Context, context.CancelFunc) {
			t.Helper()
			return context.WithTimeout(t.Context(), 100*time.Millisecond)
		},
		"pass ends first": func(t *testing.T) (context.Context, context.CancelFunc) {
			t.Helper()
			return lateContext{Context: t.Context(), deadline: time.Now().Add(100 * time.Millisecond)}, func() {}
		},
	}
	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
			fixture.TakeAndReveal(t, 0)
			fixture.Clock.Add(revealDuration)
			results.SetPassSeams(t, nil, nil, func(
				ctx context.Context,
				_ command.Plan[results.Publication],
			) (results.Publication, error) {
				<-ctx.Done()
				return results.Publication{}, context.Cause(ctx)
			}, nil)
			ctx, cancel := request(t)
			defer cancel()
			replay := fixture.ResultAction(t, 0, programcontrol.ResultReplayReveal)
			_, err := fixture.Program.ActOnResult(ctx, fixture.Actor, replay)
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, programcontrol.ErrTimedRevealSettlement) {
				t.Fatalf("Result action = %v, want only the deadline error", err)
			}
		})
	}
}

// TestRevealStartIsNotEarlierThanArrival starts a Reveal at 100 while the
// writer is held, and steps the clock back to 90 before the writer is
// released.
func TestRevealStartIsNotEarlierThanArrival(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.Take(t, 0)
	arrival := prizegivingtest.Start.Add(100 * time.Second)
	fixture.Clock.Set(arrival)
	reveal := fixture.ResultAction(t, 0, programcontrol.ResultReveal)
	holder, err := fixture.Storage.BeginCommand(prizegivingtest.HostContext(t.Context()))
	if err != nil {
		t.Fatalf("hold the writer: %v", err)
	}
	arrived := fixture.Clock.NextRead()
	done := make(chan error, 1)
	go func() {
		_, actErr := fixture.Program.ActOnResult(t.Context(), fixture.Actor, reveal)
		done <- actErr
	}()
	<-arrived
	fixture.Clock.Set(prizegivingtest.Start.Add(90 * time.Second))
	_ = holder.Rollback()
	if actErr := <-done; actErr != nil {
		t.Fatalf("Reveal: %v", actErr)
	}
	stored := fixture.StoredStates(t, 0)
	if len(stored) != 1 || !stored[0].RevealStartedAt.Equal(arrival) {
		t.Fatalf("stored states = %+v, want a Reveal start at the arrival", stored)
	}
	fixture.Clock.Set(arrival.Add(revealDuration - time.Nanosecond))
	requirePass(t, fixture, results.TimedRevealNothing)
	fixture.Clock.Set(arrival.Add(revealDuration))
	requirePass(t, fixture, results.TimedRevealPublished)
}

// requireLog fails unless the captured logs hold each text.
func requireLog(t *testing.T, observed *observedTelemetry, texts ...string) {
	t.Helper()
	logs := observed.log()
	for _, text := range texts {
		if !strings.Contains(logs, text) {
			t.Fatalf("logs do not hold %q:\n%s", text, logs)
		}
	}
}
