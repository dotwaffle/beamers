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
	window      [2]time.Time
	snapshots   []time.Time
	sanitized   []time.Time
	writes      []time.Time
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
			// A Sanitized run reaches the write after the sanitizer ran.
			if point == scheduledbackup.PointWrite {
				load.observe(&load.sanitized)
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

// write is the destination write of the soak. It records the write, then
// slows it or fails it.
func (load *capacityBackupLoad) write(content []byte) (int, error) {
	load.observe(&load.writes)
	if load.destination == "failing" {
		return 0, errors.New("the Backup directory failed")
	}
	time.Sleep(time.Millisecond)
	return len(content), nil
}

func (load *capacityBackupLoad) start(application *application) {
	if load == nil {
		return
	}
	load.mu.Lock()
	load.window[0] = time.Now()
	load.mu.Unlock()
	application.startScheduledBackup()
}

// verify checks that a snapshot, a sanitize and a destination write
// happened inside the measured window.
func (load *capacityBackupLoad) verify(t *testing.T) {
	t.Helper()
	if load == nil {
		return
	}
	load.mu.Lock()
	defer load.mu.Unlock()
	load.window[1] = time.Now()
	for name, events := range map[string][]time.Time{
		"snapshot": load.snapshots, "sanitize": load.sanitized, "destination write": load.writes,
	} {
		inside := 0
		for _, at := range events {
			if !at.Before(load.window[0]) && !at.After(load.window[1]) {
				inside++
			}
		}
		if inside == 0 {
			t.Errorf("no scheduled Backup %s inside the measured window", name)
		}
		t.Logf("scheduled Backup %s events inside the measured window: %d", name, inside)
	}
}
