package scheduledbackup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// countingPoints counts the runs that reach the destination and can hold
// each of them until the test releases it.
type countingPoints struct {
	mu      sync.Mutex
	runs    int
	reached chan int
	hold    chan struct{}
}

func newCountingPoints() *countingPoints {
	return &countingPoints{reached: make(chan int, 16), hold: make(chan struct{})}
}

func (points *countingPoints) hook(ctx context.Context, point string) error {
	if point != PointDestinationOpen {
		return nil
	}
	points.mu.Lock()
	points.runs++
	run := points.runs
	points.mu.Unlock()
	points.reached <- run
	select {
	case <-points.hold:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	return errors.New("stop the run here")
}

func (points *countingPoints) count() int {
	points.mu.Lock()
	defer points.mu.Unlock()
	return points.runs
}

func waitForRun(t *testing.T, points *countingPoints) int {
	t.Helper()
	select {
	case run := <-points.reached:
		return run
	case <-time.After(10 * time.Second):
		t.Fatal("no run started")
		return 0
	}
}

// TestSchedulerSkipsDeadlinesWhileARunIsActive proves B3: each deadline
// that finds a run active counts one skipped run, the first deadline is one
// interval after the start, and the next run starts at the first deadline
// after the active run ended, with no catch-up run.
func TestSchedulerSkipsDeadlinesWhileARunIsActive(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	points := newCountingPoints()
	fixture.hooks.Point = points.hook
	scheduler := fixture.scheduler(t)
	scheduler.Start()
	// The start cleanup is the first worker. It is held.
	if run := waitForRun(t, points); run != 1 {
		t.Fatalf("first worker = %d", run)
	}
	if deadline := waitForTimer(t, fixture.clock); !deadline.Equal(testStart.Add(time.Minute)) {
		t.Fatalf("first deadline = %s, want one interval after the start", deadline)
	}
	for skipped := uint64(1); skipped <= 2; skipped++ {
		fixture.clock.advance(time.Minute)
		waitForTimer(t, fixture.clock)
		if status := scheduler.Status(); status.Skipped != skipped || status.RunningSince == nil {
			t.Fatalf("after deadline %d: skipped %d, running %v", skipped, status.Skipped, status.RunningSince)
		}
	}
	close(points.hold)
	// The held worker ends. No run starts before the next deadline.
	waitForWorkerEnd(t, scheduler)
	if count := points.count(); count != 1 {
		t.Fatalf("runs before the next deadline = %d, want no catch-up", count)
	}
	fixture.clock.advance(time.Minute)
	if run := waitForRun(t, points); run != 2 {
		t.Fatalf("run at the next deadline = %d", run)
	}
	waitForTimer(t, fixture.clock)
	if status := scheduler.Status(); status.Skipped != 2 {
		t.Fatalf("skipped = %d, want 2", status.Skipped)
	}
}

func waitForWorkerEnd(t *testing.T, scheduler *Scheduler) {
	t.Helper()
	scheduler.mu.Lock()
	worker := scheduler.worker
	scheduler.mu.Unlock()
	if worker == nil {
		return
	}
	select {
	case <-worker:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker did not end")
	}
}

// TestSchedulerReportsOverdueAfterTwoIntervals proves the overdue rule
// when no Backup was confirmed.
func TestSchedulerReportsOverdueAfterTwoIntervals(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.gate.close()
	scheduler := fixture.scheduler(t)
	scheduler.Start()
	waitForTimer(t, fixture.clock)
	waitForWorkerEnd(t, scheduler)
	if scheduler.Status().Overdue {
		t.Fatal("overdue at the start")
	}
	for range 2 {
		fixture.clock.advance(time.Minute)
		waitForTimer(t, fixture.clock)
		waitForWorkerEnd(t, scheduler)
	}
	if scheduler.Status().Overdue {
		t.Fatal("overdue at exactly two intervals")
	}
	fixture.clock.advance(time.Second)
	status := scheduler.Status()
	if !status.Overdue || status.NotRun != 2 || status.LastAttempt == nil ||
		status.LastAttempt.ReasonClass != ClassUnavailable {
		t.Fatalf("status = %+v", status)
	}
}

// TestSchedulerStopsOnADamagedOwnerFile proves B8: the scheduler stops and
// says why.
func TestSchedulerStopsOnADamagedOwnerFile(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	if err := os.WriteFile(filepath.Join(fixture.target.DataDir, ownerFileName), []byte("x\n"), 0o600); err != nil {
		t.Fatalf("write owner: %v", err)
	}
	scheduler := fixture.scheduler(t)
	scheduler.Start()
	waitForTimer(t, fixture.clock)
	waitForWorkerEnd(t, scheduler)
	fixture.clock.advance(time.Minute)
	waitForTimer(t, fixture.clock)
	status := scheduler.Status()
	if status.Stopped == "" || status.LastAttempt != nil {
		t.Fatalf("status with a damaged owner = %+v", status)
	}
}

// TestRunRefusesWhileBrowserStagingIsRegistered proves B4 step 0: a run
// does not start while a browser handler stages.
func TestRunRefusesWhileBrowserStagingIsRegistered(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	scheduler := fixture.scheduler(t)
	release := fixture.exclusion.Register()
	attempt := fixture.runNow(t, scheduler)
	release()
	if attempt.Result != ResultNotRun || attempt.ReasonClass != ClassBrowserStaging {
		t.Fatalf("attempt during browser staging = %+v", attempt)
	}
	if entered := fixture.gate.enteredCount(); entered != 0 {
		t.Fatalf("a refused run entered %d sections", entered)
	}
}

// TestBrowserStagingStopsARunningBackup proves B4 step 0: registering
// cancels a running run, which removes its partial file and its staging.
func TestBrowserStagingStopsARunningBackup(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	pause := newPauser(PointWrite, true)
	fixture.hooks.Point = pause.hook
	scheduler := fixture.scheduler(t)
	result := make(chan Attempt, 1)
	go func() { result <- fixture.runNow(t, scheduler) }()
	pause.waitReached(t)
	release := fixture.exclusion.Register()
	defer release()
	attempt := <-result
	if attempt.Result != ResultFailed || attempt.ReasonClass != ClassBrowserStaging {
		t.Fatalf("attempt stopped by browser staging = %+v", attempt)
	}
	if names := fixture.archives(t); len(names) != 0 {
		t.Fatalf("Backup directory = %v", names)
	}
	if entries := fixture.stagingEntries(t); len(entries) != 0 {
		t.Fatalf("staging after the stop = %v", entries)
	}
}

// TestARevokedRunWritesNothingInTheDataDirectory proves B2: a run that is
// paused before a gated section while the gate closes and opens again is
// refused at that section and at its cleanup. It writes no staging and no
// record.
func TestARevokedRunWritesNothingInTheDataDirectory(t *testing.T) {
	t.Parallel()
	for _, point := range []string{PointSnapshotSection, PointFinishSection} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			fixture := newFixture(t)
			// The pause ignores cancellation, as a call that the kernel
			// does not return from.
			pause := newPauser(point, false)
			fixture.hooks.Point = pause.hook
			scheduler := fixture.scheduler(t)
			result := make(chan Attempt, 1)
			go func() { result <- fixture.runNow(t, scheduler) }()
			pause.waitReached(t)
			recordPath := filepath.Join(fixture.target.DataDir, recordFileName)
			before, err := os.ReadFile(recordPath)
			if err != nil {
				t.Fatalf("read record: %v", err)
			}
			enteredBefore := fixture.gate.enteredCount()
			fixture.gate.close()
			fixture.gate.open()
			close(pause.release)
			attempt := <-result
			if attempt.Result != ResultFailed || attempt.ReasonClass != ClassUnavailable {
				t.Fatalf("attempt after the revocation = %+v", attempt)
			}
			if entered := fixture.gate.enteredCount(); entered != enteredBefore {
				t.Fatalf("a revoked run entered %d sections", entered-enteredBefore)
			}
			after, err := os.ReadFile(recordPath)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("the record changed after the revocation: %v", err)
			}
			if point == PointSnapshotSection {
				if entries := fixture.stagingEntries(t); len(entries) != 0 {
					t.Fatalf("staging = %v", entries)
				}
			}
		})
	}
}

// TestARevokedRunLeavesItsStagingForTheNextRun proves that the cleanup of a
// revoked run does not touch the data directory: the next run removes the
// staging.
func TestARevokedRunLeavesItsStagingForTheNextRun(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	pause := newPauser(PointWrite, false)
	fixture.hooks.Point = pause.hook
	scheduler := fixture.scheduler(t)
	result := make(chan Attempt, 1)
	go func() { result <- fixture.runNow(t, scheduler) }()
	pause.waitReached(t)
	fixture.gate.close()
	fixture.gate.open()
	close(pause.release)
	// The revocation canceled the run during destination I/O.
	if attempt := <-result; attempt.ReasonClass != ClassCanceled {
		t.Fatalf("attempt after the revocation = %+v", attempt)
	}
	if entries := fixture.stagingEntries(t); len(entries) != 1 {
		t.Fatalf("staging after a revoked cleanup = %v, want the staging left", entries)
	}
	for _, name := range fixture.archives(t) {
		if isPartialName(name, "abababababababababababababababab") {
			t.Fatalf("partial file left: %s", name)
		}
	}
	fixture.clock.advance(time.Minute)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("next attempt = %+v", attempt)
	}
	if entries := fixture.stagingEntries(t); len(entries) != 0 {
		t.Fatalf("staging after the next run = %v", entries)
	}
}

// TestWaitLeavesABlockedRunBehind proves B10: Wait returns when its context
// ends while the run is blocked, and later calls return at once.
func TestWaitLeavesABlockedRunBehind(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	pause := newPauser(PointDestinationOpen, false)
	fixture.hooks.Point = pause.hook
	scheduler := fixture.scheduler(t)
	scheduler.Start()
	pause.waitReached(t)
	scheduler.Stop()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := scheduler.Wait(ctx); !errors.Is(err, errRunLeftBehind) {
		t.Fatalf("wait with an ended budget = %v", err)
	}
	if err := scheduler.Wait(t.Context()); !errors.Is(err, errRunLeftBehind) {
		t.Fatalf("second wait = %v, want an immediate return", err)
	}
	if !scheduler.Status().EarlierRunBlocked {
		t.Fatal("a canceled blocked run is not reported")
	}
	close(pause.release)
	select {
	case <-scheduler.joined:
	case <-time.After(10 * time.Second):
		t.Fatal("the scheduler did not end after the run returned")
	}
}
