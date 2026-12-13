package competition

import (
	"testing"
	"time"
)

// TestCompetitionInheritsTheEventDefaultDisposition proves that a
// Competition with no disposition of its own reports the Event default as
// its effective default, and that a new Entry gets that disposition.
func TestCompetitionInheritsTheEventDefaultDisposition(t *testing.T) {
	storage, producer, eventID := openNotificationTest(t)
	sessionID := publishNotificationCompetition(t, storage, producer, eventID)
	service, err := New(
		storage,
		func() time.Time { return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC) },
		nil, nil,
	)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}
	state, err := service.Get(t.Context(), producer, eventID, sessionID)
	if err != nil {
		t.Fatalf("read the Competition: %v", err)
	}
	if state.EffectiveDefaultDisposition != DispositionIncluded {
		t.Errorf("effective default disposition = %q, want %q", state.EffectiveDefaultDisposition, DispositionIncluded)
	}
	entry, err := service.CreateEntry(t.Context(), producer, CreateEntryInput{
		EventID: eventID, SessionID: sessionID, CommandID: "create-inheriting-entry", Name: "Aurora",
	})
	if err != nil {
		t.Fatalf("create Competition Entry: %v", err)
	}
	if entry.Disposition != DispositionIncluded {
		t.Errorf("new Entry disposition = %q, want %q", entry.Disposition, DispositionIncluded)
	}
}
