package programcontrol_test

import (
	"errors"
	"testing"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// TestCommandsFromAnotherGenerationNeverApply covers revision reuse after a
// restart: the control revision is process-local and starts again, so a
// command built against the old process can name the same revisions as the
// new state. Its generation refuses it, and the refusal is recorded.
func TestCommandsFromAnotherGenerationNeverApply(t *testing.T) {
	fixture := openProgramFixture(t)
	fixture.activate(t)
	first := fixture.newService(t)
	claimed := fixture.claim(t, first, "claim-first-generation")

	take := programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		CommandID: "take-first-generation", ExpectedRevision: claimed.Channel.Revision,
		ExpectedControlRevision: claimed.ControlRevision, Item: claimed.Preview,
		ControlGeneration: first.Generation(),
	}
	reveal := programcontrol.ResultActionInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		CommandID: "reveal-first-generation", Action: programcontrol.ResultReveal,
		Item: claimed.Preview, ExpectedProgramRevision: claimed.Channel.Revision,
		ExpectedControlRevision: claimed.ControlRevision,
		ControlGeneration:       first.Generation(),
	}
	takeover := programcontrol.ControlInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Action: programcontrol.ControlTakeover, Confirmed: true,
		CommandID: "takeover-first-generation", ExpectedRevision: claimed.ControlRevision,
		ControlGeneration: first.Generation(),
	}

	selectEntry := programcontrol.SelectPreviewInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Item: fixture.entryItem(t, claimed), CommandID: "select-first-generation",
		ExpectedRevision: claimed.ControlRevision, ControlGeneration: first.Generation(),
	}
	deferEntry := programcontrol.DeferEntryInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, EntryID: fixture.entryID,
		CommandID: "defer-first-generation", ExpectedProgramRevision: claimed.Channel.Revision,
		ExpectedControlRevision: claimed.ControlRevision, ControlGeneration: first.Generation(),
	}

	// A restart: a new Service over the same store, claimed again.
	second := fixture.newService(t)
	if second.Generation() == first.Generation() || second.Generation() == "" {
		t.Fatalf("generations %q and %q, want two distinct values", first.Generation(), second.Generation())
	}
	reclaimed := fixture.claim(t, second, "claim-second-generation")
	if reclaimed.ControlRevision != claimed.ControlRevision ||
		reclaimed.Preview.Kind != claimed.Preview.Kind ||
		reclaimed.Channel.Revision != claimed.Channel.Revision {
		t.Fatalf("reclaimed state %+v does not reuse the revisions of %+v", reclaimed, claimed)
	}

	for attempt := range 2 {
		_, err := second.Take(t.Context(), fixture.producer, take)
		if !errors.Is(err, programcontrol.ErrControlGeneration) || !command.Recorded(err) {
			t.Fatalf("Take from the old generation, attempt %d = %v, want a recorded refusal", attempt, err)
		}
		_, err = second.ActOnResult(t.Context(), fixture.producer, reveal)
		if !errors.Is(err, programcontrol.ErrControlGeneration) || !command.Recorded(err) {
			t.Fatalf("Result action from the old generation, attempt %d = %v, want a recorded refusal", attempt, err)
		}
		_, err = second.Control(t.Context(), fixture.producer, takeover)
		if !errors.Is(err, programcontrol.ErrControlGeneration) || !command.Recorded(err) {
			t.Fatalf("Takeover from the old generation, attempt %d = %v, want a recorded refusal", attempt, err)
		}
		_, err = second.SelectPreview(t.Context(), fixture.producer, selectEntry)
		if !errors.Is(err, programcontrol.ErrControlGeneration) || !command.Recorded(err) {
			t.Fatalf("Preview selection from the old generation, attempt %d = %v, want a recorded refusal", attempt, err)
		}
		_, err = second.DeferEntry(t.Context(), fixture.producer, deferEntry)
		if !errors.Is(err, programcontrol.ErrControlGeneration) || !command.Recorded(err) {
			t.Fatalf("Defer from the old generation, attempt %d = %v, want a recorded refusal", attempt, err)
		}
	}
	after, err := second.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	if after.Channel.Revision != claimed.Channel.Revision ||
		after.Channel.Output.Kind != claimed.Channel.Output.Kind ||
		after.ControlRevision != reclaimed.ControlRevision {
		t.Fatalf("state after old-generation commands = %+v, want unchanged", after)
	}
	entries := rejectedProgramAudits(t, fixture.storage, fixture.producer, "TakeProgramOutput")
	if len(entries) != 1 || entries[0].Reason != "program_control_generation_stale" {
		t.Fatalf("Rejected Take Audit Entries = %+v, want one stale generation refusal", entries)
	}

	// The current generation still applies.
	current := take
	current.CommandID, current.ControlGeneration = "take-second-generation", second.Generation()
	if _, err = second.Take(t.Context(), fixture.producer, current); err != nil {
		t.Fatalf("Take from the current generation: %v", err)
	}
}

// TestCommittedCommandReplaysAcrossARestart pins that an exact repeat of a
// committed command replays its receipt after a restart and does not move
// the ownership state of the new Service.
func TestCommittedCommandReplaysAcrossARestart(t *testing.T) {
	fixture := openProgramFixture(t)
	fixture.activate(t)
	first := fixture.newService(t)
	claimed := fixture.claim(t, first, "claim-before-restart")
	take := programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		CommandID: "take-before-restart", ExpectedRevision: claimed.Channel.Revision,
		ExpectedControlRevision: claimed.ControlRevision, Item: claimed.Preview,
		ControlGeneration: first.Generation(),
	}
	taken, err := first.Take(t.Context(), fixture.producer, take)
	if err != nil || !taken.Committed {
		t.Fatalf("Take before the restart = %+v, %v", taken, err)
	}

	second := fixture.newService(t)
	replayed, err := second.Take(t.Context(), fixture.producer, take)
	if err != nil || replayed.Committed {
		t.Fatalf("repeat after the restart = %+v, %v, want a replay", replayed, err)
	}
	after, err := second.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	if after.Owner != nil || after.ControlRevision != 0 {
		t.Fatalf("ownership after the replay = %+v at revision %d, want none", after.Owner, after.ControlRevision)
	}
	if after.Channel.Revision != taken.State.Channel.Revision {
		t.Fatalf("Program revision after the replay = %d, want %d", after.Channel.Revision, taken.State.Channel.Revision)
	}

	// The generation is part of the command identity: the same command ID
	// with another generation is another command.
	other := take
	other.ControlGeneration = second.Generation()
	if _, err = second.Take(t.Context(), fixture.producer, other); !errors.Is(
		err, programcontrol.ErrCommandConflict,
	) || !command.Recorded(err) {
		t.Fatalf("same command ID with another generation = %v, want a recorded conflict", err)
	}
}
