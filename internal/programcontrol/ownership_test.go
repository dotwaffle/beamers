package programcontrol_test

import (
	"strconv"
	"sync"
	"testing"

	"github.com/dotwaffle/beamers/internal/programcontrol"
)

// TestMissingChannelsKeepNoOwnershipState sends every kind of call for
// Sessions that do not exist. None of them keeps ownership state, so the
// number of requests does not grow the map.
func TestMissingChannelsKeepNoOwnershipState(t *testing.T) {
	fixture := openProgramFixture(t)
	service := fixture.newService(t)
	claimed := fixture.claim(t, service, "claim-before-missing-channels")
	if count := programcontrol.ControlCount(service); count != 1 {
		t.Fatalf("ownership state after a Claim = %d channels, want 1", count)
	}
	const requests = 20
	for index := range requests {
		sessionID := fixture.sessionID + 100 + index
		suffix := strconv.Itoa(index)
		if _, err := service.Current(t.Context(), fixture.producer, fixture.eventID, sessionID); err == nil {
			t.Fatalf("Current of missing Session %d succeeded", sessionID)
		}
		if _, err := service.ControlView(t.Context(), fixture.producer, fixture.eventID, sessionID); err == nil {
			t.Fatalf("ControlView of missing Session %d succeeded", sessionID)
		}
		if _, _, err := service.OpenConnection(t.Context(), fixture.producer, fixture.eventID, sessionID); err == nil {
			t.Fatalf("OpenConnection of missing Session %d succeeded", sessionID)
		}
		if _, err := service.Control(t.Context(), fixture.producer, programcontrol.ControlInput{
			EventID: fixture.eventID, SessionID: sessionID, Action: programcontrol.ControlClaim,
			CommandID: "claim-missing-" + suffix,
		}); err == nil {
			t.Fatalf("Claim of missing Session %d succeeded", sessionID)
		}
		if _, err := service.DeferEntry(t.Context(), fixture.producer, programcontrol.DeferEntryInput{
			EventID: fixture.eventID, SessionID: sessionID, EntryID: fixture.entryID,
			CommandID: "defer-missing-" + suffix,
		}); err == nil {
			t.Fatalf("Defer of missing Session %d succeeded", sessionID)
		}
	}
	if count := programcontrol.ControlCount(service); count != 1 {
		t.Fatalf("ownership state after %d requests for missing Sessions = %d channels, want 1",
			requests, count)
	}
	// The state of the valid channel stays.
	state, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	if state.Owner == nil || state.ControlRevision != claimed.ControlRevision {
		t.Fatalf("Program control after missing Sessions = %+v, want the Claim kept", state)
	}
}

// TestAnOpenStreamKeepsItsOwnershipState opens a stream on an unowned
// channel, so its ownership state is empty. A read in between must not
// remove that state: the stream would then count against a value that the
// Claim does not use, and closing it would leave the owner connected.
func TestAnOpenStreamKeepsItsOwnershipState(t *testing.T) {
	fixture := openProgramFixture(t)
	service := fixture.newService(t)
	_, release, err := service.OpenConnection(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("open Program connection: %v", err)
	}
	state, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		release()
		t.Fatalf("read Program control: %v", err)
	}
	if _, err = service.Control(t.Context(), fixture.producer, fixture.claimInput(state, "claim-with-stream")); err != nil {
		release()
		t.Fatalf("claim Program Channel: %v", err)
	}
	release()
	after, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	if after.Owner == nil || after.Owner.Connected {
		t.Fatalf("owner after its only stream closed = %+v, want disconnected", after.Owner)
	}
}

// TestOwnershipStateSurvivesConcurrentUse claims a channel while other
// calls read it and open and close streams on it. The Claim and the stream
// connections stay correct while empty values come and go.
func TestOwnershipStateSurvivesConcurrentUse(t *testing.T) {
	fixture := openProgramFixture(t)
	service := fixture.newService(t)
	state, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	if _, err = service.ControlView(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID); err != nil {
		t.Fatalf("read Program control View: %v", err)
	}
	if count := programcontrol.ControlCount(service); count != 0 {
		t.Fatalf("ownership state after reads = %d channels, want 0", count)
	}
	_, release, err := service.OpenConnection(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("open Program connection: %v", err)
	}
	if count := programcontrol.ControlCount(service); count != 1 {
		t.Fatalf("ownership state with an open stream = %d channels, want 1", count)
	}
	release()
	if count := programcontrol.ControlCount(service); count != 0 {
		t.Fatalf("ownership state after the stream closed = %d channels, want 0", count)
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for range 10 {
				if _, readErr := service.ControlView(
					t.Context(), fixture.producer, fixture.eventID, fixture.sessionID,
				); readErr != nil {
					t.Errorf("read Program control: %v", readErr)
					return
				}
				_, closeStream, openErr := service.OpenConnection(
					t.Context(), fixture.producer, fixture.eventID, fixture.sessionID,
				)
				if openErr != nil {
					t.Errorf("open Program connection: %v", openErr)
					return
				}
				closeStream()
			}
		})
	}
	claimed, err := service.Control(t.Context(), fixture.producer, fixture.claimInput(state, "claim-during-reads"))
	group.Wait()
	if err != nil {
		t.Fatalf("claim Program Channel: %v", err)
	}
	// The owner holds no stream now, so the Claim is kept as disconnected.
	after, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	if after.Owner == nil || after.Owner.AccountID != fixture.producer.ID ||
		after.ControlRevision < claimed.ControlRevision {
		t.Fatalf("Program control after concurrent use = %+v, want the Claim kept", after)
	}
	_, release, err = service.OpenConnection(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("open Program connection: %v", err)
	}
	connected, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	release()
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	if !connected.Owner.Connected {
		t.Fatalf("owner with an open stream = %+v, want connected", connected.Owner)
	}
	if count := programcontrol.ControlCount(service); count != 1 {
		t.Fatalf("ownership state after concurrent use = %d channels, want 1", count)
	}
}
