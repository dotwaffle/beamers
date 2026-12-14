package store

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestDisplayOverrideTextCountsCharacters proves that each kind of Display
// Override and a Stage Message Preset keep text of 2,000 four-byte
// characters, and that one character more is refused as invalid input, not
// as an internal error.
func TestDisplayOverrideTextCountsCharacters(t *testing.T) {
	t.Parallel()
	text := func(count int) string { return strings.Repeat("\U00020000", count) }
	kinds := []struct {
		name     string
		activate func(context.Context, *overrideTextFixture, *CommandTx, string) (string, error)
	}{
		{
			name: "Stage Message Preset",
			activate: func(producerContext context.Context, f *overrideTextFixture, transaction *CommandTx, value string) (string, error) {
				configuration, err := transaction.Displays().ConfigureStageMessages(producerContext, ConfigureStageMessagesParams{
					EventID: f.event.ID, ExpectedRevision: f.configurationRevision, DefaultDurationSeconds: 10,
					Presets: []StageMessagePreset{{Key: "wrap", Text: value, TargetGroupKey: "venue"}},
				})
				if err != nil || len(configuration.Presets) != 1 {
					return "", err
				}
				f.configurationRevision = configuration.Revision
				return configuration.Presets[0].Text, nil
			},
		},
		{
			name: "Stage Message",
			activate: func(producerContext context.Context, f *overrideTextFixture, transaction *CommandTx, value string) (string, error) {
				created, err := transaction.Displays().ActivateStageMessage(producerContext, ActivateStageMessageParams{
					EventID: f.event.ID, Text: value, TargetGroupKey: "venue", UntilCleared: true, Now: overrideTextNow,
				})
				return created.Text, err
			},
		},
		{
			name: "Technical Difficulties",
			activate: func(producerContext context.Context, f *overrideTextFixture, transaction *CommandTx, value string) (string, error) {
				created, err := transaction.Displays().ActivateTechnicalDifficulties(producerContext, ActivateTechnicalDifficultiesParams{
					EventID: f.event.ID, TargetGroupKey: "venue", Text: value, UntilCleared: true, Now: overrideTextNow, WriterAt: overrideTextNow,
				})
				return created.Text, err
			},
		},
		{
			name: "Urgent Notice",
			activate: func(producerContext context.Context, f *overrideTextFixture, transaction *CommandTx, value string) (string, error) {
				created, err := transaction.Displays().ActivatePriorityOverride(producerContext, ActivatePriorityOverrideParams{
					EventID: f.event.ID, Target: DisplayOverrideTarget{Type: DisplayOverrideTargetEvent},
					Kind: DisplayOverrideUrgentNotice, Presentation: DisplayOverrideOverlay,
					Text: value, UntilCleared: true, Now: overrideTextNow, WriterAt: overrideTextNow,
				})
				return created.Text, err
			},
		},
	}
	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			f := newOverrideTextFixture(t)
			producerContext := f.producerContext(t)
			refused := beginCommand(t, f.installationStore, producerContext)
			_, err := kind.activate(producerContext, f, refused, text(MaxDisplayOverrideTextCharacters+1))
			if rollbackErr := refused.Rollback(); rollbackErr != nil {
				t.Fatalf("roll back refused %s: %v", kind.name, rollbackErr)
			}
			if !errors.Is(err, ErrDisplayOverrideInput) {
				t.Fatalf("%s text one character over the limit: error = %v, want %v",
					kind.name, err, ErrDisplayOverrideInput)
			}
			accepted := beginCommand(t, f.installationStore, producerContext)
			stored, err := kind.activate(producerContext, f, accepted, text(MaxDisplayOverrideTextCharacters))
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

var overrideTextNow = time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

// overrideTextFixture is one Event with a Stage display, built for one
// case so that cases share no database.
type overrideTextFixture struct {
	installationStore     *SQLite
	event                 *ent.Event
	configurationRevision int
}

func newOverrideTextFixture(t *testing.T) *overrideTextFixture {
	t.Helper()
	client := openEntTestClient(t)
	internalContext := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(internalContext)
	location := client.Location.Create().SetEventID(event.ID).SaveX(internalContext)
	display := client.Display.Create().SetName("Stage").SetEnrolledAt(overrideTextNow).SaveX(internalContext)
	client.DisplayAssignment.Create().
		SetDisplayID(display.ID).
		SetEventID(event.ID).
		SetLocationID(location.ID).
		SetViewKey("stage-timer").
		SetDisplayGroupKeys([]string{"venue"}).
		SaveX(internalContext)
	return &overrideTextFixture{
		installationStore: &SQLite{client: client},
		event:             event,
	}
}

// producerContext returns the context of a Producer of the Event.
func (f *overrideTextFixture) producerContext(t *testing.T) context.Context {
	t.Helper()
	return viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: 1, EventRoles: map[int]viewer.Role{f.event.ID: viewer.Producer},
	})
}

// TestStageMessagePresetsFitTheirField proves that a Stage Message
// configuration with more presets than the limit, or with presets whose
// encoded form does not fit the Event field, is refused as invalid input,
// not as an internal error.
func TestStageMessagePresetsFitTheirField(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client}
	event := createSchemaTestEvent(t, client)
	producerContext := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: 1, EventRoles: map[int]viewer.Role{event.ID: viewer.Producer},
	})
	revision := 0
	configure := func(presets []StageMessagePreset) error {
		transaction := beginCommand(t, installationStore, producerContext)
		configuration, err := transaction.Displays().ConfigureStageMessages(producerContext, ConfigureStageMessagesParams{
			EventID: event.ID, ExpectedRevision: revision, DefaultDurationSeconds: 10, Presets: presets,
		})
		if err != nil {
			if rollbackErr := transaction.Rollback(); rollbackErr != nil {
				t.Fatalf("roll back refused Stage Message configuration: %v", rollbackErr)
			}
			return err
		}
		if err = transaction.Commit(); err != nil {
			t.Fatalf("commit Stage Message configuration: %v", err)
		}
		revision = configuration.Revision
		return nil
	}
	// The encoder writes each "<" as "\u003c", six bytes for one character.
	presets := func(count int, text string) []StageMessagePreset {
		result := make([]StageMessagePreset, count)
		for index := range result {
			result[index] = StageMessagePreset{
				Key: "preset-" + strconv.Itoa(index), Text: text, TargetGroupKey: "venue",
			}
		}
		return result
	}
	escaped := strings.Repeat("<", MaxDisplayOverrideTextCharacters)
	for _, refusal := range []struct {
		name    string
		presets []StageMessagePreset
	}{
		{name: "too many presets", presets: presets(MaxStageMessagePresets+1, "Wrap up")},
		{name: "encoded presets larger than the field", presets: presets(6, escaped)},
	} {
		if err := configure(refusal.presets); !errors.Is(err, ErrDisplayOverrideInput) {
			t.Errorf("configure %s: error = %v, want %v", refusal.name, err, ErrDisplayOverrideInput)
		}
	}
	for _, accepted := range []struct {
		name    string
		presets []StageMessagePreset
	}{
		{name: "the most presets", presets: presets(MaxStageMessagePresets, "Wrap up")},
		{name: "encoded presets that fit the field", presets: presets(5, escaped)},
	} {
		if err := configure(accepted.presets); err != nil {
			t.Errorf("configure %s: %v", accepted.name, err)
		}
	}
}
