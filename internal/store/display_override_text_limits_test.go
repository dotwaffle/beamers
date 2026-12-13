package store

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestDisplayOverrideTextCountsCharacters proves that each kind of Display
// Override and a Stage Message Preset keep text of 2,000 four-byte
// characters, and that one character more is refused as invalid input, not
// as an internal error.
func TestDisplayOverrideTextCountsCharacters(t *testing.T) {
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client}
	internalContext := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(internalContext)
	location := client.Location.Create().SetEventID(event.ID).SaveX(internalContext)
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	display := client.Display.Create().SetName("Stage").SetEnrolledAt(now).SaveX(internalContext)
	client.DisplayAssignment.Create().
		SetDisplayID(display.ID).
		SetEventID(event.ID).
		SetLocationID(location.ID).
		SetViewKey("stage-timer").
		SetDisplayGroupKeys([]string{"venue"}).
		SaveX(internalContext)
	producerContext := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: 1, EventRoles: map[int]viewer.Role{event.ID: viewer.Producer},
	})
	text := func(count int) string { return strings.Repeat("\U00020000", count) }
	configurationRevision := 0
	kinds := []struct {
		name     string
		activate func(*CommandTx, string) (string, error)
	}{
		{
			name: "Stage Message Preset",
			activate: func(transaction *CommandTx, value string) (string, error) {
				configuration, err := transaction.ConfigureStageMessages(producerContext, ConfigureStageMessagesParams{
					EventID: event.ID, ExpectedRevision: configurationRevision, DefaultDurationSeconds: 10,
					Presets: []StageMessagePreset{{Key: "wrap", Text: value, TargetGroupKey: "venue"}},
				})
				if err != nil || len(configuration.Presets) != 1 {
					return "", err
				}
				configurationRevision = configuration.Revision
				return configuration.Presets[0].Text, nil
			},
		},
		{
			name: "Stage Message",
			activate: func(transaction *CommandTx, value string) (string, error) {
				created, err := transaction.ActivateStageMessage(producerContext, ActivateStageMessageParams{
					EventID: event.ID, Text: value, TargetGroupKey: "venue", UntilCleared: true, Now: now,
				})
				return created.Text, err
			},
		},
		{
			name: "Technical Difficulties",
			activate: func(transaction *CommandTx, value string) (string, error) {
				created, err := transaction.ActivateTechnicalDifficulties(producerContext, ActivateTechnicalDifficultiesParams{
					EventID: event.ID, TargetGroupKey: "venue", Text: value, UntilCleared: true, Now: now,
				})
				return created.Text, err
			},
		},
		{
			name: "Urgent Notice",
			activate: func(transaction *CommandTx, value string) (string, error) {
				created, err := transaction.ActivatePriorityOverride(producerContext, ActivatePriorityOverrideParams{
					EventID: event.ID, Target: DisplayOverrideTarget{Type: DisplayOverrideTargetEvent},
					Kind: DisplayOverrideUrgentNotice, Presentation: DisplayOverrideOverlay,
					Text: value, UntilCleared: true, Now: now,
				})
				return created.Text, err
			},
		},
	}
	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			refused := beginCommand(t, installationStore, producerContext)
			_, err := kind.activate(refused, text(MaxDisplayOverrideTextCharacters+1))
			if rollbackErr := refused.Rollback(); rollbackErr != nil {
				t.Fatalf("roll back refused %s: %v", kind.name, rollbackErr)
			}
			if !errors.Is(err, ErrDisplayOverrideInput) {
				t.Fatalf("%s text one character over the limit: error = %v, want %v",
					kind.name, err, ErrDisplayOverrideInput)
			}
			accepted := beginCommand(t, installationStore, producerContext)
			stored, err := kind.activate(accepted, text(MaxDisplayOverrideTextCharacters))
			if err != nil {
				_ = accepted.Rollback()
				t.Fatalf("%s text at the character limit: %v", kind.name, err)
			}
			if err = accepted.Commit(); err != nil {
				t.Fatalf("commit %s at the character limit: %v", kind.name, err)
			}
			if count := utf8.RuneCountInString(stored); count != MaxDisplayOverrideTextCharacters {
				t.Errorf("stored %s text has %d characters, want %d", kind.name, count, MaxDisplayOverrideTextCharacters)
			}
		})
	}
}
