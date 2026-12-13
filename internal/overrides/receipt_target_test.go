package overrides

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// TestRefusedKeysKeepReceiptTargetsInBounds proves that a key with
// trailing spaces, or a key over the key limit, gets a refusal and not an
// internal error. The receipt target of a command comes from the
// normalized key, and no refused key can make it longer than the limit.
func TestRefusedKeysKeepReceiptTargetsInBounds(t *testing.T) {
	now := time.Date(2099, time.August, 20, 0, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	hostContext := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(hostContext, dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(hostContext, dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close storage: %v", closeErr)
		}
	})
	bootstrapHash := strings.Repeat("b", 64)
	if err = storage.IssueBootstrap(hostContext, bootstrapHash, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	created, err := storage.BootstrapAdministrator(hostContext, store.BootstrapAdministratorParams{
		BootstrapHash: bootstrapHash, Name: "Administrator", NormalizedName: "administrator",
		PasswordHash: "test-password-hash", SessionHash: strings.Repeat("s", 64),
		Now: now, SessionExpiry: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	administrator := auth.Account{ID: created.ID, Name: created.Name, Administrator: true}
	eventService, err := events.New(storage, func() time.Time { return now }, nil, nil)
	if err != nil {
		t.Fatalf("create Event service: %v", err)
	}
	event, err := eventService.Create(t.Context(), administrator, events.CreateInput{
		Name: "BeamConf 2099", PlannedStartDate: "2099-08-21", PlannedEndDate: "2099-08-23",
		Timezone: "Europe/Berlin", EventLocale: "de-DE", EventDayBoundary: "06:00",
		CommandID: "create-override-event",
	})
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	service, err := New(t.Context(), storage, func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Override service: %v", err)
	}
	padded := strings.Repeat("a", 100) + strings.Repeat(" ", 94)
	long := strings.Repeat("a", 1000)
	commands := map[string]func(id string) error{
		"preset key with trailing spaces": func(id string) error {
			_, sendErr := service.SendStageMessage(t.Context(), administrator, SendStageMessageInput{
				EventID: event.ID, PresetKey: padded, UntilCleared: true, CommandID: id,
			})
			return sendErr
		},
		"preset key over the key limit": func(id string) error {
			_, sendErr := service.SendStageMessage(t.Context(), administrator, SendStageMessageInput{
				EventID: event.ID, PresetKey: long, UntilCleared: true, CommandID: id,
			})
			return sendErr
		},
		"Stage Message group key over the key limit": func(id string) error {
			_, sendErr := service.SendStageMessage(t.Context(), administrator, SendStageMessageInput{
				EventID: event.ID, TargetGroupKey: long, Text: "Hello", UntilCleared: true, CommandID: id,
			})
			return sendErr
		},
		"technical difficulties group key over the key limit": func(id string) error {
			_, activateErr := service.ActivateTechnicalDifficulties(t.Context(), administrator, TechnicalDifficultiesInput{
				EventID: event.ID, TargetGroupKey: long, UntilCleared: true, CommandID: id,
			})
			return activateErr
		},
		"urgent notice group key over the key limit": func(id string) error {
			_, activateErr := service.ActivateUrgentNotice(t.Context(), administrator, PriorityInput{
				EventID: event.ID, Target: Target{Type: store.DisplayOverrideTargetDisplayGroup, Key: long},
				Text: "Hello", UntilCleared: true, CommandID: id,
			})
			return activateErr
		},
	}
	commandNumber := 0
	for name, run := range commands {
		commandNumber++
		err = run("refused-key-" + strconv.Itoa(commandNumber))
		if !knownOverrideError(err) || strings.Contains(err.Error(), "Command Receipt") {
			t.Errorf("%s: error = %v, want a refusal", name, err)
		}
	}
}

// TestReceiptTargetUsesNormalizedKey proves that a receipt target takes the
// trimmed key, as the store does, and that a key over the limit is cut.
func TestReceiptTargetUsesNormalizedKey(t *testing.T) {
	if got := displayTargetID(Target{Key: "  venue \t"}); got != "venue" {
		t.Errorf("target of a key with spaces = %q, want %q", got, "venue")
	}
	padded := strings.Repeat("a", 100) + strings.Repeat(" ", 94)
	if got := receiptKey(padded); got != strings.Repeat("a", 100) {
		t.Errorf("receipt key of a padded key has %d characters, want 100", len(got))
	}
	if got := len([]rune(receiptKey(strings.Repeat("\U00020000", 300)))); got != 100 {
		t.Errorf("receipt key of a long key has %d characters, want 100", got)
	}
}
