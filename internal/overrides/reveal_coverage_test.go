package overrides

import (
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/store"
)

// revealState returns the stored state of the Reveal of the first
// Ceremony.
func revealState(t *testing.T, fixture *prizegivingtest.Fixture) prizegivingvalue.StageState {
	t.Helper()
	for _, state := range fixture.StoredStates(t, 0) {
		if !state.RevealStartedAt.IsZero() {
			return state
		}
	}
	t.Fatalf("no stored Reveal: %+v", fixture.StoredStates(t, 0))
	return prizegivingvalue.StageState{}
}

func programChannel(fixture *prizegivingtest.Fixture) Target {
	return Target{Type: store.DisplayOverrideTargetProgramChannel, ID: fixture.Ceremonies[0].ID}
}

// activateWhileTheWriterIsHeld activates an Urgent Notice until cleared on
// the Program Channel. The command reads its identity time at arrivedAt,
// then waits for the writer while the clock moves to appliedAt.
func activateWhileTheWriterIsHeld(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	service *Service,
	arrivedAt, appliedAt time.Time,
) {
	t.Helper()
	fixture.Clock.Set(arrivedAt)
	holder, err := fixture.Storage.BeginCommand(prizegivingtest.HostContext(t.Context()))
	if err != nil {
		t.Fatalf("hold the writer: %v", err)
	}
	arrived := fixture.Clock.NextRead()
	done := make(chan error, 1)
	go func() {
		_, activateErr := service.ActivateUrgentNotice(t.Context(), fixture.Actor, PriorityInput{
			EventID: fixture.EventID, Target: programChannel(fixture), Text: "Hold",
			Presentation: string(store.DisplayOverrideReplace), UntilCleared: true,
			CommandID: fixture.CommandID("urgent"),
		})
		done <- activateErr
	}()
	<-arrived
	fixture.Clock.Set(appliedAt)
	_ = holder.Rollback()
	if activateErr := <-done; activateErr != nil {
		t.Fatalf("activate Urgent Notice: %v", activateErr)
	}
}

func newOverrideService(t *testing.T, fixture *prizegivingtest.Fixture) *Service {
	t.Helper()
	service, err := New(t.Context(), fixture.Storage, fixture.Clock.Now, nil)
	if err != nil {
		t.Fatalf("create Override service: %v", err)
	}
	return service
}

// TestOverrideWriteJudgesCoverageAtTheWriterClock holds the writer while
// the clock passes a boundary. The reconcile uses the clock that the
// command reads after the writer is free, not its arrival.
func TestOverrideWriteJudgesCoverageAtTheWriterClock(t *testing.T) {
	const revealDuration = 3 * time.Second
	t.Run("completion deadline", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.AddProgramDisplay(t, 0)
		fixture.TakeAndReveal(t, 0)
		startedAt := fixture.Clock.Now()
		service := newOverrideService(t, fixture)
		// The command arrives at T+2 s, before the completion at T+3 s,
		// and gets the writer at T+3 s.
		activateWhileTheWriterIsHeld(t, fixture, service,
			startedAt.Add(2*time.Second), startedAt.Add(revealDuration))
		if state := revealState(t, fixture); !state.RevealPausedAt.IsZero() ||
			state.EffectiveAt(startedAt.Add(revealDuration)).Status != prizegivingvalue.StageRevealed {
			t.Fatalf("stored Reveal = %+v, want complete at T+3 s with no pause", state)
		}
	})
	t.Run("expiry boundary", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.AddProgramDisplay(t, 0)
		fixture.TakeAndReveal(t, 0)
		startedAt := fixture.Clock.Now()
		service := newOverrideService(t, fixture)
		fixture.Clock.Set(startedAt.Add(time.Second))
		fixture.ReplaceProgramOutput(t, 0, time.Second)
		// The first Override covers the consumer from T+1 s until T+2 s.
		// The command arrives at T+1.5 s and gets the writer at T+2.5 s,
		// so the consumer is not covered from T+2 s to T+2.5 s.
		appliedAt := startedAt.Add(2500 * time.Millisecond)
		activateWhileTheWriterIsHeld(t, fixture, service,
			startedAt.Add(1500*time.Millisecond), appliedAt)
		if state := revealState(t, fixture); !state.RevealPausedAt.Equal(appliedAt) ||
			time.Duration(state.RevealPausedNanos) != time.Second ||
			!state.RevealCoveredUntil.IsZero() {
			t.Fatalf("stored Reveal = %+v, want 1 s paused, then paused from T+2.5 s", state)
		}
	})
}
