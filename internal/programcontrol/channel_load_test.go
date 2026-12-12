package programcontrol_test

import (
	"errors"
	"testing"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// TestCommittedCommandsReplayWithoutTheirChannel pins that an exact repeat
// replays its receipt even when the Program Channel no longer loads, and that
// a fresh command records the refusal of that channel.
func TestCommittedCommandsReplayWithoutTheirChannel(t *testing.T) {
	fixture := openProgramFixture(t)
	fixture.activate(t)
	service := fixture.newService(t)
	before, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	claim := fixture.claimInput(before, "claim-before-retype")
	claimed, err := service.Control(t.Context(), fixture.producer, claim)
	if err != nil {
		t.Fatalf("claim Program Channel: %v", err)
	}
	take := programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		CommandID: "take-before-retype", ExpectedRevision: claimed.Channel.Revision,
		ExpectedControlRevision: claimed.ControlRevision, Item: claimed.Preview,
	}
	taken, err := service.Take(t.Context(), fixture.producer, take)
	if err != nil || !taken.Committed || taken.State.Unavailable {
		t.Fatalf("Take before the retype = %+v, %v", taken, err)
	}

	fixture.retypeSession(t)

	replayed, err := service.Take(t.Context(), fixture.producer, take)
	if err != nil || replayed.Committed || !replayed.State.Unavailable {
		t.Fatalf("repeat of the committed Take = %+v, %v, want a replay without its channel", replayed, err)
	}
	reclaimed, err := service.Control(t.Context(), fixture.producer, claim)
	if err != nil || !reclaimed.Unavailable {
		t.Fatalf("repeat of the committed Claim = %+v, %v, want a replay without its channel", reclaimed, err)
	}

	// Fresh commands record the refusal of the channel, and their repeats
	// answer the same.
	fresh := take
	fresh.CommandID = "take-after-retype"
	takeover := programcontrol.ControlInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Action: programcontrol.ControlTakeover, Confirmed: true,
		CommandID: "takeover-after-retype", ExpectedRevision: taken.State.ControlRevision,
	}
	for attempt := range 2 {
		_, err = service.Take(t.Context(), fixture.producer, fresh)
		if !errors.Is(err, programcontrol.ErrProgramItem) || !command.Recorded(err) {
			t.Fatalf("Take after the retype, attempt %d = %v, want a recorded refusal", attempt, err)
		}
		_, err = service.Control(t.Context(), fixture.producer, takeover)
		if !errors.Is(err, programcontrol.ErrProgramItem) || !command.Recorded(err) {
			t.Fatalf("Takeover after the retype, attempt %d = %v, want a recorded refusal", attempt, err)
		}
	}
	for action, want := range map[string]int{"TakeProgramOutput": 1, "ChangeProgramControlTakeover": 1} {
		entries := rejectedProgramAudits(t, fixture.storage, fixture.producer, action)
		if len(entries) != want || entries[0].Reason != "program_item_invalid" {
			t.Fatalf("Rejected Audit Entries for %s = %+v, want one channel refusal", action, entries)
		}
	}
}
