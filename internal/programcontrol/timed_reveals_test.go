package programcontrol_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/store"
)

// revealDuration is the duration of the SequentialPodium Reveal of the
// fixture.
const revealDuration = 3 * time.Second

// stepGuard is the longest real time that the test waits for the
// reconciler to ask for its next wait. It only stops a broken run.
const stepGuard = 5 * time.Second

// requestedWait is one wait that the reconciler asks for.
type requestedWait struct {
	duration time.Duration
	fire     chan time.Time
}

type scanRecord struct {
	at   time.Duration
	wall time.Time
	scan store.TimedRevealScan
}

type passRecord struct {
	at        time.Duration
	sessionID int
}

// reconcilerRun drives one reconciler run in lockstep. The reconciler asks
// for each wait through After, and the test decides how fake time moves
// before the wait ends.
type reconcilerRun struct {
	t       *testing.T
	fixture *prizegivingtest.Fixture
	stopped <-chan struct{}
	cancel  context.CancelFunc
	waits   chan requestedWait
	done    chan error

	mu     sync.Mutex
	origin time.Time
	mono   time.Time
	scans  []scanRecord
	passes []passRecord
	ended  bool
}

type runOptions struct {
	// scan runs in the scan hook, before the scan is recorded.
	scan func(run *reconcilerRun, scan *store.TimedRevealScan)
	// pass runs in the pass hook.
	pass func(run *reconcilerRun, sessionID int) (results.TimedRevealOutcome, error)
	// scanLimit stops the run after this number of scans. Zero is 200.
	scanLimit int
	meter     metric.MeterProvider
	timeout   time.Duration
}

func startReconciler(t *testing.T, fixture *prizegivingtest.Fixture, options runOptions) *reconcilerRun {
	t.Helper()
	if options.scanLimit == 0 {
		options.scanLimit = 200
	}
	origin := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	run := &reconcilerRun{
		t: t, fixture: fixture, stopped: ctx.Done(), cancel: cancel,
		waits: make(chan requestedWait), done: make(chan error, 1),
		origin: origin, mono: origin,
	}
	programcontrol.SetReconcilerSeams(t,
		func(scan *store.TimedRevealScan) {
			if options.scan != nil {
				options.scan(run, scan)
			}
			run.mu.Lock()
			run.scans = append(run.scans, scanRecord{at: run.mono.Sub(run.origin), wall: fixture.Clock.Now(), scan: *scan})
			count := len(run.scans)
			run.mu.Unlock()
			if count >= options.scanLimit {
				cancel()
			}
		},
		func(sessionID int) (results.TimedRevealOutcome, error) {
			run.mu.Lock()
			run.passes = append(run.passes, passRecord{at: run.mono.Sub(run.origin), sessionID: sessionID})
			run.mu.Unlock()
			if options.pass != nil {
				return options.pass(run, sessionID)
			}
			return "", nil
		},
		options.timeout,
	)
	programcontrol.DrainTimedRevealWake(fixture.Program)
	go func() {
		run.done <- fixture.Program.RunTimedReveals(ctx, programcontrol.TimedRevealConfig{
			MeterProvider: options.meter, After: run.after, Monotonic: run.monotonic,
		})
	}()
	t.Cleanup(run.stop)
	return run
}

func (run *reconcilerRun) after(duration time.Duration) <-chan time.Time {
	fire := make(chan time.Time, 1)
	select {
	case run.waits <- requestedWait{duration: duration, fire: fire}:
	case <-run.stopped:
	}
	return fire
}

func (run *reconcilerRun) monotonic() time.Time {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.mono
}

// elapsed returns the fake monotonic time since the start of the run.
func (run *reconcilerRun) elapsed() time.Duration {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.mono.Sub(run.origin)
}

// advance moves the monotonic and the wall clocks together.
func (run *reconcilerRun) advance(step time.Duration) {
	run.mu.Lock()
	run.mono = run.mono.Add(step)
	run.mu.Unlock()
	run.fixture.Clock.Add(step)
}

func (run *reconcilerRun) stop() {
	run.cancel()
	run.mu.Lock()
	ended := run.ended
	run.mu.Unlock()
	if ended {
		return
	}
	select {
	case err := <-run.done:
		run.requireStopped(err)
	case <-time.After(stepGuard):
		run.t.Error("the reconciler did not stop")
	}
	run.mu.Lock()
	run.ended = true
	run.mu.Unlock()
}

// requireStopped checks that the run ended because the test stopped it.
func (run *reconcilerRun) requireStopped(err error) {
	if !errors.Is(err, context.Canceled) {
		run.t.Errorf("the reconciler ended with %v, want the stop of the test", err)
	}
}

// next returns the next requested wait. It reports false when the run
// ended.
func (run *reconcilerRun) next(guard time.Duration) (requestedWait, bool) {
	run.t.Helper()
	select {
	case wait := <-run.waits:
		return wait, true
	case err := <-run.done:
		run.requireStopped(err)
		run.mu.Lock()
		run.ended = true
		run.mu.Unlock()
		return requestedWait{}, false
	case <-time.After(guard):
		run.t.Fatal("the reconciler asked for no wait")
		return requestedWait{}, false
	}
}

// timedEvent is a test action at one fake monotonic time.
type timedEvent struct {
	at     time.Duration
	action func()
	wake   bool
}

// drive ends each requested wait until fake time passes limit, and returns
// the requested waits. An event happens at its time inside a wait. A wake
// event ends the wait through a wake in place of the timer.
func (run *reconcilerRun) drive(limit time.Duration, events ...timedEvent) []time.Duration {
	run.t.Helper()
	var waits []time.Duration
	for {
		wait, ok := run.next(stepGuard)
		if !ok {
			return waits
		}
		waits = append(waits, wait.duration)
		target := run.elapsed() + wait.duration
		woken := false
		for len(events) > 0 && events[0].at <= target {
			run.advance(events[0].at - run.elapsed())
			events[0].action()
			wake := events[0].wake
			events = events[1:]
			if wake {
				programcontrol.WakeTimedReveals(run.fixture.Program)
				woken = true
				break
			}
		}
		if woken {
			continue
		}
		if target > limit {
			return waits
		}
		run.advance(target - run.elapsed())
		wait.fire <- time.Time{}
	}
}

func (run *reconcilerRun) scanTimes() []time.Duration {
	run.mu.Lock()
	defer run.mu.Unlock()
	times := make([]time.Duration, 0, len(run.scans))
	for _, scan := range run.scans {
		times = append(times, scan.at)
	}
	return times
}

func (run *reconcilerRun) passTimes(sessionID int) []time.Duration {
	run.mu.Lock()
	defer run.mu.Unlock()
	var times []time.Duration
	for _, pass := range run.passes {
		if pass.sessionID == sessionID {
			times = append(times, pass.at)
		}
	}
	return times
}

func seconds(values ...float64) []time.Duration {
	durations := make([]time.Duration, 0, len(values))
	for _, value := range values {
		durations = append(durations, time.Duration(value*float64(time.Second)))
	}
	return durations
}

func requireTimes(t *testing.T, name string, got, want []time.Duration) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", name, got, want)
	}
}

func requirePublished(t *testing.T, fixture *prizegivingtest.Fixture, ceremony, revision int) {
	t.Helper()
	if got := fixture.Publication(t, ceremony).Revision; got != revision {
		t.Fatalf("publication revision of Ceremony %d = %d, want %d", ceremony, got, revision)
	}
}

// TestMalformedCeremonyDoesNotStopAHealthyPublication stores Result Item
// states that do not decode in one Ceremony. The reconciler still publishes
// the completed Reveal of the other Ceremony.
func TestMalformedCeremonyDoesNotStopAHealthyPublication(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{Ceremonies: 2})
	fixture.TakeAndReveal(t, 1)
	fixture.Exec(t, `UPDATE prizegivings SET item_states = 'not JSON' WHERE ceremony_session_id = ?`,
		fixture.Ceremonies[0].ID)
	run := startReconciler(t, fixture, runOptions{})
	run.drive(5 * time.Second)
	requirePublished(t, fixture, 1, 1)
}

// failingMeterProvider refuses to create a counter.
type failingMeterProvider struct{ metricnoop.MeterProvider }

func (failingMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return failingMeter{}
}

type failingMeter struct{ metricnoop.Meter }

func (failingMeter) Int64Counter(string, ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	return nil, errors.New("instrument refused")
}

// TestReconcilerRunsWhenMetricsFail gives the reconciler a meter provider
// that refuses its instruments. The reconciler runs without metrics and
// still publishes.
func TestReconcilerRunsWhenMetricsFail(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	run := startReconciler(t, fixture, runOptions{meter: failingMeterProvider{}})
	run.drive(5 * time.Second)
	requirePublished(t, fixture, 0, 1)
}

func setActiveEvent(run *reconcilerRun, value any) func() {
	return func() {
		if err := run.fixture.ExecContext(context.Background(),
			`UPDATE installations SET active_event_id = ?`, value); err != nil {
			run.t.Errorf("set the Active Event: %v", err)
		}
	}
}

// TestReconcilerPublishesWithNoReader also checks that the pass records
// one delay. The pass records it through the Results service, and the
// reconciler records none of its own.
func TestReconcilerPublishesWithNoReader(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	if err := fixture.Results.SetTimedRevealTelemetry(results.TimedRevealTelemetry{MeterProvider: provider}); err != nil {
		t.Fatalf("set the pass telemetry: %v", err)
	}
	fixture.TakeAndReveal(t, 0)
	run := startReconciler(t, fixture, runOptions{meter: provider})
	run.drive(5 * time.Second)
	requirePublished(t, fixture, 0, 1)
	if !fixture.AddedByHost(t, fixture.Ceremonies[0].Competitions[0]) {
		t.Fatal("an Account revision added A")
	}
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	var count uint64
	var sum float64
	for _, scope := range collected.ScopeMetrics {
		for _, found := range scope.Metrics {
			if found.Name != "beamers.program.timed_reveal.delay" {
				continue
			}
			histogram, ok := found.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("delay data = %T, want a histogram", found.Data)
			}
			for _, point := range histogram.DataPoints {
				count += point.Count
				sum += point.Sum
			}
		}
	}
	if count != 1 || sum != 0 {
		t.Fatalf("delay = %d points with sum %v, want one point of zero", count, sum)
	}
}

func TestReconcilerMakesNoPassBeforeTheDeadline(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	run := startReconciler(t, fixture, runOptions{})
	waits := run.drive(revealDuration + time.Second)
	if len(waits) == 0 || waits[0] != revealDuration {
		t.Fatalf("waits = %v, want %v first", waits, revealDuration)
	}
	requireTimes(t, "scans", run.scanTimes(), seconds(0, 3))
	requireTimes(t, "passes", run.passTimes(fixture.Ceremonies[0].ID), seconds(3))
}

// TestReconcilerFindsAStoredRevealedItem stores A as Revealed through the
// pause reconciliation of an Override write, with no publication. The
// reconciler then publishes A, and a new reconciler finds nothing.
func TestReconcilerFindsAStoredRevealedItem(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(time.Second))
	fixture.ReplaceProgramOutput(t, 0, 2*time.Second)
	fixture.Clock.Set(revealedAt.Add(revealDuration + 3*time.Second))
	fixture.ReplaceProgramOutput(t, 0, 2*time.Second)
	if stored := fixture.StoredStates(t, 0); len(stored) != 1 || stored[0].Status != "Revealed" {
		t.Fatalf("stored states = %+v, want A Revealed", stored)
	}
	requirePublished(t, fixture, 0, 0)
	first := startReconciler(t, fixture, runOptions{})
	first.drive(time.Second)
	requirePublished(t, fixture, 0, 1)
	first.stop()
	second := startReconciler(t, fixture, runOptions{})
	second.drive(time.Second)
	if passes := second.passTimes(fixture.Ceremonies[0].ID); len(passes) != 0 {
		t.Fatalf("passes after a restart = %v, want none", passes)
	}
	requirePublished(t, fixture, 0, 1)
}

// TestReconcilerPublishesAfterTheEventReturns ends the Active Event after
// the scan lists A and before its pass. The pass is not applicable, and the
// pass after the retry time publishes.
func TestReconcilerPublishesAfterTheEventReturns(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	ceremony := fixture.Ceremonies[0].ID
	var scans int
	run := startReconciler(t, fixture, runOptions{
		scan: func(run *reconcilerRun, scan *store.TimedRevealScan) {
			scans++
			if scans == 2 {
				setActiveEvent(run, nil)()
			}
		},
	})
	run.drive(revealDuration+5*time.Second, timedEvent{
		at: revealDuration + 500*time.Millisecond, action: setActiveEvent(run, fixture.EventID),
	})
	requireTimes(t, "passes", run.passTimes(ceremony), seconds(3, 4))
	requirePublished(t, fixture, 0, 1)
}

// TestFailingCeremonyKeepsItsOwnBackoff fails every pass of A. B publishes
// at its deadline, and A keeps its own retry schedule across a change of
// Active Event and back, and across a step of the wall clock.
func TestFailingCeremonyKeepsItsOwnBackoff(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{Ceremonies: 2})
	start := fixture.Clock.Now()
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Set(start.Add(1500 * time.Millisecond))
	fixture.TakeAndReveal(t, 1)
	fixture.Clock.Set(start.Add(revealDuration))
	a, b := fixture.Ceremonies[0].ID, fixture.Ceremonies[1].ID
	run := startReconciler(t, fixture, runOptions{
		pass: func(_ *reconcilerRun, sessionID int) (results.TimedRevealOutcome, error) {
			if sessionID == a {
				return "", errors.New("render failure")
			}
			return "", nil
		},
	})
	var beforeStep, afterBack, afterForward int64
	events := []timedEvent{
		{at: 8 * time.Second, action: setActiveEvent(run, nil), wake: true},
		{at: 9 * time.Second, action: setActiveEvent(run, fixture.EventID), wake: true},
		{at: 16 * time.Second, wake: true, action: func() {
			beforeStep = fixture.ProgramNotifications.Load()
			// The wall clock steps back below the deadline of A.
			fixture.Clock.Set(start.Add(2 * time.Second))
		}},
		{at: 17 * time.Second, wake: true, action: func() {
			afterBack = fixture.ProgramNotifications.Load()
			fixture.Clock.Set(start.Add(20 * time.Second))
		}},
		{at: 18 * time.Second, action: func() { afterForward = fixture.ProgramNotifications.Load() }},
	}
	run.drive(60*time.Second, events...)
	requireTimes(t, "passes of A", run.passTimes(a), seconds(0, 1, 3, 7, 15, 25, 35, 45, 55))
	requireTimes(t, "passes of B", run.passTimes(b), seconds(1.5))
	requirePublished(t, fixture, 1, 1)
	requirePublished(t, fixture, 0, 0)
	if afterBack != beforeStep || afterForward != afterBack+1 {
		t.Fatalf("notifications = %d, %d, %d, want one at the step forward", beforeStep, afterBack, afterForward)
	}
}

// TestElapsedDeadlineCausesAnImmediateScan makes the pass of A take 500 ms
// of fake time, and B is due 100 ms after A.
func TestElapsedDeadlineCausesAnImmediateScan(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{Ceremonies: 2})
	start := fixture.Clock.Now()
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Set(start.Add(100 * time.Millisecond))
	fixture.TakeAndReveal(t, 1)
	fixture.Clock.Set(start.Add(revealDuration))
	a, b := fixture.Ceremonies[0].ID, fixture.Ceremonies[1].ID
	run := startReconciler(t, fixture, runOptions{
		pass: func(run *reconcilerRun, sessionID int) (results.TimedRevealOutcome, error) {
			if sessionID == a {
				run.advance(500 * time.Millisecond)
			}
			return "", nil
		},
	})
	waits := run.drive(time.Second)
	if len(waits) == 0 || waits[0] != 0 {
		t.Fatalf("waits = %v, want zero first", waits)
	}
	requireTimes(t, "passes of A", run.passTimes(a), seconds(0))
	requireTimes(t, "passes of B", run.passTimes(b), seconds(0.5))
	requirePublished(t, fixture, 1, 1)
}

func TestRevealWakesTheReconciler(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.Take(t, 0)
	run := startReconciler(t, fixture, runOptions{})
	if wait, _ := run.next(stepGuard); wait.duration != 60*time.Second {
		t.Fatalf("first wait = %v, want the 60 s rescan", wait.duration)
	}
	fixture.Act(t, 0, programcontrol.ResultReveal)
	wait, _ := run.next(time.Second)
	if wait.duration != revealDuration {
		t.Fatalf("wait after the Reveal = %v, want %v", wait.duration, revealDuration)
	}
	run.advance(wait.duration)
	wait.fire <- time.Time{}
	run.drive(revealDuration + time.Second)
	requirePublished(t, fixture, 0, 1)
}

func TestWakeDuringAScanIsKept(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	run := startReconciler(t, fixture, runOptions{
		scan: func(*reconcilerRun, *store.TimedRevealScan) {
			once.Do(func() {
				close(entered)
				<-release
			})
		},
	})
	<-entered
	programcontrol.WakeTimedReveals(fixture.Program)
	close(release)
	run.next(stepGuard)
	run.next(time.Second)
	if scans := run.scanTimes(); len(scans) != 2 {
		t.Fatalf("scans = %v, want two", scans)
	}
}

// TestPausedRevealWaitsForItsHorizon pauses the Reveal of A under an
// Override that expires with no write. The reconciler checks the paused
// Reveal each second, and waits for the exact completion after the
// horizon.
func TestPausedRevealWaitsForItsHorizon(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(time.Second))
	fixture.ReplaceProgramOutput(t, 0, 1500*time.Millisecond)
	run := startReconciler(t, fixture, runOptions{scanLimit: 50})
	waits := run.drive(10 * time.Second)
	// The derived completion is at 3.5 s of run time: 2 s of the Reveal
	// remain when the coverage ends at 1.5 s. The pause is checked each
	// second. After its horizon, the wait is the exact completion.
	if len(waits) < 3 || !slices.Equal(waits[:3], []time.Duration{
		time.Second, time.Second, 1500 * time.Millisecond,
	}) {
		t.Fatalf("waits = %v, want 1 s, 1 s and 1.5 s first", waits)
	}
	requireTimes(t, "passes", run.passTimes(fixture.Ceremonies[0].ID), seconds(3.5))
	requirePublished(t, fixture, 0, 1)
}

// TestPausedRevealWaitsForAHorizonUnderASecond pauses the Reveal of A
// with 200 ms left, under an Override that expires after 300 ms. The
// completion comes 500 ms later, sooner than the check each second, so
// the reconciler waits for it.
func TestPausedRevealWaitsForAHorizonUnderASecond(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(revealDuration - 200*time.Millisecond))
	fixture.ReplaceProgramOutput(t, 0, 300*time.Millisecond)
	run := startReconciler(t, fixture, runOptions{scanLimit: 50})
	waits := run.drive(5 * time.Second)
	if len(waits) == 0 || waits[0] != 500*time.Millisecond {
		t.Fatalf("waits = %v, want 500 ms first", waits)
	}
	requireTimes(t, "passes", run.passTimes(fixture.Ceremonies[0].ID), seconds(0.5))
	requirePublished(t, fixture, 0, 1)
}

// TestPausedRevealClearedEarlyPublishesWithinASecond pauses the Reveal of A
// under an Override of 5 minutes. A clear 1 s later ends the pause with no
// wake, and the next check each second finds the completion.
func TestPausedRevealClearedEarlyPublishesWithinASecond(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(time.Second))
	cover := fixture.ReplaceProgramOutput(t, 0, 5*time.Minute)
	run := startReconciler(t, fixture, runOptions{scanLimit: 50})
	run.drive(70*time.Second, timedEvent{at: time.Second, action: func() {
		fixture.ClearOverride(t, cover)
	}})
	// The Reveal paused for 1 s, so it completes at 3 s of run time.
	requireTimes(t, "passes", run.passTimes(fixture.Ceremonies[0].ID), seconds(3))
	requirePublished(t, fixture, 0, 1)
}

// TestHeldRevealIsCheckedEachSecond pauses the Reveal of A under an
// Override until cleared. Only a write can end that pause.
func TestHeldRevealIsCheckedEachSecond(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(time.Second))
	fixture.ReplaceProgramOutput(t, 0, 0)
	run := startReconciler(t, fixture, runOptions{scanLimit: 5})
	waits := run.drive(3 * time.Second)
	if len(waits) < 3 || waits[0] != time.Second || waits[1] != time.Second {
		t.Fatalf("waits = %v, want 1 s while held", waits)
	}
	if passes := run.passTimes(fixture.Ceremonies[0].ID); len(passes) != 0 {
		t.Fatalf("passes = %v, want none while held", passes)
	}
}

func TestCompletionNotificationEdges(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{Policy: results.ResultsAtCeremonyEnd})
	fixture.TakeAndReveal(t, 0)
	revealedAt := fixture.Clock.Now()
	run := startReconciler(t, fixture, runOptions{})
	counts := map[string][2]int64{}
	sample := func(name string) func() {
		return func() {
			counts[name] = [2]int64{fixture.DisplayNotifications.Load(), fixture.ProgramNotifications.Load()}
		}
	}
	sample("start")()
	run.drive(140*time.Second,
		timedEvent{at: 2 * time.Second, action: sample("before")},
		timedEvent{at: 4 * time.Second, action: sample("completion")},
		timedEvent{at: 130 * time.Second, action: func() {
			sample("rescans")()
			fixture.Clock.Set(revealedAt.Add(time.Second))
		}, wake: true},
		timedEvent{at: 131 * time.Second, action: func() {
			sample("back")()
			fixture.Clock.Set(revealedAt.Add(200 * time.Second))
		}, wake: true},
		timedEvent{at: 132 * time.Second, action: sample("forward")},
	)
	if fixture.Publications.Load() != 0 {
		t.Fatalf("publications = %d, want 0", fixture.Publications.Load())
	}
	want := map[string][2]int64{
		"start": {0, 0}, "before": {0, 0}, "completion": {1, 1},
		"rescans": {1, 1}, "back": {1, 1}, "forward": {2, 2},
	}
	base := counts["start"]
	for name, value := range want {
		got := counts[name]
		if got[0]-base[0] != value[0] || got[1]-base[1] != value[1] {
			t.Fatalf("notifications at %s = %v from %v, want %v more", name, got, base, value)
		}
	}
}

// TestPassTimeoutReleasesTheWriter holds the writer in the pass of A, so
// that pass waits for the writer until its timeout. The pass of B then
// runs.
func TestPassTimeoutReleasesTheWriter(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{Ceremonies: 2})
	start := fixture.Clock.Now()
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Set(start.Add(500 * time.Millisecond))
	fixture.TakeAndReveal(t, 1)
	fixture.Clock.Set(start.Add(4 * time.Second))
	a, b := fixture.Ceremonies[0].ID, fixture.Ceremonies[1].ID
	var mu sync.Mutex
	var holder *store.CommandTx
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if holder != nil {
			_ = holder.Rollback()
		}
	})
	run := startReconciler(t, fixture, runOptions{
		timeout: 300 * time.Millisecond,
		pass: func(_ *reconcilerRun, sessionID int) (results.TimedRevealOutcome, error) {
			mu.Lock()
			defer mu.Unlock()
			switch sessionID {
			case a:
				held, err := fixture.Storage.BeginCommand(prizegivingtest.HostContext(context.Background()))
				if err != nil {
					return "", err
				}
				holder = held
			case b:
				if holder != nil {
					_ = holder.Rollback()
					holder = nil
				}
			}
			return "", nil
		},
	})
	run.next(stepGuard)
	requireTimes(t, "passes of A", run.passTimes(a), seconds(0))
	requireTimes(t, "passes of B", run.passTimes(b), seconds(0))
	requirePublished(t, fixture, 1, 1)
	requirePublished(t, fixture, 0, 0)
}

func TestScanAndPassDisagreementDoesNotSpin(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	run := startReconciler(t, fixture, runOptions{
		pass: func(*reconcilerRun, int) (results.TimedRevealOutcome, error) {
			return results.TimedRevealNothing, nil
		},
	})
	run.drive(60 * time.Second)
	requireTimes(t, "passes", run.passTimes(fixture.Ceremonies[0].ID), seconds(0, 1, 3, 7, 15, 25, 35, 45, 55))
}

// TestScanEntryErrorHasARetrySchedule fails the scan entry of A each time
// the scan loads it.
func TestScanEntryErrorHasARetrySchedule(t *testing.T) {
	failA := func(loads *[]time.Duration) func(*reconcilerRun, *store.TimedRevealScan) {
		return func(run *reconcilerRun, scan *store.TimedRevealScan) {
			for index := range scan.Ceremonies {
				entry := &scan.Ceremonies[index]
				if entry.SessionID == run.fixture.Ceremonies[0].ID && !entry.Deferred {
					entry.Err = errors.New("coverage load failed")
					*loads = append(*loads, run.elapsed())
				}
			}
		}
	}
	t.Run("wakes", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		var loads []time.Duration
		run := startReconciler(t, fixture, runOptions{scan: failA(&loads), scanLimit: 1000})
		var events []timedEvent
		for at := 100 * time.Millisecond; at <= 30*time.Second; at += 100 * time.Millisecond {
			events = append(events, timedEvent{at: at, action: func() {}, wake: true})
		}
		run.drive(30*time.Second, events...)
		run.stop()
		requireTimes(t, "loads", loads, seconds(0, 1, 3, 7, 15, 25))
	})
	t.Run("idle", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		var loads []time.Duration
		run := startReconciler(t, fixture, runOptions{scan: failA(&loads)})
		waits := run.drive(30 * time.Second)
		run.stop()
		requireTimes(t, "loads", loads, seconds(0, 1, 3, 7, 15, 25))
		requireTimes(t, "waits", waits[:5], seconds(1, 2, 4, 8, 10))
	})
}

// TestAbsentCeremonyRetryDoesNotSpin fails the first pass of A, then makes
// A absent from the scan before its retry time.
func TestAbsentCeremonyRetryDoesNotSpin(t *testing.T) {
	failures := func(count int) func(*reconcilerRun, int) (results.TimedRevealOutcome, error) {
		calls := 0
		return func(*reconcilerRun, int) (results.TimedRevealOutcome, error) {
			calls++
			if calls <= count {
				return "", errors.New("render failure")
			}
			return "", nil
		}
	}
	noZero := func(t *testing.T, waits []time.Duration) {
		t.Helper()
		if slices.Contains(waits, 0) {
			t.Fatalf("waits = %v, want no zero wait", waits)
		}
	}
	t.Run("cancel", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		run := startReconciler(t, fixture, runOptions{pass: failures(1), scanLimit: 20})
		waits := run.drive(180*time.Second, timedEvent{at: 500 * time.Millisecond, action: func() {
			if err := fixture.ExecContext(context.Background(),
				`UPDATE sessions SET lifecycle = 'Canceled' WHERE id = ?`, fixture.Ceremonies[0].ID); err != nil {
				t.Errorf("cancel A: %v", err)
			}
		}})
		requireTimes(t, "scans", run.scanTimes(), seconds(0, 1, 61, 121))
		noZero(t, waits)
	})
	t.Run("event", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		run := startReconciler(t, fixture, runOptions{pass: failures(2), scanLimit: 20})
		waits := run.drive(64*time.Second,
			timedEvent{at: 500 * time.Millisecond, action: setActiveEvent(run, nil)},
			timedEvent{at: 30 * time.Second, action: setActiveEvent(run, fixture.EventID)},
		)
		requireTimes(t, "scans", run.scanTimes(), seconds(0, 1, 61, 63))
		requireTimes(t, "passes", run.passTimes(fixture.Ceremonies[0].ID), seconds(0, 61, 63))
		requirePublished(t, fixture, 0, 1)
		noZero(t, waits)
	})
}
