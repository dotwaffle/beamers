package overrides

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestRecoveryLogsEachSupersededOutcome recovers a queue in which a
// durable refusal wins over an accepted activation, and its clear then
// records a refusal. Recovery logs one line for each of the two commands,
// with the outcome of memory and of the durable record. The later alert
// persists as memory accepted it, and gets no line.
func TestRecoveryLogsEachSupersededOutcome(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	var logged bytes.Buffer
	service, err := New(t.Context(), fixture.Storage, fixture.Clock.Now, nil,
		WithTelemetry(slog.New(slog.NewJSONHandler(&logged, nil)), nil))
	if err != nil {
		t.Fatalf("create Override service: %v", err)
	}
	lost, clearInput, later, activationCommandID := queueAlertThatLosesToARefusal(t, fixture, service)
	if recovered, recoverErr := service.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, recoverErr)
	}
	type line struct {
		Level          string `json:"level"`
		Component      string `json:"component"`
		CommandID      string `json:"command_id"`
		Action         string `json:"action"`
		MemoryOutcome  string `json:"memory_outcome"`
		DurableOutcome string `json:"durable_outcome"`
		OverrideID     int    `json:"override_id"`
	}
	var lines []line
	for text := range strings.Lines(logged.String()) {
		var decoded line
		if decodeErr := json.Unmarshal([]byte(text), &decoded); decodeErr != nil {
			t.Fatalf("decode log line %q: %v", text, decodeErr)
		}
		lines = append(lines, decoded)
	}
	want := []line{
		{
			Level: "WARN", Component: "overrides", CommandID: activationCommandID, Action: "ActivateEmergencyAlert",
			MemoryOutcome: "accepted", DurableOutcome: "override_revision_conflict", OverrideID: lost.ID,
		},
		{
			Level: "WARN", Component: "overrides", CommandID: clearInput.CommandID,
			Action:        "ClearDisplayOverride",
			MemoryOutcome: "accepted", DurableOutcome: "override_not_found", OverrideID: lost.ID,
		},
	}
	if len(lines) != len(want) {
		t.Fatalf("log lines = %+v, want %d lines", lines, len(want))
	}
	for index := range want {
		if lines[index] != want[index] {
			t.Errorf("log line %d = %+v, want %+v", index, lines[index], want[index])
		}
	}
	for _, decoded := range lines {
		if decoded.OverrideID == later.ID {
			t.Errorf("the later alert %d got a log line", later.ID)
		}
	}
	if strings.Contains(logged.String(), lost.Text) {
		t.Errorf("log = %s, want no alert text", logged.String())
	}
}

// TestRecoveryLogsAReplayedSuccessWithAnotherID accepts degraded Emergency
// Alert command K as N in one outage, and recovery records N. In a second
// outage, memory has no receipt of K, so a retry of K with the same
// preview inputs is accepted again as M. Recovery replays the receipt of
// N. The log names M and N, and a notice names M and N. The notice is
// not given for another Event, to an actor without Emergency Alert
// authority, or to an actor whose scope does not hold the target. M is not
// remapped to N, so a later clear of M finds no alert and N stays active.
func TestRecoveryLogsAReplayedSuccessWithAnotherID(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	var logged bytes.Buffer
	service, err := New(t.Context(), fixture.Storage, fixture.Clock.Now, nil,
		WithTelemetry(slog.New(slog.NewJSONHandler(&logged, nil)), nil))
	if err != nil {
		t.Fatalf("create Override service: %v", err)
	}
	startedAt := fixture.Clock.Now()
	input := previewDegradedAlert(t, fixture, service, startedAt)
	fixture.Clock.Set(startedAt.Add(time.Second))
	recorded, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("activate degraded Emergency Alert in the first outage: %v", err)
	}
	if recovered, recoverErr := service.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("first recover = %t, %v", recovered, recoverErr)
	}
	if logged.Len() != 0 {
		t.Fatalf("log after the first recovery = %s, want none", logged.String())
	}

	service.markDegraded(nil)
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	retried, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("retry the activation in the second outage: %v", err)
	}
	if retried.ID == recorded.ID {
		t.Fatalf("second outage ID = %d, want an ID other than %d", retried.ID, recorded.ID)
	}
	if recovered, recoverErr := service.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("second recover = %t, %v", recovered, recoverErr)
	}

	type line struct {
		CommandID         string `json:"command_id"`
		MemoryOutcome     string `json:"memory_outcome"`
		DurableOutcome    string `json:"durable_outcome"`
		OverrideID        int    `json:"override_id"`
		DurableOverrideID int    `json:"durable_override_id"`
	}
	var lines []line
	for text := range strings.Lines(logged.String()) {
		var decoded line
		if decodeErr := json.Unmarshal([]byte(text), &decoded); decodeErr != nil {
			t.Fatalf("decode log line %q: %v", text, decodeErr)
		}
		lines = append(lines, decoded)
	}
	want := line{
		CommandID: input.CommandID, MemoryOutcome: "accepted", DurableOutcome: "accepted",
		OverrideID: retried.ID, DurableOverrideID: recorded.ID,
	}
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("log lines = %+v, want one %+v", lines, want)
	}
	notices := service.RecoveryNotices(t.Context(), fixture.Actor, fixture.EventID)
	if len(notices) != 1 || notices[0].Kind != AlertRecordedAsAnother ||
		notices[0].Override.ID != retried.ID || notices[0].RecordedID != recorded.ID ||
		notices[0].Override.Text != recorded.Text {
		t.Fatalf("recovery notices = %+v, want one AlertRecordedAsAnother for %d as %d",
			notices, retried.ID, recorded.ID)
	}
	otherProducer := fixture.Actor
	otherProducer.EventRoles = map[int]viewer.Role{fixture.EventID + 1: viewer.Producer}
	if notices = service.RecoveryNotices(t.Context(), otherProducer, fixture.EventID+1); len(notices) != 0 {
		t.Fatalf("recovery notices of another Event = %+v, want none", notices)
	}
	unauthorized := auth.Account{ID: fixture.Actor.ID, Name: fixture.Actor.Name}
	if notices = service.RecoveryNotices(t.Context(), unauthorized, fixture.EventID); len(notices) != 0 {
		t.Fatalf("recovery notices without Emergency Alert authority = %+v, want none", notices)
	}
	if notices = service.RecoveryNotices(
		t.Context(), emergencyOperator(fixture, "other-group"), fixture.EventID,
	); len(notices) != 0 {
		t.Fatalf("recovery notices outside the target scope = %+v, want none", notices)
	}

	if _, err = service.Clear(t.Context(), fixture.Actor, ClearInput{
		EventID: fixture.EventID, OverrideID: retried.ID, ExpectedRevision: retried.Revision,
		Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: fixture.CommandID("clear-retried"),
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("clear of the alert that storage did not record = %v, want %v", err, ErrNotFound)
	}
	if active := fixture.Count(t,
		`SELECT COUNT(*) FROM display_overrides WHERE id = ? AND cleared_at IS NULL`, recorded.ID,
	); active != 1 {
		t.Fatalf("active rows of the recorded alert %d = %d, want 1", recorded.ID, active)
	}
}

// TestRecoveryNamesTheRecordedIDOfAnAlertClearedInMemory runs the schedule
// of TestRecoveryLogsAReplayedSuccessWithAnotherID, but memory also clears
// M before the second recovery. Recovery replays the success of N for the
// activation and records override_not_found for the clear of M. Each
// command logs a warning. The notice names M and N, and storage holds no
// row for M, so N stays active.
func TestRecoveryNamesTheRecordedIDOfAnAlertClearedInMemory(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	var logged bytes.Buffer
	service, err := New(t.Context(), fixture.Storage, fixture.Clock.Now, nil,
		WithTelemetry(slog.New(slog.NewJSONHandler(&logged, nil)), nil))
	if err != nil {
		t.Fatalf("create Override service: %v", err)
	}
	startedAt := fixture.Clock.Now()
	input := previewDegradedAlert(t, fixture, service, startedAt)
	fixture.Clock.Set(startedAt.Add(time.Second))
	recorded, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("activate degraded Emergency Alert in the first outage: %v", err)
	}
	if recovered, recoverErr := service.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("first recover = %t, %v", recovered, recoverErr)
	}

	service.markDegraded(nil)
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	retried, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("retry the activation in the second outage: %v", err)
	}
	fixture.Clock.Set(startedAt.Add(3 * time.Second))
	clearInput := clearDegradedAlert(t, fixture, service, retried)
	if recovered, recoverErr := service.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("second recover = %t, %v", recovered, recoverErr)
	}

	type line struct {
		CommandID         string `json:"command_id"`
		Action            string `json:"action"`
		MemoryOutcome     string `json:"memory_outcome"`
		DurableOutcome    string `json:"durable_outcome"`
		OverrideID        int    `json:"override_id"`
		DurableOverrideID int    `json:"durable_override_id"`
	}
	var lines []line
	for text := range strings.Lines(logged.String()) {
		var decoded line
		if decodeErr := json.Unmarshal([]byte(text), &decoded); decodeErr != nil {
			t.Fatalf("decode log line %q: %v", text, decodeErr)
		}
		lines = append(lines, decoded)
	}
	want := []line{
		{
			CommandID: input.CommandID, Action: "ActivateEmergencyAlert",
			MemoryOutcome: "accepted", DurableOutcome: "accepted",
			OverrideID: retried.ID, DurableOverrideID: recorded.ID,
		},
		{
			CommandID: clearInput.CommandID, Action: "ClearDisplayOverride",
			MemoryOutcome: "accepted", DurableOutcome: "override_not_found", OverrideID: retried.ID,
		},
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("log lines = %+v, want %+v", lines, want)
	}
	if receipts := fixture.Count(t, `SELECT COUNT(*) FROM command_receipts
		WHERE command_id = ? AND json_extract(outcome_json, '$.rejected.code') = 'override_not_found'`,
		clearInput.CommandID,
	); receipts != 1 {
		t.Fatalf("override_not_found Command Receipts of the clear of %d = %d, want 1", retried.ID, receipts)
	}
	notices := service.RecoveryNotices(t.Context(), fixture.Actor, fixture.EventID)
	if len(notices) != 1 || notices[0].Kind != AlertRecordedAsAnother ||
		notices[0].Override.ID != retried.ID || notices[0].RecordedID != recorded.ID {
		t.Fatalf("recovery notices = %+v, want one AlertRecordedAsAnother for %d as %d",
			notices, retried.ID, recorded.ID)
	}
	if rows := fixture.Count(t, `SELECT COUNT(*) FROM display_overrides WHERE id = ?`, retried.ID); rows != 0 {
		t.Fatalf("rows of %d = %d, want 0", retried.ID, rows)
	}
	if active := fixture.Count(t,
		`SELECT COUNT(*) FROM display_overrides WHERE id = ? AND cleared_at IS NULL`, recorded.ID,
	); active != 1 {
		t.Fatalf("active rows of the recorded alert %d = %d, want 1", recorded.ID, active)
	}
}
