package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/scheduledbackup"
	"github.com/dotwaffle/beamers/internal/store"
)

// testWait bounds each wait of these tests. A pass never waits this long.
const testWait = 10 * time.Second

// fixtureWait bounds the wait for a run to reach its first step after the
// fixture starts. The whole package runs in parallel under the race
// detector, so this step can take much longer than a command.
const fixtureWait = 2 * time.Minute

// manualClock fires the timer of the scheduler only when a test calls fire.
// Its time moves one second at each new timer, so each run has a later
// stamp.
type manualClock struct {
	mu      sync.Mutex
	now     time.Time
	current chan time.Time
	created chan struct{}
}

func newManualClock() *manualClock {
	return &manualClock{
		now:     time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
		created: make(chan struct{}, 64),
	}
}

func (clock *manualClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *manualClock) NewTimer(time.Duration) scheduledbackup.Timer {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(time.Minute)
	clock.current = make(chan time.Time, 1)
	clock.created <- struct{}{}
	return manualTimer{channel: clock.current}
}

// fire waits for the timer of the loop and fires it.
func (clock *manualClock) fire(t *testing.T) {
	t.Helper()
	select {
	case <-clock.created:
	case <-time.After(testWait):
		t.Fatal("the scheduler made no timer")
	}
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(time.Minute)
	clock.current <- clock.now
}

type manualTimer struct{ channel chan time.Time }

func (timer manualTimer) C() <-chan time.Time { return timer.channel }
func (manualTimer) Stop() bool                { return true }

// runPoints is the Point hook of a scheduled Backup test. It pauses one
// point of the first run that reaches it, and reports the end of each run.
type runPoints struct {
	pause     string
	honorCtx  bool
	reached   chan struct{}
	release   chan struct{}
	canceled  chan struct{}
	runEnded  chan struct{}
	paused    atomic.Bool
	extraHook atomic.Pointer[func(context.Context, string) error]
}

func newRunPoints(pause string, honorCtx bool) *runPoints {
	return &runPoints{
		pause: pause, honorCtx: honorCtx,
		reached: make(chan struct{}), release: make(chan struct{}), canceled: make(chan struct{}),
		runEnded: make(chan struct{}, 16),
	}
}

func (points *runPoints) hook(ctx context.Context, point string) error {
	if point == scheduledbackup.PointRunEnd {
		points.runEnded <- struct{}{}
		return nil
	}
	if extra := points.extraHook.Load(); extra != nil {
		if err := (*extra)(ctx, point); err != nil {
			return err
		}
	}
	if point != points.pause || !points.paused.CompareAndSwap(false, true) {
		return nil
	}
	close(points.reached)
	if !points.honorCtx {
		// The pause holds on, as a call that does not return, and reports
		// the cancellation of the run.
		done := ctx.Done()
		for {
			select {
			case <-points.release:
				return nil
			case <-done:
				close(points.canceled)
				done = nil
			}
		}
	}
	select {
	case <-points.release:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// newDisarmedRunPoints pauses nothing until arm is called, so the start
// cleanup can pass the point.
func newDisarmedRunPoints(pause string) *runPoints {
	points := newRunPoints(pause, false)
	points.paused.Store(true)
	return points
}

func (points *runPoints) arm() { points.paused.Store(false) }

func (points *runPoints) waitReached(t *testing.T) {
	t.Helper()
	select {
	case <-points.reached:
	case <-time.After(testWait):
		t.Fatalf("the scheduled run did not reach %s", points.pause)
	}
}

func (points *runPoints) waitRunEnd(t *testing.T) {
	t.Helper()
	select {
	case <-points.runEnded:
	case <-time.After(testWait):
		t.Fatal("the scheduled run did not end")
	}
}

// scheduledFixture is an application with a scheduled Backup that a test
// drives with a manual clock and named points.
type scheduledFixture struct {
	restoreRefusalFixture
	clock     *manualClock
	points    *runPoints
	backupDir string
	hooks     *scheduledbackup.Hooks
}

func newScheduledFixture(t *testing.T, points *runPoints, change func(*scheduledbackup.Hooks)) scheduledFixture {
	t.Helper()
	clock := newManualClock()
	backupDir := filepath.Join(t.TempDir(), "backups")
	if err := os.Mkdir(backupDir, 0o700); err != nil {
		t.Fatalf("create Backup directory: %v", err)
	}
	hooks := &scheduledbackup.Hooks{
		Point:        points.hook,
		ReserveBytes: 1 << 10,
		BlockBytes:   4 << 10,
		DataFree:     func(string) (uint64, error) { return 1 << 40, nil },
	}
	if change != nil {
		change(hooks)
	}
	fixture := newRestoreRefusalFixture(t, func(config *applicationConfig) {
		target, err := scheduledbackup.Validate(scheduledbackup.ValidateInput{
			Settings: scheduledbackup.Settings{
				Dir: backupDir, Interval: time.Minute, KeepLast: 8, KeepDays: 7,
			},
			DataDir: config.DataDir, AttachmentsDir: config.AttachmentsDir, UID: os.Geteuid(),
		})
		if err != nil {
			t.Fatalf("validate scheduled Backup: %v", err)
		}
		config.ScheduledBackup = &target
		config.ScheduledBackupClock = clock
		config.ScheduledBackupHooks = *hooks
	})
	fixture.application.startScheduledBackup()
	// The start cleanup is the first run.
	points.waitRunEnd(t)
	return scheduledFixture{
		restoreRefusalFixture: fixture, clock: clock, points: points, backupDir: backupDir, hooks: hooks,
	}
}

func (fixture scheduledFixture) archives(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(fixture.backupDir)
	if err != nil {
		t.Fatalf("list Backup directory: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (fixture scheduledFixture) staging(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(fixture.dataDir, scheduledbackup.StagingDirName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("list staging: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (fixture scheduledFixture) record(t *testing.T) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(fixture.dataDir, ".beamers-scheduled-backup.json"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read state record: %v", err)
	}
	return string(content)
}

func (fixture scheduledFixture) lastAttempt(t *testing.T) scheduledbackup.Attempt {
	t.Helper()
	status := fixture.application.scheduledBackup.Status()
	if status.LastAttempt == nil {
		t.Fatal("no attempt recorded")
	}
	return *status.LastAttempt
}

// recoverAccount runs a real store write through the application.
func recoverAccount(ctx context.Context, application *application, account string) error {
	_, err := application.RecoverAccount(
		ctx, "uid 0 (root)", hostsocket.RecoverRequest{Account: account, Create: true},
	)
	return err
}

// TestAScheduledRunFromBeforeARestoreWritesNothing proves B2: a worker
// that waits before a gated section while a Restore maintenance closes and
// reopens the gate is refused at that section and at its cleanup. The next
// run after the maintenance works.
func TestAScheduledRunFromBeforeARestoreWritesNothing(t *testing.T) {
	t.Parallel()
	points := newRunPoints(scheduledbackup.PointSnapshotSection, false)
	fixture := newScheduledFixture(t, points, nil)
	record := fixture.record(t)
	fixture.clock.fire(t)
	points.waitReached(t)
	if err := fixture.application.runRestoreMaintenance(t.Context(), func() error { return nil }); err != nil {
		t.Fatalf("Restore maintenance: %v", err)
	}
	close(points.release)
	points.waitRunEnd(t)
	if attempt := fixture.lastAttempt(t); attempt.ReasonClass != scheduledbackup.ClassUnavailable {
		t.Fatalf("attempt of the old worker = %+v", attempt)
	}
	if got := fixture.record(t); got != record {
		t.Fatalf("the old worker changed the state record:\n%s\nwant\n%s", got, record)
	}
	if staging := fixture.staging(t); len(staging) != 0 {
		t.Fatalf("staging = %v", staging)
	}
	if names := fixture.archives(t); len(names) != 0 {
		t.Fatalf("Backup directory = %v", names)
	}
	fixture.clock.fire(t)
	points.waitRunEnd(t)
	if attempt := fixture.lastAttempt(t); attempt.Result != scheduledbackup.ResultSucceeded {
		t.Fatalf("attempt after the Restore = %+v", attempt)
	}
}

// TestARestoreWaitsForTheOpenScheduledSection proves B2: the maintenance
// waits for the gated section that is open before it closes storage.
func TestARestoreWaitsForTheOpenScheduledSection(t *testing.T) {
	t.Parallel()
	points := newRunPoints(scheduledbackup.PointInsideSnapshot, false)
	fixture := newScheduledFixture(t, points, nil)
	fixture.clock.fire(t)
	points.waitReached(t)
	operationRan := make(chan struct{})
	restored := make(chan error, 1)
	go func() {
		restored <- fixture.application.runRestoreMaintenance(t.Context(), func() error {
			close(operationRan)
			return nil
		})
	}()
	// Closing the gate cancels the run that holds the section.
	select {
	case <-points.canceled:
	case <-time.After(testWait):
		t.Fatal("the Restore did not cancel the scheduled run")
	}
	// A Restore that does not wait runs its operation within this bounded
	// wait. A Restore that waits does not run it while the section is open.
	select {
	case <-operationRan:
		t.Fatal("the Restore operation ran while a gated section was open")
	case <-time.After(200 * time.Millisecond):
	}
	close(points.release)
	if err := <-restored; err != nil {
		t.Fatalf("Restore maintenance: %v", err)
	}
	select {
	case <-operationRan:
	default:
		t.Fatal("the Restore operation did not run")
	}
	points.waitRunEnd(t)
	if attempt := fixture.lastAttempt(t); attempt.Result != scheduledbackup.ResultFailed {
		t.Fatalf("attempt = %+v", attempt)
	}
	if names := fixture.archives(t); len(names) != 0 {
		t.Fatalf("Backup directory = %v", names)
	}
}

// TestShutdownLeavesABlockedScheduledRunBehind proves B10: a worker that
// is blocked on the Backup directory does not hold the shutdown. Storage
// is released, and the worker writes nothing when it returns.
func TestShutdownLeavesABlockedScheduledRunBehind(t *testing.T) {
	t.Parallel()
	points := newRunPoints(scheduledbackup.PointWrite, false)
	fixture := newScheduledFixture(t, points, nil)
	record := fixture.record(t)
	fixture.clock.fire(t)
	points.waitReached(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := fixture.application.shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	fixture.application.mu.Lock()
	released := fixture.application.installation == nil
	fixture.application.mu.Unlock()
	if !released {
		t.Fatal("shutdown did not release storage")
	}
	staging := fixture.staging(t)
	close(points.release)
	points.waitRunEnd(t)
	if got := fixture.record(t); got != record {
		t.Fatal("the left worker changed the state record")
	}
	if got := fixture.staging(t); len(got) != len(staging) {
		t.Fatalf("the left worker changed the staging: %v, was %v", got, staging)
	}
	for _, name := range fixture.archives(t) {
		if strings.HasSuffix(name, ".beamers-backup") {
			t.Fatalf("the left worker published %s", name)
		}
	}
}

// TestBrowserStagingStopsAScheduledRun proves B4 step 0 for each browser
// route that stages: registering cancels the run during its destination
// write.
func TestBrowserStagingStopsAScheduledRun(t *testing.T) {
	t.Parallel()
	routes := map[string]func(t *testing.T, fixture scheduledFixture){
		"Restore preview of the API": func(t *testing.T, fixture scheduledFixture) {
			t.Helper()
			fixture.previewAPI(t, []byte("not a Backup"))
		},
		"Restore upload of the installation page": func(t *testing.T, fixture scheduledFixture) {
			t.Helper()
			fixture.previewPage(t, []byte("not a Backup"))
		},
		"Restore upload that fails its CSRF proof": func(t *testing.T, fixture scheduledFixture) {
			t.Helper()
			// Multipart parsing stages the upload before the CSRF check
			// refuses it, so the handler registers before it parses.
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			if err := writer.WriteField("csrf_token", base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, csrfTokenBytes))); err != nil {
				t.Fatalf("write form field: %v", err)
			}
			if err := writer.Close(); err != nil {
				t.Fatalf("close form: %v", err)
			}
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/backstage/installation", &body)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: fixture.token})
			request.AddCookie(&http.Cookie{
				Name: csrfCookieName, Value: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{8}, csrfTokenBytes)),
			})
			response := httptest.NewRecorder()
			fixture.application.ServeHTTP(response, request)
			if response.Code != http.StatusForbidden {
				t.Fatalf("upload with a wrong CSRF proof = %d: %s", response.Code, response.Body.String())
			}
		},
		"Backup download": func(t *testing.T, fixture scheduledFixture) {
			t.Helper()
			body, err := json.Marshal(map[string]any{"mode": backup.Sanitized})
			if err != nil {
				t.Fatalf("encode request: %v", err)
			}
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/admin/backups", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: fixture.token})
			response := httptest.NewRecorder()
			fixture.application.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("Backup download = %d: %s", response.Code, response.Body.String())
			}
		},
	}
	for name, request := range routes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			points := newRunPoints(scheduledbackup.PointWrite, true)
			fixture := newScheduledFixture(t, points, nil)
			fixture.clock.fire(t)
			points.waitReached(t)
			request(t, fixture)
			points.waitRunEnd(t)
			attempt := fixture.lastAttempt(t)
			if attempt.ReasonClass != scheduledbackup.ClassBrowserStaging {
				t.Fatalf("attempt = %+v, want it stopped by browser staging", attempt)
			}
			if names := fixture.archives(t); len(names) != 0 {
				t.Fatalf("Backup directory = %v", names)
			}
			if staging := fixture.staging(t); len(staging) != 0 {
				t.Fatalf("staging = %v", staging)
			}
		})
	}
}

// blockingDestination passes each write to the partial file through write,
// which can delay it, fail it, or forward it to the file.
type blockingDestination struct {
	scheduledbackup.Destination
	write func(file scheduledbackup.File, content []byte) (int, error)
}

func (destination blockingDestination) Create(name string) (scheduledbackup.File, error) {
	file, err := destination.Destination.Create(name)
	if err != nil {
		return nil, err
	}
	return blockingFile{File: file, write: destination.write}, nil
}

type blockingFile struct {
	scheduledbackup.File
	write func(file scheduledbackup.File, content []byte) (int, error)
}

func (file blockingFile) Write(content []byte) (int, error) { return file.write(file.File, content) }

// commandLatencyLimit is the maximum of a durable live-command
// acknowledgment in docs/capacity.md.
const commandLatencyLimit = 2 * time.Second

// runCommands runs write commands one after another until done is closed,
// and returns the count and the longest latency. started, when it is not
// nil, is called as the first command starts.
func runCommands(t *testing.T, application *application, done <-chan struct{}, started func()) (int, time.Duration) {
	t.Helper()
	var slowest time.Duration
	deadline := time.Now().Add(testWait)
	for count := 1; ; count++ {
		if time.Now().After(deadline) {
			t.Errorf("the run did not end while %d write commands ran", count)
			return count, slowest
		}
		begin := time.Now()
		if count == 1 && started != nil {
			started()
		}
		if err := recoverAccount(t.Context(), application, fmt.Sprintf("Ada%d", count)); err != nil {
			t.Errorf("write command %d: %v", count, err)
			return count, slowest
		}
		slowest = max(slowest, time.Since(begin))
		select {
		case <-done:
			return count, slowest
		default:
		}
	}
}

// TestWritesCompleteWhileTheBackupDirectoryBlocksOrFails proves B5(a):
// write commands that run while the destination write of a run is blocked,
// and while it fails, complete within the latency limit.
func TestWritesCompleteWhileTheBackupDirectoryBlocksOrFails(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"blocked", "failing"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			writing := make(chan struct{})
			release := make(chan struct{})
			var once, releaseOnce sync.Once
			releaseWriter := func() { releaseOnce.Do(func() { close(release) }) }
			// A command that waits behind the blocked write would hang the
			// test. The watchdog releases the writer and fails the test. It
			// starts when the write is blocked, so the time that the fixture
			// needs on a loaded machine does not count.
			var timedOut atomic.Bool
			var watchdog atomic.Pointer[time.Timer]
			t.Cleanup(func() {
				if timer := watchdog.Load(); timer != nil {
					timer.Stop()
				}
				releaseWriter()
			})
			points := newRunPoints("", false)
			fixture := newScheduledFixture(t, points, func(hooks *scheduledbackup.Hooks) {
				hooks.OpenDestination = func(path string) (scheduledbackup.Destination, error) {
					destination, err := scheduledbackup.OpenDestination(path)
					write := func(scheduledbackup.File, []byte) (int, error) {
						once.Do(func() { close(writing) })
						<-release
						return 0, errors.New("the Backup directory failed")
					}
					return blockingDestination{Destination: destination, write: write}, err
				}
			})
			fixture.clock.fire(t)
			select {
			case <-writing:
			case <-time.After(fixtureWait):
				t.Fatal("the run did not write")
			}
			watchdog.Store(time.AfterFunc(testWait, func() {
				timedOut.Store(true)
				releaseWriter()
			}))
			runEnded := make(chan struct{})
			if mode == "blocked" {
				// Commands run while the write is blocked, then the write
				// returns.
				blockedDone := make(chan struct{})
				close(blockedDone)
				count, slowest := runCommands(t, fixture.application, blockedDone, nil)
				if timedOut.Load() {
					t.Fatal("a write command waited for the blocked destination write")
				}
				releaseWriter()
				points.waitRunEnd(t)
				reportLatency(t, count, slowest)
			} else {
				// The write fails as the first command starts, and commands
				// run until the failed run has removed its files.
				go func() {
					<-points.runEnded
					close(runEnded)
				}()
				count, slowest := runCommands(t, fixture.application, runEnded, releaseWriter)
				if timedOut.Load() {
					t.Fatal("a write command waited for the destination write")
				}
				reportLatency(t, count, slowest)
			}
			if attempt := fixture.lastAttempt(t); attempt.ReasonClass != scheduledbackup.ClassDestination {
				t.Fatalf("attempt = %+v", attempt)
			}
		})
	}
}

func reportLatency(t *testing.T, count int, slowest time.Duration) {
	t.Helper()
	if count == 0 || slowest > commandLatencyLimit {
		t.Fatalf("%d write commands, the slowest took %s, limit %s", count, slowest, commandLatencyLimit)
	}
	t.Logf("%d write commands, the slowest took %s", count, slowest)
}

// TestAWriteCompletesWhileTheSnapshotHoldsAReadTransaction proves B5(a)
// for the snapshot: the snapshot handle holds a read transaction, and a
// write command completes.
func TestAWriteCompletesWhileTheSnapshotHoldsAReadTransaction(t *testing.T) {
	t.Parallel()
	var application atomic.Pointer[application]
	written := make(chan error, 1)
	points := newRunPoints("", false)
	fixture := newScheduledFixture(t, points, func(hooks *scheduledbackup.Hooks) {
		hooks.SnapshotOpened = func(ctx context.Context, source *store.SnapshotSource) error {
			release, err := source.HoldReadTransaction(ctx)
			if err != nil {
				return err
			}
			written <- recoverAccount(context.WithoutCancel(ctx), application.Load(), "Ada")
			return release()
		}
	})
	application.Store(fixture.application)
	fixture.clock.fire(t)
	select {
	case err := <-written:
		if err != nil {
			t.Fatalf("write during the snapshot: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("the write did not complete while the snapshot held a read transaction")
	}
	points.waitRunEnd(t)
	if attempt := fixture.lastAttempt(t); attempt.Result != scheduledbackup.ResultSucceeded {
		t.Fatalf("attempt = %+v", attempt)
	}
}

// TestDiagnosticsReportTheScheduledBackup proves the diagnostics block of
// B9.
func TestDiagnosticsReportTheScheduledBackup(t *testing.T) {
	t.Parallel()
	points := newRunPoints("", false)
	fixture := newScheduledFixture(t, points, nil)
	fixture.clock.fire(t)
	points.waitRunEnd(t)
	response := httptest.NewRecorder()
	fixture.application.ServeHTTP(response, localRequest(t, "/diagnostics"))
	var found struct {
		Backup struct {
			Scheduled *struct {
				Enabled         bool   `json:"enabled"`
				IntervalSeconds int64  `json:"interval_seconds"`
				Mode            string `json:"mode"`
				LastConfirmed   *struct {
					Name string `json:"name"`
				} `json:"last_confirmed"`
				Unconfirmed []string `json:"unconfirmed"`
				Overdue     bool     `json:"overdue"`
			} `json:"scheduled"`
		} `json:"backup"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &found); err != nil {
		t.Fatalf("decode diagnostics: %v", err)
	}
	scheduled := found.Backup.Scheduled
	if scheduled == nil || !scheduled.Enabled || scheduled.IntervalSeconds != 60 ||
		scheduled.Mode != string(backup.FullFidelity) || scheduled.LastConfirmed == nil ||
		scheduled.Unconfirmed == nil || scheduled.Overdue {
		t.Fatalf("scheduled Backup diagnostics = %s", response.Body.String())
	}
	if names := fixture.archives(t); len(names) != 1 || names[0] != scheduled.LastConfirmed.Name {
		t.Fatalf("Backup directory = %v, diagnostics name %s", names, scheduled.LastConfirmed.Name)
	}
}

// TestShutdownFinalizersReleaseStorageWhileABackupRunIsBlocked proves B10:
// the Backup finalizer is bounded by its phase, and storage still closes.
func TestShutdownFinalizersReleaseStorageWhileABackupRunIsBlocked(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	// The finalizer does not return before the test ends, as a run that
	// the kernel does not return from.
	blocked := make(chan struct{})
	t.Cleanup(func() { close(blocked) })
	// The storage finalizer can still run when finalizeShutdown returns,
	// so the test waits for its signal and reads no shared variable.
	storageRan := make(chan struct{})
	var mu sync.Mutex
	found := make(map[string]string)
	_, _ = finalizeShutdown(
		ctx,
		shutdownFinalizers{
			http: func(context.Context) error { return nil },
			backup: func(context.Context) error {
				<-blocked
				return nil
			},
			storage: func(context.Context) error {
				close(storageRan)
				return nil
			},
		},
		func(result finalizerResult) {
			mu.Lock()
			defer mu.Unlock()
			found[result.name] = result.status()
		},
	)
	select {
	case <-storageRan:
	case <-time.After(testWait):
		t.Fatal("storage did not close while the Backup finalizer was blocked")
	}
	mu.Lock()
	defer mu.Unlock()
	if found["backup"] != "timeout" {
		t.Fatalf("finalizer statuses = %v, want the Backup finalizer timed out", found)
	}
}

// TestTheBackupGateRefusesAdmission proves B2: a run is admitted only with
// the checks of a host command.
func TestTheBackupGateRefusesAdmission(t *testing.T) {
	t.Parallel()
	fixture := newRestoreRefusalFixture(t)
	served := fixture.application
	gate := backupGate{application: served}
	token, err := gate.Admit(func(error) {})
	if err != nil {
		t.Fatalf("admit on an open installation: %v", err)
	}
	token.Release()
	for name, set := range map[string]func(*application, bool){
		"closing":          func(application *application, value bool) { application.closing = value },
		"maintenance":      func(application *application, value bool) { application.maintenance = value },
		"restoring":        func(application *application, value bool) { application.restoring = value },
		"upgrade applying": func(application *application, value bool) { application.upgradeApplying = value },
		"reject mutations": func(application *application, value bool) { application.rejectMutations = value },
		"not accepting":    func(application *application, value bool) { application.accepting = !value },
	} {
		served.mu.Lock()
		set(served, true)
		served.mu.Unlock()
		_, admitErr := gate.Admit(func(error) {})
		served.mu.Lock()
		set(served, false)
		served.mu.Unlock()
		if !errors.Is(admitErr, scheduledbackup.ErrUnavailable) {
			t.Errorf("admit while %s = %v, want unavailable", name, admitErr)
		}
	}
}

// TestAWorkerLeftByShutdownChangesNothingAfterReopen proves B2 and B10: a
// shutdown whose budget ended releases storage while a worker is inside a
// gated section. Storage opens again, the worker resumes, and it starts no
// change of the data directory.
func TestAWorkerLeftByShutdownChangesNothingAfterReopen(t *testing.T) {
	t.Parallel()
	for _, point := range []string{scheduledbackup.PointInsideSnapshot, scheduledbackup.PointStateRename} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			points := newDisarmedRunPoints(point)
			fixture := newScheduledFixture(t, points, nil)
			record := fixture.record(t)
			points.arm()
			fixture.clock.fire(t)
			points.waitReached(t)
			// Staging that the run made before the shutdown stays for the
			// next run to remove. The worker adds nothing.
			staging := fixture.staging(t)
			expired, cancel := context.WithCancel(t.Context())
			cancel()
			if err := fixture.application.shutdown(expired); err != nil {
				t.Fatalf("shutdown: %v", err)
			}
			reopened, err := operations.OpenInstallation(t.Context(), fixture.dataDir)
			if err != nil {
				t.Fatalf("open the installation again: %v", err)
			}
			t.Cleanup(func() {
				if closeErr := reopened.Close(); closeErr != nil {
					t.Errorf("close the installation: %v", closeErr)
				}
			})
			close(points.release)
			points.waitRunEnd(t)
			if got := fixture.record(t); got != record {
				t.Fatalf("the worker replaced the state record:\n%s\nwant\n%s", got, record)
			}
			if got := fixture.staging(t); !slices.Equal(got, staging) {
				t.Fatalf("staging = %v, was %v when the shutdown started", got, staging)
			}
			if point == scheduledbackup.PointInsideSnapshot && len(staging) != 0 {
				t.Fatalf("staging before the snapshot = %v", staging)
			}
			entries, err := os.ReadDir(fixture.dataDir)
			if err != nil {
				t.Fatalf("list data directory: %v", err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".beamers-scheduled-backup.json-") {
					t.Fatalf("the worker left %s", entry.Name())
				}
			}
		})
	}
}

// TestShutdownStopsASchedulerThatNeverStarted proves that each shutdown
// path stops a configured scheduler that did not start: a start that
// failed before Start, Local Recovery Mode, and a pending upgrade.
func TestShutdownStopsASchedulerThatNeverStarted(t *testing.T) {
	t.Parallel()
	t.Run("a start that failed before Start", func(t *testing.T) {
		t.Parallel()
		fixture := newRestoreRefusalFixture(t, func(config *applicationConfig) {
			config.ScheduledBackup = privateBackupTarget(t, config.DataDir, config.AttachmentsDir)
		})
		expired, cancel := context.WithCancel(t.Context())
		cancel()
		if err := fixture.application.shutdown(expired); err != nil {
			t.Fatalf("shutdown: %v", err)
		}
		if err := fixture.application.shutdown(expired); err != nil {
			t.Fatalf("second shutdown: %v", err)
		}
	})
	t.Run("a pending upgrade", func(t *testing.T) {
		t.Parallel()
		dataDir := filepath.Join(t.TempDir(), "installation")
		if err := os.Mkdir(dataDir, 0o700); err != nil {
			t.Fatalf("create data directory: %v", err)
		}
		application := newTestUpgradeApplication(t, applicationConfig{Config: Config{
			DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments"),
			Logger: slog.New(slog.DiscardHandler),
		}, ScheduledBackup: privateBackupTarget(t, dataDir, "")})
		if application.scheduledBackup == nil {
			t.Fatal("the upgrade application has no scheduler")
		}
		if err := application.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		if err := application.Close(); err != nil {
			t.Fatalf("second close: %v", err)
		}
	})
	t.Run("Local Recovery Mode", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dataDir := filepath.Join(root, "installation")
		backupDir := filepath.Join(root, "backups")
		if err := os.Mkdir(backupDir, 0o700); err != nil {
			t.Fatalf("create Backup directory: %v", err)
		}
		address := reserveTCPAddress(t)
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			result <- Run(ctx, Config{
				DataDir: dataDir, ListenAddress: address,
				BuildVersion: "test", ShutdownTimeout: 5 * time.Second,
				Logger:         slog.New(slog.DiscardHandler),
				TracerProvider: tracenoop.NewTracerProvider(),
				MeterProvider:  noop.NewMeterProvider(),
				Propagator:     propagation.TraceContext{},
				Backup: scheduledbackup.Settings{
					Dir: backupDir, Interval: time.Minute, KeepLast: 8, KeepDays: 7,
				},
			})
		}()
		waitForLiveness(t, address, result)
		cancel()
		if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("stop server: %v", err)
		}
	})
}

// privateBackupTarget validates a new private Backup directory for an
// installation at dataDir.
func privateBackupTarget(t *testing.T, dataDir, attachmentsDir string) *scheduledbackup.Target {
	t.Helper()
	backupDir := filepath.Join(t.TempDir(), "backups")
	if err := os.Mkdir(backupDir, 0o700); err != nil {
		t.Fatalf("create Backup directory: %v", err)
	}
	target, err := scheduledbackup.Validate(scheduledbackup.ValidateInput{
		Settings: scheduledbackup.Settings{Dir: backupDir, Interval: time.Minute, KeepLast: 8, KeepDays: 7},
		DataDir:  dataDir, AttachmentsDir: attachmentsDir, UID: os.Geteuid(),
	})
	if err != nil {
		t.Fatalf("validate scheduled Backup: %v", err)
	}
	return &target
}

// waitForLiveness waits until the server at address answers its liveness
// probe, or fails when the server stops.
func waitForLiveness(t *testing.T, address string, result <-chan error) {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(testWait)
	for {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/livez", http.NoBody)
		if err != nil {
			t.Fatalf("create request: %v", err)
		}
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			return
		}
		select {
		case runErr := <-result:
			t.Fatalf("server stopped: %v", runErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server did not answer: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
