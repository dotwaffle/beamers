package backup

import (
	"path/filepath"
	"testing"

	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// TestBackupAndRestoreKeepTheDegradedEmergencyIDReservation reserves a
// block of degraded Emergency Alert IDs, and makes a Backup in each mode.
// The installation that a Restore makes continues above that block, so a
// process after the Restore does not reuse an ID of the reserved block.
func TestBackupAndRestoreKeepTheDegradedEmergencyIDReservation(t *testing.T) {
	t.Parallel()
	for _, mode := range []Mode{Sanitized, FullFidelity} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
			dataDir := filepath.Join(t.TempDir(), "installation")
			newInstallation(t, dataDir)
			storage, err := store.Open(ctx, dataDir)
			if err != nil {
				t.Fatalf("open installation: %v", err)
			}
			const block = 12_345
			floor, err := storage.ReserveDegradedEmergencyIDs(ctx, block)
			if closeErr := storage.Close(); err != nil || closeErr != nil {
				t.Fatalf("reserve degraded Emergency Alert IDs = %v, close = %v", err, closeErr)
			}

			archivePath := filepath.Join(t.TempDir(), "backup.zip")
			if _, _, err = Create(ctx, CreateInput{
				DataDir: dataDir, OutputPath: archivePath, Mode: mode,
				Configuration: testConfiguration(t, dataDir, ""),
			}); err != nil {
				t.Fatalf("create %s Backup: %v", mode, err)
			}
			restoredDataDir := filepath.Join(t.TempDir(), "restored")
			if _, err = Restore(ctx, RestoreInput{
				InputPath: archivePath, DataDir: restoredDataDir,
				Configuration: testConfiguration(t, restoredDataDir, ""),
			}); err != nil {
				t.Fatalf("Restore %s Backup: %v", mode, err)
			}
			restored, err := store.Open(ctx, restoredDataDir)
			if err != nil {
				t.Fatalf("open restored installation: %v", err)
			}
			restoredFloor, err := restored.ReserveDegradedEmergencyIDs(ctx, 1)
			if closeErr := restored.Close(); err != nil || closeErr != nil {
				t.Fatalf("reserve restored IDs = %v, close = %v", err, closeErr)
			}
			if restoredFloor != floor+block {
				t.Fatalf("restored ID floor = %d, want the end %d of the reserved block",
					restoredFloor, floor+block)
			}
		})
	}
}
