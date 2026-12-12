package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/scheduledbackup"
	"github.com/dotwaffle/beamers/internal/store"
)

// testWait bounds each wait of these tests. A pass never waits this long.
const testWait = 10 * time.Second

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

// blockingDestination blocks or fails each write to the partial file.
type blockingDestination struct {
	scheduledbackup.Destination
	write func([]byte) (int, error)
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
	write func([]byte) (int, error)
}

func (file blockingFile) Write(content []byte) (int, error) { return file.write(content) }

// TestWritesCompleteWhileTheBackupDirectoryBlocksOrFails proves B5(a): a
// real write command completes while the destination write of a run is
// blocked, and while it fails.
func TestWritesCompleteWhileTheBackupDirectoryBlocksOrFails(t *testing.T) {
	t.Parallel()
	t.Run("blocked", func(t *testing.T) {
		t.Parallel()
		writing := make(chan struct{})
		unblock := make(chan struct{})
		var once sync.Once
		points := newRunPoints("", false)
		fixture := newScheduledFixture(t, points, func(hooks *scheduledbackup.Hooks) {
			hooks.OpenDestination = func(path string) (scheduledbackup.Destination, error) {
				destination, err := scheduledbackup.OpenDestination(path)
				return blockingDestination{Destination: destination, write: func([]byte) (int, error) {
					once.Do(func() { close(writing) })
					<-unblock
					return 0, errors.New("the Backup directory did not answer")
				}}, err
			}
		})
		fixture.clock.fire(t)
		select {
		case <-writing:
		case <-time.After(testWait):
			t.Fatal("the run did not write")
		}
		if err := recoverAccount(t.Context(), fixture.application, "Ada"); err != nil {
			close(unblock)
			t.Fatalf("write during a blocked destination: %v", err)
		}
		close(unblock)
		points.waitRunEnd(t)
		if attempt := fixture.lastAttempt(t); attempt.ReasonClass != scheduledbackup.ClassDestination {
			t.Fatalf("attempt = %+v", attempt)
		}
	})
	t.Run("failing", func(t *testing.T) {
		t.Parallel()
		points := newRunPoints("", false)
		fixture := newScheduledFixture(t, points, func(hooks *scheduledbackup.Hooks) {
			hooks.OpenDestination = func(path string) (scheduledbackup.Destination, error) {
				destination, err := scheduledbackup.OpenDestination(path)
				return blockingDestination{Destination: destination, write: func([]byte) (int, error) {
					return 0, errors.New("the Backup directory is full")
				}}, err
			}
		})
		fixture.clock.fire(t)
		points.waitRunEnd(t)
		if attempt := fixture.lastAttempt(t); attempt.ReasonClass != scheduledbackup.ClassDestination {
			t.Fatalf("attempt = %+v", attempt)
		}
		if err := recoverAccount(t.Context(), fixture.application, "Ada"); err != nil {
			t.Fatalf("write after a failed destination: %v", err)
		}
	})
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
	storageStarted := false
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
				storageStarted = true
				return nil
			},
		},
		func(result finalizerResult) { found[result.name] = result.status() },
	)
	if !storageStarted || found["backup"] != "timeout" || found["storage"] != "complete" {
		t.Fatalf("storage started %t, statuses %v", storageStarted, found)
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
