package competition

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// fourByteText returns count copies of a letter that UTF-8 encodes in four
// bytes. A limit that counts bytes refuses it at a quarter of the count.
func fourByteText(count int) string {
	return strings.Repeat("\U00020000", count)
}

// TestEntryTextCountsCharacters proves that Entry content, a Technical
// Failure reason, and a Disqualified resolution at their character limits
// reach storage, and that one character more is refused as invalid input or
// as a missing Crew Reason, not as an internal error.
func TestEntryTextCountsCharacters(t *testing.T) {
	dataDir := t.TempDir()
	storage, producer, eventID := openNotificationTestIn(t, dataDir)
	sessionID := publishNotificationCompetition(t, storage, producer, eventID)
	service, err := New(
		storage,
		func() time.Time { return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC) },
		nil, nil,
	)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}

	entryRefusals := []struct {
		name  string
		input CreateEntryInput
	}{
		{name: "name", input: CreateEntryInput{Name: fourByteText(201)}},
		{name: "public details", input: CreateEntryInput{Name: "Entry", PublicDetails: fourByteText(10001)}},
		{name: "crew notes", input: CreateEntryInput{Name: "Entry", CrewNotes: fourByteText(10001)}},
	}
	for index, refusal := range entryRefusals {
		t.Run("refuse entry "+refusal.name, func(t *testing.T) {
			input := refusal.input
			input.EventID, input.SessionID = eventID, sessionID
			input.CommandID = "refuse-long-entry-" + string(rune('a'+index))
			if _, createErr := service.CreateEntry(t.Context(), producer, input); !errors.Is(createErr, ErrInvalidInput) {
				t.Fatalf("Entry with %s one character over the limit: error = %v, want %v",
					refusal.name, createErr, ErrInvalidInput)
			}
		})
	}
	entry, err := service.CreateEntry(t.Context(), producer, CreateEntryInput{
		EventID: eventID, SessionID: sessionID, CommandID: "create-entry-at-character-limits",
		Name: fourByteText(200), PublicDetails: fourByteText(10000), CrewNotes: fourByteText(10000),
	})
	if err != nil {
		t.Fatalf("create Entry at every character limit: %v", err)
	}
	if utf8.RuneCountInString(entry.Name) != 200 ||
		utf8.RuneCountInString(entry.PublicDetails) != 10000 ||
		utf8.RuneCountInString(entry.CrewNotes) != 10000 {
		t.Errorf("created Entry content has %d, %d, and %d characters, want 200, 10000, and 10000",
			utf8.RuneCountInString(entry.Name), utf8.RuneCountInString(entry.PublicDetails),
			utf8.RuneCountInString(entry.CrewNotes))
	}

	failure := RecordTechnicalFailureInput{
		EventID: eventID, SessionID: sessionID, EntryID: entry.ID,
		CommandID: "refuse-long-technical-failure", ExpectedRevision: entry.Revision,
		Reason: fourByteText(10001),
	}
	if _, err = service.RecordTechnicalFailure(t.Context(), producer, failure); !errors.Is(err, ErrCrewReasonRequired) {
		t.Fatalf("Technical Failure reason of 10001 characters: error = %v, want %v", err, ErrCrewReasonRequired)
	}
	failure.CommandID, failure.Reason = "record-technical-failure-at-character-limit", fourByteText(10000)
	entry, err = service.RecordTechnicalFailure(t.Context(), producer, failure)
	if err != nil {
		t.Fatalf("record Technical Failure at the character limit: %v", err)
	}

	if err = storetest.RequireCompetitionEntryResolution(
		t.Context(), filepath.Join(dataDir, "beamers.db"), entry.ID,
	); err != nil {
		t.Fatalf("prepare Entry resolution: %v", err)
	}
	resolution := func(commandID string, crewReasonLength, messageLength int) ResolveEntryInput {
		return ResolveEntryInput{
			EventID: eventID, SessionID: sessionID, EntryID: entry.ID,
			CommandID: commandID, ExpectedRevision: entry.Revision,
			ResultDisposition:             "Disqualified",
			CrewReason:                    fourByteText(crewReasonLength),
			PublicDisqualificationMessage: fourByteText(messageLength),
		}
	}
	resolutionRefusals := []struct {
		name  string
		input ResolveEntryInput
	}{
		{name: "crew reason", input: resolution("refuse-long-resolution-reason", 10001, 1)},
		{name: "disqualification message", input: resolution("refuse-long-disqualification-message", 1, 10001)},
	}
	for _, refusal := range resolutionRefusals {
		t.Run("refuse resolution "+refusal.name, func(t *testing.T) {
			if _, resolveErr := service.ResolveEntry(t.Context(), producer, refusal.input); !errors.Is(resolveErr, ErrCrewReasonRequired) {
				t.Fatalf("resolution with %s one character over the limit: error = %v, want %v",
					refusal.name, resolveErr, ErrCrewReasonRequired)
			}
		})
	}
	resolved, err := service.ResolveEntry(
		t.Context(), producer, resolution("resolve-entry-at-character-limits", 10000, 10000),
	)
	if err != nil {
		t.Fatalf("resolve Entry at every character limit: %v", err)
	}
	if utf8.RuneCountInString(resolved.TechnicalFailureReason) != 10000 ||
		utf8.RuneCountInString(resolved.ResolutionCrewReason) != 10000 ||
		utf8.RuneCountInString(resolved.PublicDisqualificationMessage) != 10000 {
		t.Errorf("resolved Entry text has %d, %d, and %d characters, want 10000 each",
			utf8.RuneCountInString(resolved.TechnicalFailureReason),
			utf8.RuneCountInString(resolved.ResolutionCrewReason),
			utf8.RuneCountInString(resolved.PublicDisqualificationMessage))
	}
}
