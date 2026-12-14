package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

const (
	// lifecycleWait bounds each wait for an event that must happen. It only
	// stops a broken test; a test asserts no upper bound on time.
	lifecycleWait = 30 * time.Second
	// absenceWindow is how long a test watches for an event that must not
	// happen. A slow machine can only make a mutant survive, never make a
	// correct run fail.
	absenceWindow = time.Second
)

// Log messages that the lifecycle tests put in order.
const (
	reconcilerStoppedLog = "timed Reveal reconciler stopped"
	leftBehindLog        = "timed Reveal reconciler left behind at shutdown"
)

// eventLog records test events and log messages in the order they happen.
type eventLog struct {
	mu      sync.Mutex
	events  []string
	changed chan struct{}
}

func newEventLog() *eventLog {
	return &eventLog{changed: make(chan struct{})}
}

func (log *eventLog) add(event string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.events = append(log.events, event)
	close(log.changed)
	log.changed = make(chan struct{})
}

// only returns the recorded events that are in names, in order.
func (log *eventLog) only(names ...string) []string {
	log.mu.Lock()
	defer log.mu.Unlock()
	var found []string
	for _, event := range log.events {
		if slices.Contains(names, event) {
			found = append(found, event)
		}
	}
	return found
}

// waitFor waits until event is recorded.
func (log *eventLog) waitFor(t *testing.T, event string) {
	t.Helper()
	timeout := time.After(lifecycleWait)
	for {
		log.mu.Lock()
		found, changed := slices.Contains(log.events, event), log.changed
		log.mu.Unlock()
		if found {
			return
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("%q was not recorded; events = %v", event, log.only(event))
		}
	}
}

// eventHandler is a log handler that records the message of each record.
type eventHandler struct{ log *eventLog }

func (eventHandler) Enabled(context.Context, slog.Level) bool { return true }

func (handler eventHandler) Handle(_ context.Context, record slog.Record) error {
	handler.log.add(record.Message)
	return nil
}

func (handler eventHandler) WithAttrs([]slog.Attr) slog.Handler { return handler }

func (handler eventHandler) WithGroup(string) slog.Handler { return handler }

// heldPass is the clock of an installation. It holds each host pass at its
// clock read in applyTimedRevealPass, which comes after the admission check
// of the pass, while the pass holds the writer. The clock finds that read by
// the stack of its caller, so no other read of the clock waits.
type heldPass struct {
	at      time.Time
	events  *eventLog
	entered chan struct{}
	release chan struct{}
	entries atomic.Int32
	once    sync.Once
}

func newHeldPass(events *eventLog) *heldPass {
	return &heldPass{
		at:      prizegivingtest.Start.Add(time.Minute),
		events:  events,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (held *heldPass) now() time.Time {
	if inHostPassApply() {
		if held.entries.Add(1) == 1 {
			held.events.add("pass held")
			close(held.entered)
		}
		<-held.release
	}
	return held.at
}

// waitEntered waits until the first pass is held.
func (held *heldPass) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-held.entered:
	case <-time.After(lifecycleWait):
		t.Fatal("no host pass reached its clock read")
	}
}

// free lets each held pass and each later pass continue.
func (held *heldPass) free() {
	held.once.Do(func() {
		held.events.add("pass released")
		close(held.release)
	})
}

func inHostPassApply() bool {
	callers := make([]uintptr, 64)
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "results.(*Service).applyTimedRevealPass") {
			return true
		}
		if !more {
			return false
		}
	}
}

// passContexts is the tracer provider of an installation. It records the
// context of the first store span that a host pass starts inside its
// command. That context comes from the pass context, so it ends when the
// pass context ends, with the same cause.
type passContexts struct {
	tracenoop.TracerProvider
	once     sync.Once
	captured chan context.Context
}

func newPassContexts() *passContexts {
	return &passContexts{captured: make(chan context.Context, 1)}
}

func (contexts *passContexts) Tracer(string, ...trace.TracerOption) trace.Tracer {
	return passContextTracer{contexts: contexts}
}

type passContextTracer struct {
	tracenoop.Tracer
	contexts *passContexts
}

func (tracer passContextTracer) Start(
	ctx context.Context,
	name string,
	options ...trace.SpanStartOption,
) (context.Context, trace.Span) {
	if inHostPassCommand() {
		tracer.contexts.once.Do(func() { tracer.contexts.captured <- ctx })
	}
	return tracer.Tracer.Start(ctx, name, options...)
}

// first returns the recorded context of the first pass.
func (contexts *passContexts) first(t *testing.T) context.Context {
	t.Helper()
	select {
	case ctx := <-contexts.captured:
		return ctx
	case <-time.After(lifecycleWait):
		t.Fatal("no host pass started a store span")
		return nil
	}
}

// inHostPassCommand reports whether the caller runs inside the command of
// a host pass, where each context comes from the pass context.
func inHostPassCommand() bool {
	callers := make([]uintptr, 64)
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers)])
	command, pass := false, false
	for {
		frame, more := frames.Next()
		command = command || strings.Contains(frame.Function, "/internal/command.Execute[")
		pass = pass || strings.HasSuffix(frame.Function, "results.(*Service).completeTimedReveals")
		if !more {
			return command && pass
		}
	}
}

// requireStoppedPass waits until the context of a held pass ends, and
// checks that the stop of the reconciler ended it. The pass has its own
// deadline, so an end for another cause does not prove the stop.
func requireStoppedPass(t *testing.T, passContext context.Context) {
	t.Helper()
	select {
	case <-passContext.Done():
	case <-time.After(lifecycleWait):
		t.Fatal("the context of the held pass did not end")
	}
	if cause := context.Cause(passContext); !errors.Is(cause, programcontrol.ErrTimedRevealsStopped) {
		t.Fatalf("the held pass ended with %v, want %v", cause, programcontrol.ErrTimedRevealsStopped)
	}
}

// timedRevealApplication is an application over a Live Ceremony whose
// timed Reveal of A completed and is not published.
type timedRevealApplication struct {
	*application
	fixture *prizegivingtest.Fixture
	// initial is the installation that the test opened.
	initial *operations.Installation
	events  *eventLog
	// passes records the pass contexts of the initial installation.
	passes *passContexts
}

// newTimedRevealApplication opens the installation of a fixture with now as
// its clock, as the process start does, and builds an application over it.
// The logs of both go to events. It starts no reconciler.
func newTimedRevealApplication(
	t *testing.T,
	events *eventLog,
	now func() time.Time,
) *timedRevealApplication {
	t.Helper()
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	if err := fixture.Storage.Close(); err != nil {
		t.Fatalf("close the fixture storage: %v", err)
	}
	// The fixture cleanup closes nothing more.
	fixture.Storage = nil
	logger := slog.New(eventHandler{log: events})
	displayStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		t.Fatalf("create Display stream: %v", err)
	}
	programStream, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		t.Fatalf("create Program Output stream: %v", err)
	}
	attachmentsDir := filepath.Join(fixture.DataDir, "attachments")
	passes := newPassContexts()
	installation, err := operations.OpenInstallationWithConfig(t.Context(), operations.OpenConfig{
		DataDir: fixture.DataDir, AttachmentsDir: attachmentsDir,
		NotifyDisplays: displayStream.Notify, NotifyProgram: programStream.Notify,
		Logger: logger, Now: now,
		TracerProvider: passes, MeterProvider: metricnoop.NewMeterProvider(),
	})
	if err != nil {
		t.Fatalf("open the installation: %v", err)
	}
	found, err := newApplication(t.Context(), applicationConfig{
		Config: Config{
			DataDir: fixture.DataDir, AttachmentsDir: attachmentsDir,
			BuildVersion: "test", Logger: logger,
			TracerProvider: tracenoop.NewTracerProvider(),
			MeterProvider:  metricnoop.NewMeterProvider(),
			Propagator:     propagation.TraceContext{},
		},
		Installation:    installation,
		ListenerAddress: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
		DisplayStream:   displayStream, ProgramStream: programStream,
	})
	if err != nil {
		_ = installation.Close()
		t.Fatalf("build application: %v", err)
	}
	t.Cleanup(func() { closeWithin(t, found) })
	return &timedRevealApplication{application: found, fixture: fixture, initial: installation, events: events,
		passes: passes,
	}
}

// closeWithin closes the application and fails the test when Close does
// not return in time.
func closeWithin(t *testing.T, application *application) {
	t.Helper()
	closed := make(chan error, 1)
	go func() { closed <- application.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("close application: %v", err)
		}
	case <-time.After(lifecycleWait):
		t.Error("the application did not close")
	}
}

// startReconcilerAtProcessStart starts the reconciler of the current
// installation, as Run does at process start.
func (found *timedRevealApplication) startReconcilerAtProcessStart() {
	found.mu.Lock()
	defer found.mu.Unlock()
	found.startTimedRevealsLocked()
}

// toUpgradeMaintenance puts the application in upgrade maintenance with a
// prepared upgrade that applies with no change, and closes the initial
// installation, so the upgrade admission opens it again.
func (found *timedRevealApplication) toUpgradeMaintenance(t *testing.T) {
	t.Helper()
	previous := applyUpgrade
	applyUpgrade = func(
		context.Context, *operations.Upgrade, operations.UpgradeApproval,
	) (operations.UpgradeResult, error) {
		return operations.UpgradeResult{}, nil
	}
	t.Cleanup(func() { applyUpgrade = previous })
	found.mu.Lock()
	found.installation = nil
	found.upgrade = &operations.Upgrade{}
	found.maintenance = true
	found.maintenanceKind = "upgrade"
	found.mu.Unlock()
	if err := found.initial.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
}

// current returns the installation that the application admits now.
func (found *timedRevealApplication) current() *operations.Installation {
	found.mu.Lock()
	defer found.mu.Unlock()
	return found.installation
}

// requireNoPublication checks that no host pass committed.
func (found *timedRevealApplication) requireNoPublication(t *testing.T) {
	t.Helper()
	if got := found.fixture.HostReceipts(t); got != 0 {
		t.Fatalf("host receipts = %d, want 0", got)
	}
	if got := found.fixture.Count(t, `SELECT count(*) FROM results_publications`); got != 0 {
		t.Fatalf("publications = %d, want 0", got)
	}
}

// requireHostPublication checks that one host pass published A.
func (found *timedRevealApplication) requireHostPublication(t *testing.T) {
	t.Helper()
	if got := found.fixture.HostReceipts(t); got != 1 {
		t.Fatalf("host receipts = %d, want 1", got)
	}
	if !found.fixture.AddedByHost(t, found.fixture.Ceremonies[0].Competitions[0]) {
		t.Fatal("an Account revision added A")
	}
}

// openWriterProbe opens the database file for a test that checks whether
// a transaction holds the writer.
func openWriterProbe(t *testing.T, dataDir string, busy time.Duration) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?mode=rw&_txlock=immediate&_pragma=busy_timeout(%d)",
		filepath.Join(dataDir, "beamers.db"), busy.Milliseconds(),
	))
	if err != nil {
		t.Fatalf("open the writer probe: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// requireWriterHeld checks that another transaction holds the writer now.
func requireWriterHeld(t *testing.T, dataDir string) {
	t.Helper()
	transaction, err := openWriterProbe(t, dataDir, 0).BeginTx(t.Context(), nil)
	if err == nil {
		_ = transaction.Rollback()
		t.Fatal("the writer is free, want it held by the pass")
	}
	if !writerBusy(err) {
		t.Fatalf("the writer probe failed: %v", err)
	}
}

// waitForTheWriter waits until no transaction holds the writer.
func waitForTheWriter(t *testing.T, dataDir string) {
	t.Helper()
	database := openWriterProbe(t, dataDir, time.Second)
	deadline := time.Now().Add(lifecycleWait)
	for {
		transaction, err := database.BeginTx(t.Context(), nil)
		if err == nil {
			_ = transaction.Rollback()
			return
		}
		if !writerBusy(err) {
			t.Fatalf("the writer probe failed: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the writer stayed held: %v", err)
		}
	}
}

// writerBusy reports whether err is the SQLite answer for a writer that
// another transaction holds.
func writerBusy(err error) bool {
	var failure *sqlite.Error
	return errors.As(err, &failure) && failure.Code()&0xff == sqlite3.SQLITE_BUSY
}

// startsAfterAdmission replaces the start of the reconciler until the test
// ends. Each start records whether the application admits the installation
// that it starts for, and each run reports its waits on the returned
// channel. A wait ends only when the test sends on it, or when the run
// stops.
func startsAfterAdmission(t *testing.T, found *timedRevealApplication) (<-chan chan time.Time, func() []bool) {
	t.Helper()
	waits := make(chan chan time.Time, 16)
	var mu sync.Mutex
	var admitted []bool
	previous := startTimedReveals
	t.Cleanup(func() { startTimedReveals = previous })
	startTimedReveals = func(installation *operations.Installation, config programcontrol.TimedRevealConfig) {
		// The caller holds the application mutex.
		mu.Lock()
		admitted = append(admitted, installation == found.installation &&
			!found.maintenance && found.accepting)
		mu.Unlock()
		config.After = func(time.Duration) <-chan time.Time {
			fire := make(chan time.Time, 1)
			select {
			case waits <- fire:
			default:
			}
			return fire
		}
		previous(installation, config)
	}
	return waits, func() []bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(admitted)
	}
}

// nextWait waits until the reconciler ends an iteration and asks for its
// next wait.
func nextWait(t *testing.T, waits <-chan chan time.Time) chan time.Time {
	t.Helper()
	select {
	case fire := <-waits:
		return fire
	case <-time.After(lifecycleWait):
		t.Fatal("the reconciler ended no iteration")
		return nil
	}
}

// TestAdmittedInstallationPublishesATimedReveal admits a new installation
// with a completed timed Reveal and no reader. The reconciler of that
// installation starts after the admission and publishes the Reveal.
func TestAdmittedInstallationPublishesATimedReveal(t *testing.T) {
	admissions := map[string]func(t *testing.T, found *timedRevealApplication){
		"Restore": func(t *testing.T, found *timedRevealApplication) {
			t.Helper()
			if err := found.runRestoreMaintenance(t.Context(), func() error { return nil }); err != nil {
				t.Fatalf("run Restore maintenance: %v", err)
			}
		},
		"upgrade": func(t *testing.T, found *timedRevealApplication) {
			t.Helper()
			found.toUpgradeMaintenance(t)
			if _, err := found.applyPreparedUpgrade(t.Context(), operations.UpgradeApproval{}); err != nil {
				t.Fatalf("apply the prepared upgrade: %v", err)
			}
		},
	}
	for name, admit := range admissions {
		t.Run(name, func(t *testing.T) {
			found := newTimedRevealApplication(t, newEventLog(), nil)
			waits, admitted := startsAfterAdmission(t, found)
			admit(t, found)
			nextWait(t, waits)
			if got := admitted(); !slices.Equal(got, []bool{true}) {
				t.Fatalf("starts admitted = %v, want one start for the admitted installation", got)
			}
			if found.current() == found.initial {
				t.Fatal("the application still admits the initial installation")
			}
			found.requireHostPublication(t)
		})
	}
}

// TestReconcilerOutlivesTheUpgradeRequest ends the request of the upgrade
// after its admission. The reconciler of the upgraded installation keeps
// running.
func TestReconcilerOutlivesTheUpgradeRequest(t *testing.T) {
	found := newTimedRevealApplication(t, newEventLog(), nil)
	waits, _ := startsAfterAdmission(t, found)
	found.toUpgradeMaintenance(t)
	request, endRequest := context.WithCancel(t.Context())
	defer endRequest()
	if _, err := found.applyPreparedUpgrade(request, operations.UpgradeApproval{}); err != nil {
		t.Fatalf("apply the prepared upgrade: %v", err)
	}
	fire := nextWait(t, waits)
	found.requireHostPublication(t)
	endRequest()
	// The run must not exit: a join with a short limit times out.
	watch, stopWatch := context.WithTimeout(t.Context(), absenceWindow)
	defer stopWatch()
	if err := found.current().WaitTimedReveals(watch); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("join after the request ended = %v, want the run still running", err)
	}
	fire <- time.Time{}
	nextWait(t, waits)
	found.requireHostPublication(t)
}

// TestDrainStopsAnAdmittedPass holds a pass of the reconciler after its
// admission check, while it holds the writer. The in-flight drain does not
// wait for the pass. It stops the reconciler, which cancels the pass, so
// the transaction of the pass rolls back while the pass is still held. The
// pass then writes nothing, and no later pass starts.
func TestDrainStopsAnAdmittedPass(t *testing.T) {
	events := newEventLog()
	held := newHeldPass(events)
	found := newTimedRevealApplication(t, events, held.now)
	t.Cleanup(held.free)
	found.startReconcilerAtProcessStart()
	held.waitEntered(t)
	passContext := found.passes.first(t)
	requireWriterHeld(t, found.fixture.DataDir)
	drained := make(chan struct{})
	go func() {
		found.beginInFlightDrain()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(lifecycleWait):
		t.Fatal("the drain waited for the held pass")
	}
	requireDrainKept(t, found.application)
	requireStoppedPass(t, passContext)
	waitForTheWriter(t, found.fixture.DataDir)
	held.free()
	join, stopJoin := context.WithTimeout(t.Context(), lifecycleWait)
	defer stopJoin()
	if err := found.initial.WaitTimedReveals(join); err != nil {
		t.Fatalf("join the reconciler after the drain: %v", err)
	}
	if got := held.entries.Load(); got != 1 {
		t.Fatalf("held passes = %d, want 1", got)
	}
	found.requireNoPublication(t)
}

// TestShutdownJoinsAnAdmittedPass holds a pass of the reconciler after its
// admission check. The shutdown stops the reconciler first, which cancels
// the pass. It then waits for the run to exit, and closes storage only
// after that, also when its own budget has ended.
func TestShutdownJoinsAnAdmittedPass(t *testing.T) {
	budgets := map[string]struct {
		expired bool
		want    []string
	}{
		"within the budget": {
			want: []string{"pass held", "pass released", reconcilerStoppedLog, "shutdown returned"},
		},
		"after the budget": {
			expired: true,
			want: []string{
				"pass held", leftBehindLog, "pass released", reconcilerStoppedLog, "shutdown returned",
			},
		},
	}
	for name, budget := range budgets {
		t.Run(name, func(t *testing.T) {
			events := newEventLog()
			held := newHeldPass(events)
			found := newTimedRevealApplication(t, events, held.now)
			t.Cleanup(held.free)
			found.startReconcilerAtProcessStart()
			held.waitEntered(t)
			passContext := found.passes.first(t)
			ctx, cancel := context.WithTimeout(t.Context(), 2*lifecycleWait)
			defer cancel()
			if budget.expired {
				cancel()
			}
			returned := make(chan error, 1)
			go func() {
				err := found.shutdown(ctx)
				events.add("shutdown returned")
				returned <- err
			}()
			// The stop cancels the held pass, so its transaction rolls back.
			requireStoppedPass(t, passContext)
			waitForTheWriter(t, found.fixture.DataDir)
			if budget.expired {
				events.waitFor(t, leftBehindLog)
			}
			select {
			case err := <-returned:
				t.Fatalf("the shutdown returned while a pass was held: %v", err)
			case <-time.After(absenceWindow):
			}
			held.free()
			select {
			case err := <-returned:
				if err != nil {
					t.Fatalf("shutdown: %v", err)
				}
			case <-time.After(lifecycleWait):
				t.Fatal("the shutdown did not return")
			}
			got := events.only("pass held", "pass released", reconcilerStoppedLog, leftBehindLog, "shutdown returned")
			if !slices.Equal(got, budget.want) {
				t.Fatalf("events = %v, want %v", got, budget.want)
			}
			found.requireNoPublication(t)
		})
	}
}
