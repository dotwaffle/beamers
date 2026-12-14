package results_test

import (
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store"
)

// The tests in this file follow the schedules of issue 284. Each one uses
// the Reveal A of 3 s that starts at T. A pause of p seconds moves its
// completion to T+3+p s.

// activateReplace activates an Urgent Notice that replaces target at the
// clock value. A zero duration activates it until cleared.
func activateReplace(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	target store.DisplayOverrideTarget,
	duration time.Duration,
) store.DisplayOverride {
	t.Helper()
	ctx := fixture.Actor.Context(t.Context())
	transaction, err := fixture.Storage.BeginCommand(ctx)
	if err != nil {
		t.Fatalf("begin Override: %v", err)
	}
	defer func() { _ = transaction.Rollback() }()
	now := fixture.Clock.Now()
	activated, err := transaction.Displays().ActivatePriorityOverride(ctx, store.ActivatePriorityOverrideParams{
		EventID: fixture.EventID, Target: target,
		Kind: store.DisplayOverrideUrgentNotice, Presentation: store.DisplayOverrideReplace,
		Text: "Replace", Duration: duration, UntilCleared: duration == 0,
		Now: now, WriterAt: now,
	})
	if err != nil {
		t.Fatalf("activate Override: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Override: %v", err)
	}
	return activated
}

// clearOverride clears one Override at the clock value.
func clearOverride(t *testing.T, fixture *prizegivingtest.Fixture, found store.DisplayOverride) {
	t.Helper()
	ctx := fixture.Actor.Context(t.Context())
	transaction, err := fixture.Storage.BeginCommand(ctx)
	if err != nil {
		t.Fatalf("begin Override clear: %v", err)
	}
	defer func() { _ = transaction.Rollback() }()
	now := fixture.Clock.Now()
	if _, err = transaction.Displays().ClearDisplayOverride(
		ctx, fixture.EventID, found.ID, found.Revision, now, now, false,
	); err != nil {
		t.Fatalf("clear Override: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Override clear: %v", err)
	}
}

// assignDisplay moves one Display to a view that does not consume Program
// Output, at the clock value.
func assignDisplay(t *testing.T, fixture *prizegivingtest.Fixture, displayID int, locationName string) {
	t.Helper()
	ctx := fixture.Actor.Context(t.Context())
	transaction, err := fixture.Storage.BeginCommand(ctx)
	if err != nil {
		t.Fatalf("begin Display Assignment: %v", err)
	}
	defer func() { _ = transaction.Rollback() }()
	now := fixture.Clock.Now()
	if _, err = transaction.Displays().AssignDisplay(ctx, store.DisplayAssignment{
		DisplayID: displayID, EventID: fixture.EventID,
		LocationID: fixture.LocationID(t, locationName), ViewKey: "event-overview",
		DisplayGroupKeys: []string{"main"},
	}, now, now); err != nil {
		t.Fatalf("assign Display: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Display Assignment: %v", err)
	}
}

// outputAt reads the Program Output Result of the first Ceremony at at.
func outputAt(t *testing.T, fixture *prizegivingtest.Fixture, at time.Time) store.ProgramResult {
	t.Helper()
	channel, err := fixture.Storage.LoadProgramChannelAt(
		prizegivingtest.HostContext(t.Context()), fixture.EventID, ceremonyID(fixture), at,
	)
	if err != nil {
		t.Fatalf("load Program Channel: %v", err)
	}
	if channel.Output.Result == nil {
		t.Fatalf("Program Output = %+v, want a Result", channel.Output)
	}
	return *channel.Output.Result
}

// requireCompletion checks that the Reveal runs until completedAt and is
// Revealed at completedAt and later.
func requireCompletion(t *testing.T, fixture *prizegivingtest.Fixture, completedAt time.Time) {
	t.Helper()
	if early := outputAt(t, fixture, completedAt.Add(-time.Nanosecond)); early.Status != "Revealing" {
		t.Fatalf("Program Output just before %s = %s, want Revealing", completedAt, early.Status)
	}
	requireRevealed(t, fixture, completedAt)
}

// requireRevealed checks that the Reveal is Revealed at completedAt and
// later.
func requireRevealed(t *testing.T, fixture *prizegivingtest.Fixture, completedAt time.Time) {
	t.Helper()
	for _, at := range []time.Time{completedAt, completedAt.Add(time.Minute)} {
		if done := outputAt(t, fixture, at); done.Status != "Revealed" || !done.RevealCompletedAt.Equal(completedAt) {
			t.Fatalf("Program Output at %s = %s completed at %s, want Revealed at %s",
				at, done.Status, done.RevealCompletedAt, completedAt)
		}
	}
}

// revealingState returns the stored state of the Reveal of the first
// Ceremony.
func revealingState(t *testing.T, fixture *prizegivingtest.Fixture) prizegivingvalue.StageState {
	t.Helper()
	for _, state := range fixture.StoredStates(t, 0) {
		if !state.RevealStartedAt.IsZero() {
			return state
		}
	}
	t.Fatalf("no stored Reveal: %+v", fixture.StoredStates(t, 0))
	return prizegivingvalue.StageState{}
}

func programChannelTarget(fixture *prizegivingtest.Fixture) store.DisplayOverrideTarget {
	return store.DisplayOverrideTarget{Type: store.DisplayOverrideTargetProgramChannel, ID: ceremonyID(fixture)}
}

// TestRevealThatStartsUnderCoverageStartsPaused is gap 1. A full Override
// is active before A starts at T, and the clear at T+1 s resumes A.
func TestRevealThatStartsUnderCoverageStartsPaused(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.Take(t, 0)
	cover := activateReplace(t, fixture, programChannelTarget(fixture), 0)
	fixture.Act(t, 0, programcontrol.ResultReveal)
	startedAt := fixture.Clock.Now()
	if state := revealingState(t, fixture); !state.RevealPausedAt.Equal(startedAt) {
		t.Fatalf("stored Reveal = %+v, want paused at its start", state)
	}
	fixture.Clock.Set(startedAt.Add(time.Second))
	clearOverride(t, fixture, cover)
	requireCompletion(t, fixture, startedAt.Add(revealDuration+time.Second))
}

// TestCompletedRevealStaysRevealedAfterARoutingWrite is gap 2. Override A
// covers L until cleared and Override B covers M until T+2 s, so A pauses
// from T+1 s to T+2 s and completes at T+4 s. A Display Assignment at
// T+5 s leaves only the consumer in L, which A still covers. The write
// must not apply the new consumers to the past.
func TestCompletedRevealStaysRevealedAfterARoutingWrite(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{SecondHall: true})
	fixture.AddProgramDisplayAt(t, "Hall 0")
	secondDisplay := fixture.AddProgramDisplayAt(t, "Hall M")
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	fixture.Clock.Set(startedAt.Add(time.Second))
	activateReplace(t, fixture, store.DisplayOverrideTarget{
		Type: store.DisplayOverrideTargetLocation, ID: fixture.LocationID(t, "Hall 0"),
	}, 0)
	activateReplace(t, fixture, store.DisplayOverrideTarget{
		Type: store.DisplayOverrideTargetLocation, ID: fixture.LocationID(t, "Hall M"),
	}, time.Second)
	if state := revealingState(t, fixture); !state.RevealPausedAt.Equal(startedAt.Add(time.Second)) ||
		!state.RevealCoveredUntil.Equal(startedAt.Add(2*time.Second)) {
		t.Fatalf("stored Reveal = %+v, want paused from T+1 s until T+2 s", state)
	}
	completedAt := startedAt.Add(revealDuration + time.Second)
	requireCompletion(t, fixture, completedAt)
	fixture.Clock.Set(startedAt.Add(5 * time.Second))
	assignDisplay(t, fixture, secondDisplay, "Hall M")
	requireRevealed(t, fixture, completedAt)
	if state := revealingState(t, fixture); state.Status != prizegivingvalue.StageRevealed {
		t.Fatalf("stored Reveal = %+v, want Revealed", state)
	}
}

// TestCoverageWithNoOverrideWriteIsRecorded is gap 3. Override A covers L
// before T. A Competition starts in M at T+1 s, so only the consumer in L
// shows the Ceremony, and it ends at T+2 s. No Override write happens, and
// A pauses for 1 s.
func TestCoverageWithNoOverrideWriteIsRecorded(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{SecondHall: true})
	fixture.AddProgramDisplayAt(t, "Hall 0")
	fixture.AddProgramDisplayAt(t, "Hall M")
	activateReplace(t, fixture, store.DisplayOverrideTarget{
		Type: store.DisplayOverrideTargetLocation, ID: fixture.LocationID(t, "Hall 0"),
	}, 0)
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	if state := revealingState(t, fixture); !state.RevealPausedAt.IsZero() {
		t.Fatalf("stored Reveal = %+v, want not paused under partial coverage", state)
	}
	fixture.Clock.Set(startedAt.Add(time.Second))
	if _, err := fixture.Sessions.Start(t.Context(), fixture.Actor, sessioncontrol.StartInput{
		EventID: fixture.EventID, SessionID: fixture.SecondHallCompetition,
		CommandID: fixture.CommandID("start-competition"),
	}); err != nil {
		t.Fatalf("start the Competition in M: %v", err)
	}
	if state := revealingState(t, fixture); !state.RevealPausedAt.Equal(startedAt.Add(time.Second)) {
		t.Fatalf("stored Reveal = %+v, want paused from T+1 s", state)
	}
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	if _, err := fixture.Sessions.End(
		t.Context(), fixture.Actor, fixture.EndInput(t, fixture.SecondHallCompetition),
	); err != nil {
		t.Fatalf("end the Competition in M: %v", err)
	}
	requireCompletion(t, fixture, startedAt.Add(revealDuration+time.Second))
}

// TestOverlappingOverridesPauseUntilTheEarliestConsumerHorizon activates
// three Overrides at T+1 s: one on the Program Channel for 2 s, one on the
// first Display for 4 s, and one on the second Display for 3 s. The first
// Display stays covered until T+5 s and the second until T+4 s, so A
// pauses until T+4 s.
func TestOverlappingOverridesPauseUntilTheEarliestConsumerHorizon(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	first := fixture.AddProgramDisplayAt(t, "Hall 0")
	second := fixture.AddProgramDisplayAt(t, "Hall 0")
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	fixture.Clock.Set(startedAt.Add(time.Second))
	activateReplace(t, fixture, programChannelTarget(fixture), 2*time.Second)
	activateReplace(t, fixture, store.DisplayOverrideTarget{Type: store.DisplayOverrideTargetDisplay, ID: first}, 4*time.Second)
	activateReplace(t, fixture, store.DisplayOverrideTarget{Type: store.DisplayOverrideTargetDisplay, ID: second}, 3*time.Second)
	if state := revealingState(t, fixture); !state.RevealPausedAt.Equal(startedAt.Add(time.Second)) ||
		!state.RevealCoveredUntil.Equal(startedAt.Add(4*time.Second)) {
		t.Fatalf("stored Reveal = %+v, want paused from T+1 s until T+4 s", state)
	}
	requireCompletion(t, fixture, startedAt.Add(revealDuration+3*time.Second))
}

// TestRevealWithNoConsumersHasAFixedDeadline pauses A from T+1 s until
// cleared. At T+2 s the only consumer moves to another view, so A has no
// consumers and resumes. Each later read finds the same completion.
func TestRevealWithNoConsumersHasAFixedDeadline(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	display := fixture.AddProgramDisplayAt(t, "Hall 0")
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	fixture.Clock.Set(startedAt.Add(time.Second))
	activateReplace(t, fixture, programChannelTarget(fixture), 0)
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	assignDisplay(t, fixture, display, "Hall 0")
	if state := revealingState(t, fixture); !state.RevealPausedAt.IsZero() ||
		time.Duration(state.RevealPausedNanos) != time.Second {
		t.Fatalf("stored Reveal = %+v, want resumed after 1 s", state)
	}
	requireCompletion(t, fixture, startedAt.Add(revealDuration+time.Second))
}

// TestEventActivationReconcilesBothEvents pauses A from T under an
// Override until cleared. At T+1 s another Event becomes active, so the
// Event of A has no consumers and A resumes. At T+2 s the Event of A is
// active again, the Override still covers its consumer, and A pauses again.
func TestEventActivationReconcilesBothEvents(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.Take(t, 0)
	activateReplace(t, fixture, programChannelTarget(fixture), 0)
	fixture.Act(t, 0, programcontrol.ResultReveal)
	startedAt := fixture.Clock.Now()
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
	fixture.Clock.Set(startedAt.Add(time.Second))
	activateEvent(t, fixture, other.ID)
	if state := revealingState(t, fixture); !state.RevealPausedAt.IsZero() ||
		time.Duration(state.RevealPausedNanos) != time.Second {
		t.Fatalf("stored Reveal = %+v, want resumed when its Event is inactive", state)
	}
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	activateEvent(t, fixture, fixture.EventID)
	if state := revealingState(t, fixture); !state.RevealPausedAt.Equal(startedAt.Add(2*time.Second)) ||
		time.Duration(state.RevealPausedNanos) != time.Second {
		t.Fatalf("stored Reveal = %+v, want paused again from T+2 s", state)
	}
	if output := outputAt(t, fixture, startedAt.Add(time.Hour)); output.Status != "Revealing" {
		t.Fatalf("Program Output = %s, want Revealing while covered", output.Status)
	}
}

// activateEvent makes eventID the Active Event at the clock value.
func activateEvent(t *testing.T, fixture *prizegivingtest.Fixture, eventID int) {
	t.Helper()
	ctx := fixture.Actor.Context(t.Context())
	transaction, err := fixture.Storage.BeginCommand(ctx)
	if err != nil {
		t.Fatalf("begin Event activation: %v", err)
	}
	defer func() { _ = transaction.Rollback() }()
	if _, err = transaction.Events().ActivateEvent(
		ctx, eventID,
		fixture.Count(t, `SELECT revision FROM events WHERE id = ?`, eventID),
		fixture.Count(t, `SELECT published_revision FROM rundowns WHERE event_id = ?`, eventID),
		fixture.Count(t, `SELECT activation_generation FROM installations`),
		fixture.Clock.Now(),
	); err != nil {
		t.Fatalf("activate Event %d: %v", eventID, err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Event activation: %v", err)
	}
}
