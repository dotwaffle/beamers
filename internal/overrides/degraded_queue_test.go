package overrides

import (
	"errors"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/prizegivingtest"
)

// TestReplayedRejectionDrainsItsQueueEntry records a durable rejection of
// a clear for an Override ID that does not exist yet. A degraded
// activation then gets that ID, and the same clear succeeds in memory.
// Recovery replays the recorded rejection for the clear. The entry is
// done, and the command after it persists.
func TestReplayedRejectionDrainsItsQueueEntry(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	clearInput := ClearInput{
		EventID: fixture.EventID, OverrideID: service.nextDegradedID + 1, ExpectedRevision: 1,
		Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: fixture.CommandID("early-clear"),
	}
	if _, err := service.Clear(t.Context(), fixture.Actor, clearInput); !errors.Is(err, ErrNotFound) {
		t.Fatalf("durable clear of a missing Override = %v, want %v", err, ErrNotFound)
	}
	activated := acceptDegradedAlert(t, fixture, service, startedAt)
	if activated.ID != clearInput.OverrideID {
		t.Fatalf("degraded activation ID = %d, want %d", activated.ID, clearInput.OverrideID)
	}
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	if _, err := service.Clear(t.Context(), fixture.Actor, clearInput); err != nil {
		t.Fatalf("degraded clear: %v", err)
	}
	fixture.Clock.Set(startedAt.Add(3 * time.Second))
	later := acceptDegradedAlert(t, fixture, service, startedAt.Add(2*time.Second))
	if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, err)
	}
	service.degradedMu.Lock()
	remaining := len(service.degradedPending)
	service.degradedMu.Unlock()
	if remaining != 0 {
		t.Fatalf("queued commands after recovery = %d, want 0", remaining)
	}
	for _, id := range []int{activated.ID, later.ID} {
		if active := fixture.Count(t,
			`SELECT COUNT(*) FROM display_overrides WHERE id = ? AND cleared_at IS NULL`, id,
		); active != 1 {
			t.Fatalf("active persisted degraded Emergency Alert %d = %d, want 1", id, active)
		}
	}
	if receipts := fixture.Count(t,
		`SELECT COUNT(*) FROM command_receipts WHERE command_id = ?`, clearInput.CommandID,
	); receipts != 1 {
		t.Fatalf("Command Receipts of the clear = %d, want the original 1", receipts)
	}
}
