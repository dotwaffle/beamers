package overrides

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/store/storetest"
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

// TestDegradedRejectionIsDrainedOnlyWhenRecorded classifies the result of
// the persist of a queued rejection. Execute joins the rejection with a
// failure to record it or to commit, and that result keeps the entry
// queued. Only a recorded rejection drains it.
func TestDegradedRejectionIsDrainedOnlyWhenRecorded(t *testing.T) {
	code, _ := overrideRejection(ErrInvalidInput)
	pending := degradedCommand{rejection: code}
	rejection := overrideRejectionError(pending.rejection.Code)
	if !errors.Is(rejection, ErrInvalidInput) {
		t.Fatalf("rejection error = %v, want %v", rejection, ErrInvalidInput)
	}
	for name, result := range map[string]error{
		"record failure": errors.Join(rejection, errors.New("record Command Receipt")),
		"commit failure": errors.Join(rejection, errors.New("commit")),
	} {
		if err := degradedRejectionErr(pending, result); err == nil {
			t.Errorf("%s drained the entry, want it queued", name)
		}
	}
	if err := degradedRejectionErr(pending, &command.RecordedError{Err: rejection}); err != nil {
		t.Errorf("recorded rejection = %v, want the entry drained", err)
	}
}

// TestDegradedRejectionRecordFailureRetries queues a rejected degraded
// clear. The record of that rejection fails once, at the Command Receipt
// write or at the commit. Recovery keeps the entry queued, retries it, and
// records it exactly once.
func TestDegradedRejectionRecordFailureRetries(t *testing.T) {
	for _, fault := range []struct {
		name        string
		fail, allow func(context.Context, string) error
	}{
		{"receipt write", storetest.FailCommandEvidence, storetest.AllowCommandEvidence},
		{"commit", storetest.FailCommandCommits, storetest.AllowCommandCommits},
	} {
		t.Run(fault.name, func(t *testing.T) {
			retryFailedRejectionRecord(t, fault.fail, fault.allow)
		})
	}
}

func retryFailedRejectionRecord(t *testing.T, fail, allow func(context.Context, string) error) {
	t.Helper()
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	activated := acceptDegradedAlert(t, fixture, service, startedAt)
	rejected := ClearInput{
		EventID: fixture.EventID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
		CommandID: fixture.CommandID("unconfirmed-clear"),
	}
	if _, err := service.Clear(t.Context(), fixture.Actor, rejected); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unconfirmed degraded clear = %v, want %v", err, ErrInvalidInput)
	}
	databasePath := filepath.Join(fixture.DataDir, "beamers.db")
	failed := false
	degradedPersistHook = func(pending degradedCommand) {
		if pending.rejection.Code != "" && !failed {
			failed = true
			if err := fail(t.Context(), databasePath); err != nil {
				t.Errorf("install the record fault: %v", err)
			}
		}
	}
	t.Cleanup(func() { degradedPersistHook = nil })
	if recovered, err := service.Recover(t.Context()); err == nil {
		t.Fatalf("recover with a failed rejection record = %t, nil; want an error", recovered)
	}
	service.degradedMu.Lock()
	queued := len(service.degradedPending) == 1 && service.degradedPending[0].rejection.Code != ""
	service.degradedMu.Unlock()
	if !queued {
		t.Fatal("the rejection did not stay queued after its record failed")
	}
	if err := allow(t.Context(), databasePath); err != nil {
		t.Fatalf("remove the record fault: %v", err)
	}
	if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, err)
	}
	if receipts := fixture.Count(t,
		`SELECT COUNT(*) FROM command_receipts WHERE command_id = ?`, rejected.CommandID,
	); receipts != 1 {
		t.Fatalf("Command Receipts of the rejection = %d, want 1", receipts)
	}
}
