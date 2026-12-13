package competition

import (
	"testing"
	"time"
)

// TestCompetitionCarriesTheEventEntryDefaults pins the defaults that a
// published Competition reads: the Event's Entry default disposition is
// its effective default and the disposition of a new Entry, and its Entry
// Order is an unlocked Deterministic shuffle at revision 0, seeded by the
// Session ID. No page shows the effective default disposition or the lock.
func TestCompetitionCarriesTheEventEntryDefaults(t *testing.T) {
	storage, producer, eventID := openNotificationTest(t)
	sessionID := publishNotificationCompetition(t, storage, producer, eventID)
	service, err := New(
		storage,
		func() time.Time { return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC) },
		nil,
		nil,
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
	if order := state.EntryOrder; order.Policy != EntryOrderDeterministicShuffle ||
		order.Seed != int64(sessionID) || order.Revision != 0 || order.Locked {
		t.Errorf("default Entry Order = %+v, want an unlocked Deterministic shuffle seeded %d at revision 0",
			order, sessionID)
	}
	created, err := service.CreateEntry(t.Context(), producer, CreateEntryInput{
		EventID: eventID, SessionID: sessionID, CommandID: "create-default-entry", Name: "Aurora",
	})
	if err != nil {
		t.Fatalf("create Competition Entry: %v", err)
	}
	if created.Disposition != DispositionIncluded {
		t.Errorf("new Entry disposition = %q, want the Event default %q", created.Disposition, DispositionIncluded)
	}
}
