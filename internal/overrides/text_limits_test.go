package overrides

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestDegradedEmergencyPreviewCountsTextCharacters proves that the
// Emergency Alert preview without storage accepts text of 2,000 four-byte
// characters, and refuses one character more as invalid input.
func TestDegradedEmergencyPreviewCountsTextCharacters(t *testing.T) {
	now := time.Date(2026, time.July, 24, 11, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	hostContext := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(hostContext, dataDir); err != nil {
		t.Fatalf("initialize Override storage: %v", err)
	}
	storage, err := store.Open(hostContext, dataDir)
	if err != nil {
		t.Fatalf("open Override storage: %v", err)
	}
	service, err := New(t.Context(), storage, func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Override service: %v", err)
	}
	if _, err = service.ProjectDisplaySnapshot(
		"display-credential-hash",
		store.DisplaySnapshotState{
			Display: store.Display{ID: 7, Name: "Main Hall"}, ActiveEventID: 1,
			LocationID: 2, LocationName: "Main Hall", ViewKey: "event-overview",
		},
		nil,
		now,
	); err != nil {
		t.Fatalf("cache healthy Display Snapshot: %v", err)
	}
	if err = storage.Close(); err != nil {
		t.Fatalf("fail Override storage: %v", err)
	}
	producer := auth.Account{ID: 3, EventRoles: map[int]viewer.Role{1: viewer.Producer}}
	preview := func(count int) (PriorityPreview, error) {
		return service.PreviewEmergencyAlert(t.Context(), producer, PriorityInput{
			EventID: 1, Target: Target{Type: store.DisplayOverrideTargetEvent},
			Text: strings.Repeat("\U00020000", count),
		})
	}
	if _, err = preview(store.MaxDisplayOverrideTextCharacters + 1); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("degraded Emergency preview one character over the limit: error = %v, want %v", err, ErrInvalidInput)
	}
	accepted, err := preview(store.MaxDisplayOverrideTextCharacters)
	if err != nil {
		t.Fatalf("degraded Emergency preview at the character limit: %v", err)
	}
	if !accepted.Nondurable || utf8.RuneCountInString(accepted.Text) != store.MaxDisplayOverrideTextCharacters {
		t.Errorf("degraded Emergency preview is nondurable %t with %d characters, want true and %d",
			accepted.Nondurable, utf8.RuneCountInString(accepted.Text), store.MaxDisplayOverrideTextCharacters)
	}
}
