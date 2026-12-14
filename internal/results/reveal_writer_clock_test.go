package results_test

import (
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store"
)

// whileTheWriterIsHeld runs command while a holder transaction holds the
// writer. The command reads its arrival time at arrivedAt and waits for
// the writer. The clock then moves to appliedAt, and the holder releases
// the writer.
func whileTheWriterIsHeld(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	arrivedAt, appliedAt time.Time,
	command func() error,
) {
	t.Helper()
	fixture.Clock.Set(arrivedAt)
	holder, err := fixture.Storage.BeginCommand(prizegivingtest.HostContext(t.Context()))
	if err != nil {
		t.Fatalf("hold the writer: %v", err)
	}
	arrived := fixture.Clock.NextRead()
	done := make(chan error, 1)
	go func() { done <- command() }()
	<-arrived
	prizegivingtest.WaitForWriterWait(t)
	fixture.Clock.Set(appliedAt)
	_ = holder.Rollback()
	if err = <-done; err != nil {
		t.Fatalf("command under writer contention: %v", err)
	}
}

// requirePausedAt checks that the stored Reveal of the first Ceremony is
// paused from pausedAt.
func requirePausedAt(t *testing.T, fixture *prizegivingtest.Fixture, pausedAt time.Time) {
	t.Helper()
	if state := revealingState(t, fixture); !state.RevealPausedAt.Equal(pausedAt) {
		t.Fatalf("stored Reveal = %+v, want paused from %s", state, pausedAt)
	}
}

// TestEndAtTheCompletionInstant ends the Ceremony at the exact completion
// of A, after an Override paused A from T+1 s until T+3 s. The channel and
// End both find A Revealed at that instant.
func TestEndAtTheCompletionInstant(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{Policy: results.ResultsAtCeremonyEnd})
	fixture.AddProgramDisplay(t, 0)
	resolveB(t, fixture)
	fixture.Act(t, 0, programcontrol.ResultReveal)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(time.Second))
	fixture.ReplaceProgramOutput(t, 0, 2*time.Second)
	fixture.Clock.Set(revealedAt.Add(revealDuration + 2*time.Second))
	if output := fixture.Current(t, 0).Channel.Output.Result; output == nil || output.Status != "Revealed" {
		t.Fatalf("Program Output at completion = %+v, want Revealed", output)
	}
	if _, err := fixture.Sessions.End(
		t.Context(), fixture.Actor, fixture.EndInput(t, ceremonyID(fixture)),
	); err != nil {
		t.Fatalf("End at the completion instant: %v", err)
	}
}

// TestDisplayAssignmentUsesTheWriterClock covers the first of two
// consumers until cleared, so the Reveal of A runs. The Assignment that
// moves the second consumer to another view arrives at T+1 s and gets the
// writer at T+2 s. A pauses from T+2 s.
func TestDisplayAssignmentUsesTheWriterClock(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	first := fixture.AddProgramDisplayAt(t, "Hall 0")
	second := fixture.AddProgramDisplayAt(t, "Hall 0")
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	activateReplace(t, fixture, store.DisplayOverrideTarget{Type: store.DisplayOverrideTargetDisplay, ID: first}, 0)
	service, err := displays.New(fixture.Storage, displays.Config{
		Now: fixture.Clock.Now, Random: rand.Reader, EnrollmentTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}
	appliedAt := startedAt.Add(2 * time.Second)
	whileTheWriterIsHeld(t, fixture, startedAt.Add(time.Second), appliedAt, func() error {
		_, assignErr := service.Assign(t.Context(), fixture.Actor, displays.AssignInput{
			DisplayID: second, EventID: fixture.EventID,
			LocationID: fixture.LocationID(t, "Hall 0"), ViewKey: "event-overview",
			DisplayGroupKeys: []string{"main"}, CommandID: fixture.CommandID("assign"),
		})
		return assignErr
	})
	requirePausedAt(t, fixture, appliedAt)
}

// TestSessionStartUsesTheWriterClock covers the consumer in L until
// cleared. The Start of the Competition in M arrives at T+1 s and gets the
// writer at T+2 s. Only the covered consumer then shows the Ceremony, and
// A pauses from T+2 s.
func TestSessionStartUsesTheWriterClock(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{SecondHall: true})
	fixture.AddProgramDisplayAt(t, "Hall 0")
	fixture.AddProgramDisplayAt(t, "Hall M")
	activateReplace(t, fixture, store.DisplayOverrideTarget{
		Type: store.DisplayOverrideTargetLocation, ID: fixture.LocationID(t, "Hall 0"),
	}, 0)
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	appliedAt := startedAt.Add(2 * time.Second)
	whileTheWriterIsHeld(t, fixture, startedAt.Add(time.Second), appliedAt, func() error {
		_, startErr := fixture.Sessions.Start(t.Context(), fixture.Actor, sessioncontrol.StartInput{
			EventID: fixture.EventID, SessionID: fixture.SecondHallCompetition,
			CommandID: fixture.CommandID("start-competition"),
		})
		return startErr
	})
	requirePausedAt(t, fixture, appliedAt)
}

// TestEventActivationUsesTheWriterClock pauses A from T under an Override
// until cleared. Another Event becomes active at T+0.5 s, so A resumes.
// The activation of the Event of A arrives at T+1 s and gets the writer at
// T+2 s, so A pauses again from T+2 s.
func TestEventActivationUsesTheWriterClock(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	activateReplace(t, fixture, programChannelTarget(fixture), 0)
	eventService, err := events.New(fixture.Storage, fixture.Clock.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Event service: %v", err)
	}
	other, err := eventService.Create(t.Context(), fixture.Actor, events.CreateInput{
		Name: "Other Event", PlannedStartDate: "2026-09-21",
		PlannedEndDate: "2026-09-23", Timezone: "Europe/Berlin",
		EventLocale: "de-DE", EventDayBoundary: "06:00",
		CommandID: fixture.CommandID("create-other-event"),
	})
	if err != nil {
		t.Fatalf("create the other Event: %v", err)
	}
	fixture.Clock.Set(startedAt.Add(500 * time.Millisecond))
	activateEvent(t, fixture, other.ID)
	service, err := activation.New(fixture.Storage, fixture.Clock.Now, nil, nil)
	if err != nil {
		t.Fatalf("create activation service: %v", err)
	}
	fixture.Clock.Set(startedAt.Add(time.Second))
	preflight, err := service.Preflight(t.Context(), fixture.Actor, fixture.EventID)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if len(preflight.Blockers) > 0 {
		t.Fatalf("preflight blockers = %+v", preflight.Blockers)
	}
	appliedAt := startedAt.Add(2 * time.Second)
	whileTheWriterIsHeld(t, fixture, startedAt.Add(time.Second), appliedAt, func() error {
		_, activateErr := service.Activate(t.Context(), fixture.Actor, activation.ActivateInput{
			EventID: fixture.EventID, CommandID: fixture.CommandID("activate"),
			Confirmation: preflight.Confirmation,
		})
		if errors.Is(activateErr, activation.ErrStalePreflight) {
			return errors.New("stale preflight")
		}
		return activateErr
	})
	requirePausedAt(t, fixture, appliedAt)
}
