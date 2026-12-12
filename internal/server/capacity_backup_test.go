package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/scheduledbackup"
	"github.com/dotwaffle/beamers/internal/store"
)

// capacityBackupInterval is the interval of the scheduled runs of the
// capacity soak. It is below the minimum of the serve flag, so that runs
// repeat during the measured window.
const capacityBackupInterval = 5 * time.Second

// capacityBackupLoad runs real scheduled Backups during the capacity soak
// (B5(b) of ADR 0063). BEAMERS_CAPACITY_BACKUP selects it: "slow" slows
// each destination write, "failing" fails the destination after the first
// bytes. The Backup directory is on the device of the data directory.
type capacityBackupLoad struct {
	destination string
	mu          sync.Mutex
	application *application
	window      [2]time.Time
	snapshots   []time.Time
	sanitized   []time.Time
	writes      []time.Time
	// published are runs that published a verified archive, and failed
	// are runs that failed on the destination failure of this load.
	published []time.Time
	failed    []time.Time
	// writeFailed is set by a failed write and cleared when the run ends.
	writeFailed bool
}

func newCapacityBackupLoad(t *testing.T, destination string) *capacityBackupLoad {
	t.Helper()
	switch destination {
	case "":
		return nil
	case "slow", "failing":
		return &capacityBackupLoad{destination: destination}
	default:
		t.Fatalf("BEAMERS_CAPACITY_BACKUP must be slow or failing, not %q", destination)
		return nil
	}
}

func (load *capacityBackupLoad) configure(t *testing.T, config *applicationConfig) {
	t.Helper()
	if load == nil {
		return
	}
	backupDir := filepath.Join(filepath.Dir(config.DataDir), "scheduled-backups")
	if err := os.Mkdir(backupDir, 0o700); err != nil {
		t.Fatalf("create Backup directory: %v", err)
	}
	target, err := scheduledbackup.Validate(scheduledbackup.ValidateInput{
		Settings: scheduledbackup.Settings{
			Dir: backupDir, Interval: time.Minute, Sanitized: true, KeepLast: 2,
		},
		DataDir: config.DataDir, AttachmentsDir: config.AttachmentsDir, UID: os.Geteuid(),
	})
	if err != nil {
		t.Fatalf("validate scheduled Backup: %v", err)
	}
	target.Interval = capacityBackupInterval
	config.ScheduledBackup = &target
	config.ScheduledBackupHooks = scheduledbackup.Hooks{
		SnapshotOpened: func(context.Context, *store.SnapshotSource) error {
			load.observe(&load.snapshots)
			return nil
		},
		Point: func(_ context.Context, point string) error {
			switch point {
			case scheduledbackup.PointWrite:
				// A Sanitized run reaches the write after the sanitizer ran.
				load.observe(&load.sanitized)
			case scheduledbackup.PointRunEnd:
				load.observeAttempt()
			}
			return nil
		},
		OpenDestination: func(path string) (scheduledbackup.Destination, error) {
			destination, err := scheduledbackup.OpenDestination(path)
			if err != nil {
				return nil, err
			}
			return blockingDestination{Destination: destination, write: load.write}, nil
		},
	}
}

func (load *capacityBackupLoad) observe(events *[]time.Time) {
	load.mu.Lock()
	defer load.mu.Unlock()
	*events = append(*events, time.Now())
}

// errCapacityDestination is the destination failure of the failing mode.
var errCapacityDestination = errors.New("the capacity Backup directory failed")

// write is the destination write of the soak. It records the write, then
// fails it, or delays it and writes it to the file.
func (load *capacityBackupLoad) write(file scheduledbackup.File, content []byte) (int, error) {
	load.observe(&load.writes)
	if load.destination == "failing" {
		load.mu.Lock()
		load.writeFailed = true
		load.mu.Unlock()
		return 0, errCapacityDestination
	}
	time.Sleep(time.Millisecond)
	return file.Write(content)
}

// observeAttempt records the result of the run that just ended.
func (load *capacityBackupLoad) observeAttempt() {
	load.mu.Lock()
	application, writeFailed := load.application, load.writeFailed
	load.writeFailed = false
	load.mu.Unlock()
	if application == nil {
		return
	}
	attempt := application.scheduledBackup.Status().LastAttempt
	switch {
	case attempt == nil:
	case attempt.Result == scheduledbackup.ResultSucceeded:
		load.observe(&load.published)
	case attempt.ReasonClass == scheduledbackup.ClassDestination && writeFailed:
		load.observe(&load.failed)
	}
}

func (load *capacityBackupLoad) start(application *application) {
	if load == nil {
		return
	}
	load.mu.Lock()
	load.window[0] = time.Now()
	load.application = application
	load.mu.Unlock()
	application.startScheduledBackup()
}

// verify checks that a snapshot, a sanitize and a destination write
// happened inside the measured window. In the slow mode a run published a
// verified archive in it. In the failing mode a run failed on the
// destination failure in it, and none published.
func (load *capacityBackupLoad) verify(t *testing.T) {
	t.Helper()
	if load == nil {
		return
	}
	load.mu.Lock()
	defer load.mu.Unlock()
	load.window[1] = time.Now()
	required := map[string][]time.Time{
		"snapshot": load.snapshots, "sanitize": load.sanitized, "destination write": load.writes,
	}
	forbidden := load.failed
	if load.destination == "failing" {
		required["destination failure"] = load.failed
		forbidden = load.published
	} else {
		required["verified publication"] = load.published
	}
	for name, events := range required {
		inside := load.inside(events)
		if inside == 0 {
			t.Errorf("no scheduled Backup %s inside the measured window", name)
		}
		t.Logf("scheduled Backup %s events inside the measured window: %d", name, inside)
	}
	if outside := load.inside(forbidden); outside != 0 {
		t.Errorf("%d scheduled Backup runs had the result of the other mode", outside)
	}
}

func (load *capacityBackupLoad) inside(events []time.Time) int {
	inside := 0
	for _, at := range events {
		if !at.Before(load.window[0]) && !at.After(load.window[1]) {
			inside++
		}
	}
	return inside
}

// TestCapacityBackupLoadPublishesOrFails proves the Backup load of the
// capacity soak on a short run: the slow mode writes and publishes a
// verified archive, and the failing mode fails on its destination failure.
func TestCapacityBackupLoadPublishesOrFails(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"slow", "failing"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			load := newCapacityBackupLoad(t, mode)
			clock := newManualClock()
			runEnded := make(chan struct{}, 4)
			fixture := newRestoreRefusalFixture(t, func(config *applicationConfig) {
				load.configure(t, config)
				config.ScheduledBackupClock = clock
				point := config.ScheduledBackupHooks.Point
				config.ScheduledBackupHooks.Point = func(ctx context.Context, name string) error {
					err := point(ctx, name)
					if name == scheduledbackup.PointRunEnd {
						runEnded <- struct{}{}
					}
					return err
				}
			})
			waitRunEnd := func() {
				t.Helper()
				select {
				case <-runEnded:
				case <-time.After(testWait):
					t.Fatal("the scheduled run did not end")
				}
			}
			load.start(fixture.application)
			// The start cleanup, then one scheduled run.
			waitRunEnd()
			clock.fire(t)
			waitRunEnd()
			load.verify(t)
		})
	}
}
