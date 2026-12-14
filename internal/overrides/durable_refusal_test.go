package overrides

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/store"
)

// TestRecoveryRecordsTheClearOfAnAlertThatLostToARefusal previews an
// Emergency Alert while storage is degraded. Storage recovers, and the
// durable path refuses the alert on its nondurable fingerprint. Storage
// fails again, and the retry of the same command is accepted in memory,
// then cleared, and a later alert is accepted. Recovery replays the
// refusal, so the alert never persists. The clear records a refusal, and
// the later alert persists.
func TestRecoveryRecordsTheClearOfAnAlertThatLostToARefusal(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	service := newOverrideService(t, fixture)
	lost, clearInput, later, _ := queueAlertThatLosesToARefusal(t, fixture, service)
	requireRecoveryRecordsTheClear(t, fixture, service, lost, clearInput, "override_not_found", later)
}

// queueAlertThatLosesToARefusal queues the schedule of
// TestRecoveryRecordsTheClearOfAnAlertThatLostToARefusal. It returns the
// alert that loses, the input of its clear, the later alert, and the
// command ID of the activation that loses.
func queueAlertThatLosesToARefusal(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	service *Service,
) (lost Override, clearInput ClearInput, later Override, activationCommandID string) {
	t.Helper()
	startedAt := fixture.Clock.Now()
	input := previewDegradedAlert(t, fixture, service, startedAt)
	if recovered, err := service.Recover(t.Context()); err != nil || recovered || service.Degraded() {
		t.Fatalf("recover a preview-only degradation = %t, %v, degraded %t", recovered, err, service.Degraded())
	}
	if _, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input); !errors.Is(err, ErrRevision) {
		t.Fatalf("durable activation with a nondurable fingerprint = %v, want %v", err, ErrRevision)
	}
	service.markDegraded(nil)
	fixture.Clock.Set(startedAt.Add(time.Second))
	lost, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("degraded retry of the refused activation: %v", err)
	}
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	clearInput = clearDegradedAlert(t, fixture, service, lost)
	later = acceptDegradedAlert(t, fixture, service, startedAt.Add(2*time.Second))
	return lost, clearInput, later, input.CommandID
}

// TestRecoveryRecordsTheClearOfAnAlertThatLostToAConflict accepts a
// degraded Emergency Alert whose command ID a durable command already
// used. Recovery records the conflict, so the alert never persists. Its
// clear records a refusal, and a later alert persists.
func TestRecoveryRecordsTheClearOfAnAlertThatLostToAConflict(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	usedCommandID := fixture.CommandID("used")
	if _, err := service.ActivateUrgentNotice(t.Context(), fixture.Actor, PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Banner", Presentation: string(store.DisplayOverrideOverlay), DurationSeconds: 60,
		CommandID: usedCommandID,
	}); err != nil {
		t.Fatalf("activate the Urgent Notice: %v", err)
	}
	input := previewDegradedAlert(t, fixture, service, startedAt)
	input.CommandID = usedCommandID
	fixture.Clock.Set(startedAt.Add(time.Second))
	lost, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("degraded activation with a used command ID: %v", err)
	}
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	clearInput := clearDegradedAlert(t, fixture, service, lost)
	later := acceptDegradedAlert(t, fixture, service, startedAt.Add(2*time.Second))
	requireRecoveryRecordsTheClear(t, fixture, service, lost, clearInput, "override_not_found", later)
	if conflicts := fixture.Count(t, `SELECT COUNT(*) FROM audit_entries
		WHERE action = 'ActivateEmergencyAlert' AND result = 'Rejected' AND reason = 'command_id_conflict'`,
	); conflicts != 1 {
		t.Fatalf("Audit Entries of the activation conflict = %d, want 1", conflicts)
	}
}

// TestRecoveryRecordsTheClearOfAnAlertThatLostToASwappedConflict holds a
// durable refusal for a command ID. While storage is degraded, another
// payload with that ID is accepted, and then the durable payload is
// retried and conflicts in memory. Recovery records the conflict for the
// accepted alert and replays the refusal for the retry, so the alert
// never persists. Its clear records a refusal, and a later alert persists.
func TestRecoveryRecordsTheClearOfAnAlertThatLostToASwappedConflict(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	commandID := fixture.CommandID("swapped")
	durableInput := PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Evacuate", Confirmed: true, ConfirmationMethod: "Keyboard",
		PreviewFingerprint: "stale", CommandID: commandID,
	}
	if _, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, durableInput); !errors.Is(err, ErrRevision) {
		t.Fatalf("durable activation with a stale fingerprint = %v, want %v", err, ErrRevision)
	}
	input := previewDegradedAlert(t, fixture, service, startedAt)
	input.CommandID = commandID
	fixture.Clock.Set(startedAt.Add(time.Second))
	lost, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("degraded activation with the used command ID: %v", err)
	}
	if _, err = service.ActivateEmergencyAlert(
		t.Context(), fixture.Actor, durableInput,
	); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("degraded retry of the durable payload = %v, want %v", err, ErrCommandConflict)
	}
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	clearInput := clearDegradedAlert(t, fixture, service, lost)
	later := acceptDegradedAlert(t, fixture, service, startedAt.Add(2*time.Second))
	requireRecoveryRecordsTheClear(t, fixture, service, lost, clearInput, "override_not_found", later)
	if receipts := fixture.Count(t,
		`SELECT COUNT(*) FROM command_receipts WHERE command_id = ?`, commandID,
	); receipts != 1 {
		t.Fatalf("Command Receipts of the swapped command ID = %d, want the original 1", receipts)
	}
}

// TestRecoveryRecordsAClearFromAStaleCache clears a durable Emergency
// Alert while a Display cache still holds it active. Storage then fails,
// and a clear of the cached alert is accepted in memory, and a later
// alert is accepted. Recovery records the revision refusal of the clear,
// and the later alert persists. The refusal is not override_not_found, so
// the clear gets a notice.
func TestRecoveryRecordsAClearFromAStaleCache(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	input := PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Evacuate", Confirmed: true, ConfirmationMethod: "Keyboard",
		CommandID: fixture.CommandID("durable-emergency"),
	}
	preview, err := service.PreviewEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("preview the durable Emergency Alert: %v", err)
	}
	input.PreviewFingerprint = preview.ConfirmationFingerprint
	durable, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("activate the durable Emergency Alert: %v", err)
	}
	if _, err = service.ProjectDisplaySnapshot("program-display", store.DisplaySnapshotState{
		Display: store.Display{ID: 1, Name: "Program"}, ActiveEventID: fixture.EventID,
		LocationID: fixture.LocationID(t, "Hall 0"), ViewKey: "competition-output",
		EmergencyAlert: &durable,
	}, nil, startedAt); err != nil {
		t.Fatalf("cache the Program Display: %v", err)
	}
	if _, err = service.Clear(t.Context(), fixture.Actor, ClearInput{
		EventID: fixture.EventID, OverrideID: durable.ID, ExpectedRevision: durable.Revision,
		Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: fixture.CommandID("durable-clear"),
	}); err != nil {
		t.Fatalf("clear the durable Emergency Alert: %v", err)
	}
	service.markDegraded(nil)
	fixture.Clock.Set(startedAt.Add(time.Second))
	clearInput := clearDegradedAlert(t, fixture, service, durable)
	later := acceptDegradedAlert(t, fixture, service, startedAt.Add(time.Second))
	requireRecoveryRecordsTheClear(t, fixture, service, durable, clearInput, "override_revision_conflict", later)
}

// requireRecoveryRecordsTheClear recovers the queue. It requires that the
// queue drains and the service leaves degraded operation, that the clear
// records the refusal code with an Audit Entry, that lost has no active
// row, and that later persists active. A clear refused with
// override_not_found whose alert this recovery did not store gets no
// notice and only a log line. A clear refused with another code gets one
// ClearNotRecorded notice.
func requireRecoveryRecordsTheClear(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	service *Service,
	lost Override,
	clearInput ClearInput,
	code string,
	later Override,
) {
	t.Helper()
	if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, err)
	}
	service.degradedMu.Lock()
	remaining := len(service.degradedPending)
	service.degradedMu.Unlock()
	if remaining != 0 || service.Degraded() {
		t.Fatalf("queued commands after recovery = %d, degraded %t; want 0, false", remaining, service.Degraded())
	}
	if receipts := fixture.Count(t, `SELECT COUNT(*) FROM command_receipts
		WHERE command_id = ? AND json_extract(outcome_json, '$.rejected.code') = ?`,
		clearInput.CommandID, code,
	); receipts != 1 {
		t.Fatalf("Command Receipts of the clear with %s = %d, want 1", code, receipts)
	}
	if audits := fixture.Count(t, `SELECT COUNT(*) FROM audit_entries
		WHERE action = 'ClearDisplayOverride' AND target_id = ? AND result = 'Rejected' AND reason = ?`,
		lost.ID, code,
	); audits != 1 {
		t.Fatalf("Audit Entries of the clear with %s = %d, want 1", code, audits)
	}
	if active := fixture.Count(t,
		`SELECT COUNT(*) FROM display_overrides WHERE id = ? AND cleared_at IS NULL`, lost.ID,
	); active != 0 {
		t.Fatalf("active rows of the lost alert %d = %d, want 0", lost.ID, active)
	}
	if active := fixture.Count(t,
		`SELECT COUNT(*) FROM display_overrides WHERE id = ? AND cleared_at IS NULL`, later.ID,
	); active != 1 {
		t.Fatalf("active rows of the later alert %d = %d, want 1", later.ID, active)
	}
	notices := service.RecoveryNotices(t.Context(), fixture.Actor, fixture.EventID)
	if code == "override_not_found" {
		if len(notices) != 0 {
			t.Fatalf("recovery notices = %+v, want none", notices)
		}
		return
	}
	if len(notices) != 1 || notices[0].Kind != ClearNotRecorded || notices[0].Override.ID != lost.ID {
		t.Fatalf("recovery notices = %+v, want one ClearNotRecorded for %d", notices, lost.ID)
	}
}

// TestDegradedResultDrainsWhenRecorded classifies the result of the
// persist of a queued command of each kind. A committed Command Receipt
// that records a refusal or a conflict drains the entry, also for an
// entry that memory accepted. A refusal that Execute joined with a
// failure to record it or to commit keeps the entry queued.
func TestDegradedResultDrainsWhenRecorded(t *testing.T) {
	for name, result := range map[string]error{
		"success":                nil,
		"recorded refusal":       &command.RecordedError{Err: ErrNotFound},
		"replayed refusal":       &command.RecordedError{Err: ErrRevision, Replayed: true},
		"recorded conflict":      &command.RecordedError{Err: ErrCommandConflict, Replayed: true},
		"recorded invalid input": &command.RecordedError{Err: ErrInvalidInput},
	} {
		if !degradedDrained(result) {
			t.Errorf("%s kept the entry queued, want it drained", name)
		}
	}
	for name, result := range map[string]error{
		"record failure": errors.Join(ErrNotFound, errors.New("record Command Receipt")),
		"commit failure": errors.Join(ErrInvalidInput, errors.New("commit")),
		"store failure":  errors.New("persist degraded Emergency activation"),
	} {
		if degradedDrained(result) {
			t.Errorf("%s drained the entry, want it queued", name)
		}
	}
}

// TestDegradedAndDurableFingerprintsDiffer guards the premise that one
// Emergency Alert payload cannot succeed on both paths. The payload hash
// includes the preview fingerprint, and each path accepts only its own
// fingerprint. For the same preview, the two fingerprints must differ.
func TestDegradedAndDurableFingerprintsDiffer(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	service := newOverrideService(t, fixture)
	input := previewDegradedAlert(t, fixture, service, fixture.Clock.Now())
	service.degradedMu.Lock()
	degraded, err := service.degradedEmergencyPreviewLocked(fixture.Actor, input)
	service.degradedMu.Unlock()
	if err != nil {
		t.Fatalf("preview the degraded Emergency Alert: %v", err)
	}
	if len(degraded.Displays) == 0 {
		t.Fatal("the degraded preview resolves no Display")
	}
	durable, err := store.DisplayOverridePreviewFingerprint(degraded.Preview)
	if err != nil {
		t.Fatalf("fingerprint the preview on the durable path: %v", err)
	}
	if durable == degraded.ConfirmationFingerprint {
		t.Fatalf("degraded and durable fingerprints of one preview are both %q", durable)
	}
}

// TestRecoveryRecordsAMalformedTargetType refuses two degraded activations
// whose target types are empty or too long for a Command Receipt, and then
// accepts a valid alert. Recovery records each refusal with the
// "unresolved" receipt target, and the valid alert persists.
func TestRecoveryRecordsAMalformedTargetType(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	var refused []string
	for _, targetType := range []TargetType{"", TargetType(strings.Repeat("x", 101))} {
		input := previewDegradedAlert(t, fixture, service, startedAt)
		input.Target = Target{Type: targetType}
		input.CommandID = fixture.CommandID("malformed-target")
		if _, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("degraded activation with target type %q = %v, want %v", targetType, err, ErrInvalidInput)
		}
		refused = append(refused, input.CommandID)
	}
	later := acceptDegradedAlert(t, fixture, service, startedAt)
	if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, err)
	}
	service.degradedMu.Lock()
	remaining := len(service.degradedPending)
	service.degradedMu.Unlock()
	if remaining != 0 || service.Degraded() {
		t.Fatalf("queued commands after recovery = %d, degraded %t; want 0, false", remaining, service.Degraded())
	}
	for _, commandID := range refused {
		if receipts := fixture.Count(t, `SELECT COUNT(*) FROM command_receipts
			WHERE command_id = ? AND target_type = 'unresolved'
			AND json_extract(outcome_json, '$.rejected.code') = 'override_invalid_input'`, commandID,
		); receipts != 1 {
			t.Fatalf("Command Receipts of the malformed activation %s = %d, want 1", commandID, receipts)
		}
	}
	if active := fixture.Count(t,
		`SELECT COUNT(*) FROM display_overrides WHERE id = ? AND cleared_at IS NULL`, later.ID,
	); active != 1 {
		t.Fatalf("active rows of the later alert %d = %d, want 1", later.ID, active)
	}
}
