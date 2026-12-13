package programcontrol_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// TestControlViewGuardsRefuseAfterAnEntryEdit covers an intervening Entry
// edit: the View shows the title, the Entry revision and the Entry Order
// fingerprint of one snapshot, so a Take or a Defer that names them is
// refused once the Entry changes, and the next View shows the edit.
func TestControlViewGuardsRefuseAfterAnEntryEdit(t *testing.T) {
	fixture := openProgramFixture(t)
	fixture.activate(t)
	fixture.start(t)
	service := fixture.newService(t)
	claimed := fixture.claim(t, service, "claim-before-edit")
	selected, err := service.SelectPreview(t.Context(), fixture.producer, programcontrol.SelectPreviewInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Item: fixture.entryItem(t, claimed), CommandID: "select-entry-before-edit",
		ExpectedRevision: claimed.ControlRevision, ControlGeneration: service.Generation(),
	})
	if err != nil {
		t.Fatalf("select Entry Preview: %v", err)
	}

	view, err := service.ControlView(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read control View: %v", err)
	}
	if view.Generation != service.Generation() || view.EntryOrder == nil ||
		view.ControlRevision != selected.ControlRevision ||
		view.Preview.EntryID != fixture.entryID || view.Preview.Title != "Aurora" {
		t.Fatalf("control View = %+v", view)
	}
	entryRevision, known := view.EntryRevisions[fixture.entryID]
	if !known {
		t.Fatalf("control View Entry revisions = %v", view.EntryRevisions)
	}

	// Entry edits close at the Submission Deadline, so the edit uses a clock
	// before it.
	beforeDeadline := func() time.Time { return time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC) }
	entries, err := competition.New(fixture.storage, beforeDeadline, nil, nil)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}
	if _, err = entries.UpdateEntry(t.Context(), fixture.producer, competition.UpdateEntryInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, EntryID: fixture.entryID,
		CommandID: "edit-entry-after-view", ExpectedRevision: entryRevision, Name: "Aurora Borealis",
	}); err != nil {
		t.Fatalf("edit Entry: %v", err)
	}

	take := programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, CommandID: "take-edited-entry",
		ExpectedRevision: view.Channel.Revision, ExpectedControlRevision: view.ControlRevision,
		Item: view.Preview, ExpectedEntryOrderRevision: view.EntryOrder.Revision,
		EntryOrderFingerprint: view.EntryOrder.Fingerprint, ControlGeneration: view.Generation,
	}
	if _, err = service.Take(t.Context(), fixture.producer, take); !errors.Is(
		err, programcontrol.ErrEntryOrderPreviewStale,
	) || !command.Recorded(err) {
		t.Fatalf("Take with the guards of the older View = %v, want a recorded refusal", err)
	}
	_, err = service.DeferEntry(t.Context(), fixture.producer, programcontrol.DeferEntryInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, EntryID: fixture.entryID,
		CommandID: "defer-edited-entry", ExpectedEntryRevision: entryRevision,
		ExpectedProgramRevision: view.Channel.Revision,
		ExpectedControlRevision: view.ControlRevision, ControlGeneration: view.Generation,
	})
	if !errors.Is(err, programcontrol.ErrEntryRevision) || !command.Recorded(err) {
		t.Fatalf("Defer with the Entry revision of the older View = %v, want a recorded refusal", err)
	}

	current, err := service.ControlView(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("reread control View: %v", err)
	}
	if current.Preview.Title != "Aurora Borealis" || current.PreviewUnavailable ||
		current.EntryRevisions[fixture.entryID] == entryRevision ||
		current.EntryOrder.Fingerprint == view.EntryOrder.Fingerprint {
		t.Fatalf("control View after the edit = %+v", current)
	}
	take.CommandID = "take-current-entry"
	take.ExpectedEntryOrderRevision = current.EntryOrder.Revision
	take.EntryOrderFingerprint = current.EntryOrder.Fingerprint
	take.Item = current.Preview
	taken, err := service.Take(t.Context(), fixture.producer, take)
	if err != nil || taken.State.Channel.Output.EntryID != fixture.entryID {
		t.Fatalf("Take with the guards of the current View = %+v, %v", taken, err)
	}
}

// TestControlViewMarksAPreviewWhoseEntryLeft pins that a selected Entry
// that leaves the Entry Order shows as an unavailable Preview, never as
// another item, and that a channel without Entry items has no Entry Order.
func TestControlViewMarksAPreviewWhoseEntryLeft(t *testing.T) {
	fixture := openProgramFixture(t)
	fixture.activate(t)
	service := fixture.newService(t)
	claimed := fixture.claim(t, service, "claim-before-exclusion")
	if _, err := service.SelectPreview(t.Context(), fixture.producer, programcontrol.SelectPreviewInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Item: fixture.entryItem(t, claimed), CommandID: "select-entry-before-exclusion",
		ExpectedRevision: claimed.ControlRevision, ControlGeneration: service.Generation(),
	}); err != nil {
		t.Fatalf("select Entry Preview: %v", err)
	}
	view, err := service.ControlView(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read control View: %v", err)
	}
	beforeDeadline := func() time.Time { return time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC) }
	entries, err := competition.New(fixture.storage, beforeDeadline, nil, nil)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}
	if _, err = entries.ChangeDisposition(t.Context(), fixture.producer, competition.ChangeDispositionInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, EntryID: fixture.entryID,
		CommandID: "exclude-previewed-entry", ExpectedRevision: view.EntryRevisions[fixture.entryID],
		Disposition: competition.DispositionPending,
	}); err != nil {
		t.Fatalf("exclude Entry: %v", err)
	}
	current, err := service.ControlView(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("reread control View: %v", err)
	}
	if !current.PreviewUnavailable || current.Preview != (programcontrol.Item{}) {
		t.Fatalf("Preview after the Entry left = %+v, unavailable %t", current.Preview, current.PreviewUnavailable)
	}
	if current.EntryOrder != nil || current.EntryRevisions != nil {
		t.Fatalf("Entry Order of a channel without Entry items = %+v, %v", current.EntryOrder, current.EntryRevisions)
	}
	// A Take of the Entry that left is a recorded refusal.
	_, err = service.Take(t.Context(), fixture.producer, programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, CommandID: "take-excluded-entry",
		ExpectedRevision: current.Channel.Revision, ExpectedControlRevision: current.ControlRevision,
		Item:                  programcontrol.Item{Kind: programcontrol.ItemEntry, EntryID: fixture.entryID},
		EntryOrderFingerprint: view.EntryOrder.Fingerprint, ControlGeneration: current.Generation,
	})
	if !errors.Is(err, programcontrol.ErrProgramItem) || !command.Recorded(err) {
		t.Fatalf("Take of the excluded Entry = %v, want a recorded refusal", err)
	}
}
