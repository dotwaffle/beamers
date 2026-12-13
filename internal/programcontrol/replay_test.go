package programcontrol_test

import (
	"reflect"
	"testing"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestExactRetriesReplayTheOriginalOutcome pins that an exact retry of a
// Preview, a Handover or a Take returns the outcome of the original
// command, not the current state, after other commands changed the
// control state.
func TestExactRetriesReplayTheOriginalOutcome(t *testing.T) {
	fixture := openProgramFixture(t)
	fixture.activate(t)
	fixture.start(t)
	requester := programRequester(t, fixture)
	service := fixture.newService(t)
	generation := service.Generation()
	control := func(actor auth.Account, action programcontrol.ControlAction, commandID string, revision int) programcontrol.State {
		t.Helper()
		state, err := service.Control(t.Context(), actor, programcontrol.ControlInput{
			EventID: fixture.eventID, SessionID: fixture.sessionID, Action: action,
			CommandID: commandID, ExpectedRevision: revision, ControlGeneration: generation,
		})
		if err != nil {
			t.Fatalf("%s Program control: %v", action, err)
		}
		return state
	}

	claimed := fixture.claim(t, service, "claim-before-replay")
	preview := programcontrol.SelectPreviewInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, Item: fixture.entryItem(t, claimed),
		CommandID: "select-entry-preview", ExpectedRevision: claimed.ControlRevision,
		ControlGeneration: generation,
	}
	selected, err := service.SelectPreview(t.Context(), fixture.producer, preview)
	if err != nil {
		t.Fatalf("select the Entry Preview: %v", err)
	}
	requested := control(requester, programcontrol.ControlRequestHandover, "request-handover", selected.ControlRevision)
	handover := programcontrol.ControlInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, Action: programcontrol.ControlHandover,
		CommandID: "hand-over-control", ExpectedRevision: requested.ControlRevision,
		ControlGeneration: generation,
	}
	handed, err := service.Control(t.Context(), fixture.producer, handover)
	if err != nil {
		t.Fatalf("hand over Program control: %v", err)
	}
	take := programcontrol.TakeInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, CommandID: "take-entry",
		ExpectedRevision: handed.Channel.Revision, ExpectedControlRevision: handed.ControlRevision,
		Item: handed.Preview, EntryOrderFingerprint: fixture.entryOrderFingerprint(t),
		ControlGeneration: generation,
	}
	taken, err := service.Take(t.Context(), requester, take)
	if err != nil || !taken.Committed {
		t.Fatalf("Take the Entry = %+v, %v", taken, err)
	}
	if handed.Owner == nil || handed.Owner.AccountID != requester.ID || selected.Preview.EntryID != fixture.entryID ||
		taken.State.Channel.Output.EntryID != fixture.entryID || taken.State.Channel.Revision != handed.Channel.Revision+1 {
		t.Fatalf("original outcomes = Preview %+v, owner %+v, output %+v at revision %d",
			selected.Preview, handed.Owner, taken.State.Channel.Output, taken.State.Channel.Revision)
	}
	// Later commands move the control revision and the owner presence on.
	disconnected := control(requester, programcontrol.ControlDisconnect, "disconnect-owner", taken.State.ControlRevision)
	if disconnected.ControlRevision == taken.State.ControlRevision {
		t.Fatalf("Disconnect kept control revision %d", disconnected.ControlRevision)
	}

	replayedPreview, err := service.SelectPreview(t.Context(), fixture.producer, preview)
	if err != nil {
		t.Fatalf("retry the Preview: %v", err)
	}
	replayedHandover, err := service.Control(t.Context(), fixture.producer, handover)
	if err != nil {
		t.Fatalf("retry the Handover: %v", err)
	}
	replayedTake, err := service.Take(t.Context(), requester, take)
	if err != nil || replayedTake.Committed {
		t.Fatalf("retry the Take = %+v, %v, want a replay", replayedTake, err)
	}
	// A control command replays its control state: the revision, the
	// Preview and the owner it committed. The Program Channel itself is the
	// durable state that the replay projects now.
	for _, replay := range []struct {
		name      string
		got, want programcontrol.State
	}{
		{"Preview", replayedPreview, selected},
		{"Handover", replayedHandover, handed},
	} {
		if replay.got.ControlRevision != replay.want.ControlRevision ||
			!reflect.DeepEqual(replay.got.Preview, replay.want.Preview) ||
			!reflect.DeepEqual(replay.got.Owner, replay.want.Owner) {
			t.Errorf("retried %s = control revision %d, Preview %+v, owner %+v; "+
				"want the original control revision %d, Preview %+v, owner %+v",
				replay.name, replay.got.ControlRevision, replay.got.Preview, replay.got.Owner,
				replay.want.ControlRevision, replay.want.Preview, replay.want.Owner)
		}
	}
	// A Take replays its control state too, and its Program Output is still
	// the Entry it took.
	if got, want := replayedTake.State, taken.State; got.ControlRevision != want.ControlRevision ||
		!reflect.DeepEqual(got.Owner, want.Owner) ||
		!reflect.DeepEqual(got.Channel.Output, want.Channel.Output) || got.Channel.Revision != want.Channel.Revision {
		t.Errorf("retried Take = control revision %d, owner %+v, output %+v at revision %d; "+
			"want the original control revision %d, owner %+v, output %+v at revision %d",
			got.ControlRevision, got.Owner, got.Channel.Output, got.Channel.Revision,
			want.ControlRevision, want.Owner, want.Channel.Output, want.Channel.Revision)
	}
}

// programRequester creates a second Producer of the fixture Event, who can
// request and receive Program control.
func programRequester(t *testing.T, fixture programFixture) auth.Account {
	t.Helper()
	authentication, err := auth.New(fixture.storage, auth.DefaultConfig())
	if err != nil {
		t.Fatalf("create Authentication service: %v", err)
	}
	created, err := authentication.Accounts().CreateAccount(
		t.Context(), fixture.producer, "requester", "requester-password-1", "create-program-requester",
	)
	if err != nil {
		t.Fatalf("create the requesting Account: %v", err)
	}
	eventService, err := events.New(fixture.storage, fixture.now, nil, nil)
	if err != nil {
		t.Fatalf("create Event service: %v", err)
	}
	if _, err = eventService.GrantEventAccess(
		t.Context(), fixture.producer, fixture.eventID, created.ID, "Producer", "grant-program-requester",
	); err != nil {
		t.Fatalf("grant the requesting Producer: %v", err)
	}
	created.EventRoles = map[int]viewer.Role{fixture.eventID: viewer.Producer}
	return created
}
