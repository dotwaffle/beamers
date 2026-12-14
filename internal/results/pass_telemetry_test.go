package results_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/store"
)

const (
	delayHistogram = "beamers.program.timed_reveal.delay"
	publishedLog   = "timed Reveal published"
	passSpan       = "program.timed_reveal.pass"
)

// TestCrewPassRecordsThePassTelemetry lets a Result action find A due. The
// host pass that the action runs records the span, the delay, and the log
// of a publication, as a pass of the reconciler does.
func TestCrewPassRecordsThePassTelemetry(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	observed := observeTelemetry(t, fixture)
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration + 2*time.Second)
	replay := fixture.ResultAction(t, 0, programcontrol.ResultReplayReveal)
	if _, err := fixture.Program.ActOnResult(t.Context(), fixture.Actor, replay); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	requireHostPublished(t, fixture)
	if count, sum := observed.delay(t); count != 1 || sum != 2 {
		t.Fatalf("delay = %d points with sum %v, want one point of 2 s", count, sum)
	}
	requireLog(t, observed, publishedLog, `"caller":"result_action"`, `"delay":2000000000`)
	var spans []string
	for _, span := range observed.spans.Ended() {
		if span.Name() != passSpan {
			continue
		}
		attributes := attribute.NewSet(span.Attributes()...)
		caller, _ := attributes.Value("caller")
		outcome, _ := attributes.Value("outcome")
		session, _ := attributes.Value("session_id")
		if session.AsInt64() != int64(ceremonyID(fixture)) {
			t.Fatalf("pass span session_id = %v, want %d", session.String(), ceremonyID(fixture))
		}
		spans = append(spans, caller.AsString()+"/"+outcome.AsString())
	}
	if len(spans) != 1 || spans[0] != "result_action/published" {
		t.Fatalf("pass spans = %v, want one result_action/published", spans)
	}
}

// TestPassDelayComesFromTheItemsItAdds publishes A, then reveals B. The
// pass that adds B measures its delay from the completion of B, not from
// the completion of A, which an earlier pass published.
func TestPassDelayComesFromTheItemsItAdds(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	observed := observeTelemetry(t, fixture)
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	requirePass(t, fixture, results.TimedRevealPublished)
	fixture.TakeItem(t, 0, 1)
	fixture.Act(t, 0, programcontrol.ResultReveal)
	fixture.Clock.Add(revealDuration + 2*time.Second)
	requirePass(t, fixture, results.TimedRevealPublished)
	if publication := fixture.Publication(t, 0); len(publication.Items) != 2 {
		t.Fatalf("publication = %+v, want A and B", publication)
	}
	// The first pass publishes A at its completion, and the second pass
	// publishes B 2 s after its completion.
	if count, sum := observed.delay(t); count != 2 || sum != 2 {
		t.Fatalf("delay = %d points with sum %v, want 0 s and 2 s", count, sum)
	}
}

// TestPassRecordsNothingBeforeItsCommit lets the Apply of a pass succeed and
// then fails the command before its commit. The pass records no delay and
// no publication log.
func TestPassRecordsNothingBeforeItsCommit(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	observed := observeTelemetry(t, fixture)
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	errAfterApply := errors.New("failure after Apply")
	applied := false
	results.SetPassSeams(t, nil, nil, func(
		ctx context.Context,
		plan command.Plan[results.Publication],
	) (results.Publication, error) {
		apply := plan.Apply
		plan.Apply = func(transaction *store.CommandTx) (command.Execution[results.Publication], error) {
			execution, err := apply(transaction)
			if err != nil {
				return execution, err
			}
			applied = true
			return command.Execution[results.Publication]{}, errAfterApply
		}
		return results.ExecutePass(ctx, plan)
	}, nil)
	if _, err := completeTimedReveals(t, fixture, t.Context()); !errors.Is(err, errAfterApply) {
		t.Fatalf("host pass = %v, want %v", err, errAfterApply)
	}
	if !applied {
		t.Fatal("the Apply of the pass found nothing to publish")
	}
	if count, _ := observed.delay(t); count != 0 {
		t.Fatalf("delay points = %d, want 0", count)
	}
	if logs := observed.log(); strings.Contains(logs, publishedLog) {
		t.Fatalf("logs hold a publication:\n%s", logs)
	}
	if got := fixture.HostReceipts(t); got != 0 {
		t.Fatalf("host receipts = %d, want 0", got)
	}
}

// refusedHistogramProvider refuses each histogram and creates every other
// instrument.
type refusedHistogramProvider struct{ metric.MeterProvider }

func (provider refusedHistogramProvider) Meter(name string, options ...metric.MeterOption) metric.Meter {
	return refusedHistogramMeter{provider.MeterProvider.Meter(name, options...)}
}

type refusedHistogramMeter struct{ metric.Meter }

func (refusedHistogramMeter) Float64Histogram(
	string, ...metric.Float64HistogramOption,
) (metric.Float64Histogram, error) {
	return nil, errors.New("histogram refused")
}

// TestPassesRunWhenTheDelayHistogramIsRefused gives the Results service a
// meter provider that refuses the delay histogram. The telemetry setup
// succeeds with a warning, and a pass publishes and is counted.
func TestPassesRunWhenTheDelayHistogramIsRefused(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	observed := &observedTelemetry{reader: sdkmetric.NewManualReader()}
	if err := fixture.Results.SetTimedRevealTelemetry(results.TimedRevealTelemetry{
		Logger: slog.New(slog.NewJSONHandler(observed, &slog.HandlerOptions{Level: slog.LevelDebug})),
		MeterProvider: refusedHistogramProvider{
			sdkmetric.NewMeterProvider(sdkmetric.WithReader(observed.reader)),
		},
	}); err != nil {
		t.Fatalf("set telemetry with a refused histogram: %v", err)
	}
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	requirePass(t, fixture, results.TimedRevealPublished)
	if got := observed.sum(t, "beamers.program.timed_reveal.passes",
		attribute.String("outcome", "published")); got != 1 {
		t.Fatalf("published passes = %d, want 1", got)
	}
	requireLog(t, observed, "timed Reveal delay metric unavailable", publishedLog)
}

// TestReplayedPassIsNotCountedAsPublished runs a pass twice with one fixed
// host command ID. The second call replays the receipt of the first: its
// counter point and its span say replayed, and it records no delay and no
// publication log.
func TestReplayedPassIsNotCountedAsPublished(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	observed := observeTelemetry(t, fixture)
	results.SetPassSeams(t, nil, nil, nil, func() string { return "fixed" })
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration + 2*time.Second)
	requirePass(t, fixture, results.TimedRevealPublished)
	requirePass(t, fixture, results.TimedRevealReplayed)
	for outcome, want := range map[string]int64{"published": 1, "replayed": 1} {
		if got := observed.sum(t, "beamers.program.timed_reveal.passes",
			attribute.String("outcome", outcome)); got != want {
			t.Fatalf("%s passes = %d, want %d", outcome, got, want)
		}
	}
	var outcomes []string
	for _, span := range observed.spans.Ended() {
		if span.Name() != passSpan {
			continue
		}
		attributes := attribute.NewSet(span.Attributes()...)
		outcome, _ := attributes.Value("outcome")
		outcomes = append(outcomes, outcome.AsString())
	}
	if len(outcomes) != 2 || outcomes[0] != "published" || outcomes[1] != "replayed" {
		t.Fatalf("pass span outcomes = %v, want published then replayed", outcomes)
	}
	if count, _ := observed.delay(t); count != 1 {
		t.Fatalf("delay points = %d, want 1, from the first pass only", count)
	}
	if got := strings.Count(observed.log(), publishedLog); got != 1 {
		t.Fatalf("publication logs = %d, want 1, from the first pass only", got)
	}
}
