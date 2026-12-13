package programcontrol_test

import (
	"errors"
	"testing"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// TestRefusedTakeAnswersEveryDeliveryTheSame covers duplicate delivery
// across a refusal: a Take refused because the Competition is not Live yet
// must not apply when a delayed copy of the same command arrives after the
// Competition starts.
func TestRefusedTakeAnswersEveryDeliveryTheSame(t *testing.T) {
	fixture := openProgramFixture(t)
	service := fixture.newService(t)
	state := fixture.claim(t, service, "claim-before-refusals")

	upcoming := programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		CommandID: "take-before-activation", ExpectedRevision: state.Channel.Revision,
		ExpectedControlRevision: state.ControlRevision, Item: state.Preview,
	}
	for attempt := range 2 {
		_, err := service.Take(t.Context(), fixture.producer, upcoming)
		if !errors.Is(err, programcontrol.ErrEventNotActive) || !command.Recorded(err) {
			t.Fatalf("Take of a non-Active Event, attempt %d = %v, want a recorded refusal", attempt, err)
		}
	}

	fixture.activate(t)
	selected, err := service.SelectPreview(t.Context(), fixture.producer, programcontrol.SelectPreviewInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Item: fixture.entryItem(t, state), CommandID: "select-entry",
		ExpectedRevision: state.ControlRevision,
	})
	if err != nil {
		t.Fatalf("select Entry Preview: %v", err)
	}
	take := programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		CommandID: "take-entry-before-start", ExpectedRevision: selected.Channel.Revision,
		ExpectedControlRevision: selected.ControlRevision, Item: selected.Preview,
		EntryOrderFingerprint: fixture.entryOrderFingerprint(t),
	}
	_, err = service.Take(t.Context(), fixture.producer, take)
	if !errors.Is(err, programcontrol.ErrEntryOrderLocked) || !command.Recorded(err) || command.Replayed(err) {
		t.Fatalf("Entry Take before Start = %v, want a refusal recorded now", err)
	}

	fixture.start(t)
	_, err = service.Take(t.Context(), fixture.producer, take)
	if !errors.Is(err, programcontrol.ErrEntryOrderLocked) || !command.Replayed(err) {
		t.Fatalf("delayed copy of the refused Take = %v, want the replayed refusal", err)
	}
	after, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	if after.Channel.Revision != selected.Channel.Revision ||
		after.Channel.Output.Kind == programcontrol.ItemEntry {
		t.Fatalf("Program Output after the delayed copy = %+v, want unchanged", after.Channel.Output)
	}

	// Store check refusals of Defer are recorded, also on replay.
	deferEntry := programcontrol.DeferEntryInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, EntryID: fixture.entryID,
		CommandID: "defer-stale-entry", ExpectedEntryRevision: 99,
		ExpectedProgramRevision: after.Channel.Revision,
		ExpectedControlRevision: after.ControlRevision,
	}
	missingEntry := deferEntry
	missingEntry.CommandID, missingEntry.EntryID = "defer-missing-entry", fixture.entryID+100
	for attempt := range 2 {
		_, err = service.DeferEntry(t.Context(), fixture.producer, deferEntry)
		if !errors.Is(err, programcontrol.ErrEntryRevision) || !command.Recorded(err) {
			t.Fatalf("stale Defer, attempt %d = %v, want a recorded refusal", attempt, err)
		}
		_, err = service.DeferEntry(t.Context(), fixture.producer, missingEntry)
		if !errors.Is(err, programcontrol.ErrEntryNotFound) || !command.Recorded(err) {
			t.Fatalf("Defer of a missing Entry, attempt %d = %v, want a recorded refusal", attempt, err)
		}
	}

	// Ownership refusals and operator refusals keep their mark on replay.
	observer := fixture.producer
	observer.Administrator, observer.EventRoles = false, nil
	for attempt := range 2 {
		_, err = service.Control(t.Context(), fixture.producer, programcontrol.ControlInput{
			EventID: fixture.eventID, SessionID: fixture.sessionID,
			Action: programcontrol.ControlHandover, CommandID: "handover-without-request",
			ExpectedRevision: after.ControlRevision,
		})
		if !errors.Is(err, programcontrol.ErrHandoverUnavailable) || !command.Recorded(err) {
			t.Fatalf("handover without a request, attempt %d = %v, want a recorded refusal", attempt, err)
		}
		_, err = service.Control(t.Context(), observer, programcontrol.ControlInput{
			EventID: fixture.eventID, SessionID: fixture.sessionID,
			Action: programcontrol.ControlClaim, CommandID: "claim-without-authority",
		})
		if !errors.Is(err, programcontrol.ErrOperatorRequired) || !command.Recorded(err) {
			t.Fatalf("claim without authority, attempt %d = %v, want a recorded refusal", attempt, err)
		}
	}

	entries := rejectedProgramAudits(t, fixture.storage, fixture.producer, "TakeProgramOutput")
	reasons := make(map[string]int, len(entries))
	for _, entry := range entries {
		reasons[entry.Reason]++
	}
	if len(entries) != 2 || reasons["program_event_not_active"] != 1 ||
		reasons["competition_entry_order_locked"] != 1 {
		t.Fatalf("Rejected Take Audit Entries = %+v, want one per refused command", entries)
	}
}

// TestDeferOfAMissingSessionIsRecorded covers a Defer whose Session is gone:
// its scope load refuses it inside authorization, and the receipt records
// that refusal.
func TestDeferOfAMissingSessionIsRecorded(t *testing.T) {
	fixture := openProgramFixture(t)
	fixture.activate(t)
	service := fixture.newService(t)
	missing := programcontrol.DeferEntryInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID + 100, EntryID: fixture.entryID,
		CommandID: "defer-missing-session",
	}
	for attempt := range 2 {
		_, err := service.DeferEntry(t.Context(), fixture.producer, missing)
		if !errors.Is(err, programcontrol.ErrSessionNotFound) || !command.Recorded(err) {
			t.Fatalf("Defer of a missing Session, attempt %d = %v, want a recorded refusal", attempt, err)
		}
		if replayed := attempt == 1; command.Replayed(err) != replayed {
			t.Fatalf("Defer of a missing Session, attempt %d replayed = %t, want %t",
				attempt, command.Replayed(err), replayed)
		}
	}
}
