package overrides

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/prizegivingtest"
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
