package programcontrol_test

import (
	"errors"
	"testing"

	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// TestStaleControlRevisionsAndTheEntryOrderLock pins that Claim, Select
// Preview and Take from an old control revision are refused with
// ErrControlRevision and change nothing, and that the Entry Order stays
// unlocked until the first Entry Take: at first, when the Competition is
// Live, after a new Program control service starts, and after a refused
// Take.
func TestStaleControlRevisionsAndTheEntryOrderLock(t *testing.T) {
	fixture := openProgramFixture(t)
	entries, err := competition.New(fixture.storage, fixture.now, nil, nil)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}
	requireLock := func(step string, want bool) {
		t.Helper()
		state, getErr := entries.Get(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
		if getErr != nil {
			t.Fatalf("%s: read the Competition: %v", step, getErr)
		}
		if state.EntryOrder.Locked != want {
			t.Errorf("%s: Entry Order locked = %t, want %t", step, state.EntryOrder.Locked, want)
		}
	}
	requireLock("before Start", false)
	fixture.activate(t)
	fixture.start(t)
	requireLock("Live", false)

	service := fixture.newService(t)
	requireLock("after a new Program control service", false)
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
		EntryOrderFingerprint: fixture.entryOrderFingerprint(t),
	}
	_, err = service.Take(t.Context(), fixture.producer, take)
	requireStale("Take", err)
	requireLock("after a refused Take", false)

	take.CommandID, take.ExpectedControlRevision = "take-entry", selected.ControlRevision
	taken, err := service.Take(t.Context(), fixture.producer, take)
	if err != nil || taken.State.Channel.Output.Kind != programcontrol.ItemEntry {
		t.Fatalf("take the Entry = %+v, %v", taken, err)
	}
	requireLock("after the first Entry Take", true)
}
