package operations

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/store"
)

// reconcilerLog records the reconciler runs and the close of storage in
// order.
type reconcilerLog struct {
	mu     sync.Mutex
	events []string
	runs   int
}

func (log *reconcilerLog) add(event string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.events = append(log.events, event)
}

func (log *reconcilerLog) list() []string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return append([]string(nil), log.events...)
}

// replaceReconciler makes each run call run with its number. It records the
// close of storage too.
func replaceReconciler(
	t *testing.T,
	run func(ctx context.Context, number int) error,
) *reconcilerLog {
	t.Helper()
	log := &reconcilerLog{}
	previousRun, previousClose := runTimedReveals, closeStorage
	t.Cleanup(func() { runTimedReveals, closeStorage = previousRun, previousClose })
	runTimedReveals = func(_ *programcontrol.Service, ctx context.Context, _ programcontrol.TimedRevealConfig) error {
		log.mu.Lock()
		log.runs++
		number := log.runs
		log.mu.Unlock()
		log.add(fmt.Sprintf("enter %d", number))
		err := run(ctx, number)
		log.add(fmt.Sprintf("exit %d", number))
		return err
	}
	closeStorage = func(storage *store.SQLite) error {
		log.add("close storage")
		return storage.Close()
	}
	return log
}

func openTestInstallation(t *testing.T) *Installation {
	t.Helper()
	dataDir := t.TempDir()
	if err := Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	installation, err := OpenInstallation(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	return installation
}

func requireEvents(t *testing.T, log *reconcilerLog, want ...string) {
	t.Helper()
	got := log.list()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestOpenStartsNoReconciler(t *testing.T) {
	log := replaceReconciler(t, func(ctx context.Context, _ int) error {
		<-ctx.Done()
		return nil
	})
	installation := openTestInstallation(t)
	installation.timedReveals.mu.Lock()
	started := installation.timedReveals.done != nil
	installation.timedReveals.mu.Unlock()
	if err := installation.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
	if started {
		t.Fatal("the open started a reconciler")
	}
	requireEvents(t, log, "close storage")
}

// TestCloseJoinsTheReconcilerBeforeStorage blocks the run in a store call
// that does not see its context. Close must wait for it before it closes
// storage.
func TestCloseJoinsTheReconcilerBeforeStorage(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	log := replaceReconciler(t, func(ctx context.Context, _ int) error {
		close(entered)
		<-release
		return ctx.Err()
	})
	installation := openTestInstallation(t)
	installation.StartTimedReveals(programcontrol.TimedRevealConfig{})
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- installation.Close() }()
	// Close waits for the run, so storage stays open until the run exits.
	select {
	case err := <-closed:
		t.Fatalf("Close returned while the run was in a store call: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-closed; err != nil {
		t.Fatalf("close installation: %v", err)
	}
	requireEvents(t, log, "enter 1", "exit 1", "close storage")
}

func TestStartIsANoOpAfterCloseAndInRecovery(t *testing.T) {
	log := replaceReconciler(t, func(ctx context.Context, _ int) error {
		<-ctx.Done()
		return nil
	})
	t.Run("after Close", func(t *testing.T) {
		installation := openTestInstallation(t)
		if err := installation.Close(); err != nil {
			t.Fatalf("close installation: %v", err)
		}
		installation.StartTimedReveals(programcontrol.TimedRevealConfig{})
		installation.timedReveals.mu.Lock()
		started := installation.timedReveals.done != nil
		installation.timedReveals.mu.Unlock()
		if started {
			installation.StopTimedReveals()
			t.Fatal("Start after Close started a run")
		}
	})
	t.Run("recovery", func(t *testing.T) {
		recovery := &Installation{}
		recovery.StartTimedReveals(programcontrol.TimedRevealConfig{})
		if recovery.timedReveals.done != nil {
			t.Fatal("Start in recovery mode started a run")
		}
	})
	requireEvents(t, log, "close storage")
}

// TestReconcilerRestartChain stops and starts the reconciler twice while
// the first run is in a store call that does not see its context. Each run
// starts only after the earlier run exits, and storage closes last.
func TestReconcilerRestartChain(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan int, 4)
	log := replaceReconciler(t, func(ctx context.Context, number int) error {
		entered <- number
		if number == 1 {
			<-release
			return ctx.Err()
		}
		<-ctx.Done()
		return nil
	})
	installation := openTestInstallation(t)
	installation.StartTimedReveals(programcontrol.TimedRevealConfig{})
	if number := <-entered; number != 1 {
		t.Fatalf("first run = %d", number)
	}
	installation.StopTimedReveals()
	installation.StartTimedReveals(programcontrol.TimedRevealConfig{})
	installation.StopTimedReveals()
	installation.StartTimedReveals(programcontrol.TimedRevealConfig{})
	// No later run may start while the first run is in its store call.
	select {
	case number := <-entered:
		t.Fatalf("run %d started before the first run exited", number)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if number := <-entered; number != 2 {
		t.Fatalf("the run after the first = %d, want 2", number)
	}
	if err := installation.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
	requireEvents(t, log, "enter 1", "exit 1", "enter 2", "exit 2", "close storage")
}

// TestStartAfterAnUnexpectedExitRunsAgain makes the first run end with an
// error that no stop caused. A later start must start a new run.
func TestStartAfterAnUnexpectedExitRunsAgain(t *testing.T) {
	entered := make(chan int, 2)
	log := replaceReconciler(t, func(ctx context.Context, number int) error {
		entered <- number
		if number == 1 {
			return errors.New("instrument refused")
		}
		<-ctx.Done()
		return nil
	})
	installation := openTestInstallation(t)
	installation.StartTimedReveals(programcontrol.TimedRevealConfig{})
	if number := <-entered; number != 1 {
		t.Fatalf("first run = %d", number)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		installation.StartTimedReveals(programcontrol.TimedRevealConfig{})
		select {
		case number := <-entered:
			if number != 2 {
				t.Fatalf("the run after the exit = %d, want 2", number)
			}
		case <-time.After(10 * time.Millisecond):
			if time.Now().Before(deadline) {
				continue
			}
			t.Fatal("no run started after the first run ended")
		}
		break
	}
	if err := installation.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
	requireEvents(t, log, "enter 1", "exit 1", "enter 2", "exit 2", "close storage")
}
