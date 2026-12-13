package programcontrol_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// TestStaleControlRevisionsAndTheEntryOrderLock pins that Claim, Select
// Preview and Take from an old control revision are refused with
// ErrControlRevision and change nothing, and that the Entry Order stays
// unlocked until the first Entry Take: at first, when the Competition is
// Live, after the store is opened again with new services, and after a
// refused Take. A manual Entry Order stays as configured throughout.
func TestStaleControlRevisionsAndTheEntryOrderLock(t *testing.T) {
	fixture := openProgramFixture(t)
	beforeDeadline := func() time.Time { return time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC) }
	entries, err := competition.New(fixture.storage, beforeDeadline, nil, nil)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}
	second, err := entries.CreateEntry(t.Context(), fixture.producer, competition.CreateEntryInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, CommandID: "create-second-entry", Name: "Borealis",
	})
	if err != nil {
		t.Fatalf("create the second Entry: %v", err)
	}
	// The manual order is the reverse of the submission order.
	manualIDs := []int{second.ID, fixture.entryID}
	current, err := entries.Get(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read the Competition: %v", err)
	}
	configured, err := entries.ConfigureEntryOrder(t.Context(), fixture.producer, competition.ConfigureEntryOrderInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, CommandID: "configure-manual-order",
		ExpectedRevision: current.EntryOrder.Revision, Policy: competition.EntryOrderManual,
		ManualEntryIDs: manualIDs,
	})
	if err != nil {
		t.Fatalf("configure the manual Entry Order: %v", err)
	}
	requireOrder := func(step string, locked bool) {
		t.Helper()
		state, getErr := entries.Get(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
		if getErr != nil {
			t.Fatalf("%s: read the Competition: %v", step, getErr)
		}
		if state.EntryOrder.Locked != locked || !slices.Equal(state.EntryOrder.EntryIDs, manualIDs) {
			t.Errorf("%s: Entry Order %v locked = %t, want %v locked = %t",
				step, state.EntryOrder.EntryIDs, state.EntryOrder.Locked, manualIDs, locked)
		}
	}
	requireOrder("before Start", false)
	fixture.activate(t)
	fixture.start(t)
	requireOrder("Live", false)

	fixture.storage = fixture.reopen(t)
	entries, err = competition.New(fixture.storage, fixture.now, nil, nil)
	if err != nil {
		t.Fatalf("create Competition service after the reopen: %v", err)
	}
	service := fixture.newService(t)
	requireOrder("after the store is opened again", false)
	state := fixture.claim(t, service, "claim-after-restart")
	stale := state.ControlRevision - 1
	requireStale := func(name string, commandErr error) {
		t.Helper()
		if !errors.Is(commandErr, programcontrol.ErrControlRevision) {
			t.Errorf("%s from an old control revision = %v, want %v", name, commandErr, programcontrol.ErrControlRevision)
		}
	}
	_, err = service.Control(t.Context(), fixture.producer, programcontrol.ControlInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Action: programcontrol.ControlClaim, CommandID: "stale-claim", ExpectedRevision: stale,
	})
	requireStale("Claim", err)
	selection := programcontrol.SelectPreviewInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Item: fixture.entryItem(t, state), CommandID: "stale-select", ExpectedRevision: stale,
	}
	_, err = service.SelectPreview(t.Context(), fixture.producer, selection)
	requireStale("Select Preview", err)
	selection.CommandID, selection.ExpectedRevision = "select-entry", state.ControlRevision
	selected, err := service.SelectPreview(t.Context(), fixture.producer, selection)
	if err != nil {
		t.Fatalf("select the Entry Preview: %v", err)
	}
	if selected.ControlRevision != state.ControlRevision+1 {
		t.Errorf("control revision after Select Preview = %d, want %d: a stale command changed it",
			selected.ControlRevision, state.ControlRevision+1)
	}
	take := programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		CommandID: "stale-take", ExpectedRevision: selected.Channel.Revision,
		ExpectedControlRevision: selected.ControlRevision - 1, Item: selected.Preview,
		ExpectedEntryOrderRevision: configured.Revision,
		EntryOrderFingerprint:      fixture.entryOrderFingerprint(t),
	}
	_, err = service.Take(t.Context(), fixture.producer, take)
	requireStale("Take", err)
	requireOrder("after a refused Take", false)

	take.CommandID, take.ExpectedControlRevision = "take-entry", selected.ControlRevision
	taken, err := service.Take(t.Context(), fixture.producer, take)
	if err != nil || taken.State.Channel.Output.Kind != programcontrol.ItemEntry {
		t.Fatalf("take the Entry = %+v, %v", taken, err)
	}
	requireOrder("after the first Entry Take", true)
}
