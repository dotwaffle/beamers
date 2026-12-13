package operations

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/hostsocket"
)

// TestOfflineHostCommandRefusesAnUnfinishedCutover proves that the offline
// path makes no change of authority while a Restore or an upgrade can still
// replace or roll back the database.
func TestOfflineHostCommandRefusesAnUnfinishedCutover(t *testing.T) {
	t.Parallel()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	ran := 0
	run := func() error {
		return RunHostCommandOffline(t.Context(), dataDir, func(
			ctx context.Context, _ hostsocket.Commands, hostUser string,
		) error {
			ran++
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				t.Error("the offline host command has no deadline")
			}
			if hostUser == "" {
				t.Error("the offline host command names no user")
			}
			return nil
		})
	}
	if err := run(); err != nil || ran != 1 {
		t.Fatalf("offline host command = %v, ran %d times, want one run", err, ran)
	}

	absolute, err := filepath.Abs(dataDir)
	if err != nil {
		t.Fatalf("resolve data directory: %v", err)
	}
	for _, journal := range []string{backup.RestoreJournalPath(absolute), upgradeJournalPath(absolute)} {
		if err = os.WriteFile(journal, []byte("{}"), 0o600); err != nil {
			t.Fatalf("write journal: %v", err)
		}
		if err = run(); !errors.Is(err, ErrUnfinishedCutover) {
			t.Fatalf("offline host command with %s error = %v, want %v", filepath.Base(journal), err, ErrUnfinishedCutover)
		}
		if err = os.Remove(journal); err != nil {
			t.Fatalf("remove journal: %v", err)
		}
	}
	if ran != 1 {
		t.Fatalf("the command ran %d times, want only the first run", ran)
	}
}
