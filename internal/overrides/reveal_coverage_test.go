package overrides

import (
	"sync"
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
	holder := fixture.HoldWriter(t)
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
	prizegivingtest.AwaitSignal(t, arrived, done)
	prizegivingtest.WaitForWriterWait(t, done)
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

// acceptDegradedAlertAndClear accepts a degraded Emergency Alert at T+1 s
// and its clear at T+2 s. Both stay in the degraded state. It returns the
// input of the clear.
func acceptDegradedAlertAndClear(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	service *Service,
	startedAt time.Time,
) ClearInput {
	t.Helper()
	activated := acceptDegradedAlert(t, fixture, service, startedAt)
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	return clearDegradedAlert(t, fixture, service, activated)
}

// clearDegradedAlert accepts the degraded clear of activated at the clock
// value, and returns its input.
func clearDegradedAlert(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	service *Service,
	activated Override,
) ClearInput {
	t.Helper()
	input := ClearInput{
		EventID: fixture.EventID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
		Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: fixture.CommandID("degraded-clear"),
	}
	if _, err := service.Clear(t.Context(), fixture.Actor, input); err != nil {
		t.Fatalf("clear degraded Emergency Alert: %v", err)
	}
	return input
}

// acceptDegradedAlert accepts a degraded Emergency Alert at T+1 s.
func acceptDegradedAlert(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	service *Service,
	startedAt time.Time,
) Override {
	t.Helper()
	input := previewDegradedAlert(t, fixture, service, startedAt)
	fixture.Clock.Set(startedAt.Add(time.Second))
	activated, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("activate degraded Emergency Alert: %v", err)
	}
	return activated
}

// previewDegradedAlert caches the Program Display, marks storage degraded,
// and previews a degraded Emergency Alert for the Event. It returns the
// confirmed input of the alert, with a new command ID.
func previewDegradedAlert(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	service *Service,
	startedAt time.Time,
) PriorityInput {
	t.Helper()
	if _, err := service.ProjectDisplaySnapshot("program-display", store.DisplaySnapshotState{
		Display: store.Display{ID: 1, Name: "Program"}, ActiveEventID: fixture.EventID,
		LocationID: fixture.LocationID(t, "Hall 0"), ViewKey: "competition-output",
	}, nil, startedAt); err != nil {
		t.Fatalf("cache the Program Display: %v", err)
	}
	service.markDegraded(nil)
	input := PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Evacuate", Confirmed: true, ConfirmationMethod: "Keyboard",
		CommandID: fixture.CommandID("degraded-emergency"),
	}
	preview, err := service.PreviewEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("preview degraded Emergency Alert: %v", err)
	}
	input.PreviewFingerprint = preview.ConfirmationFingerprint
	return input
}

// TestInterruptedDegradedRecoveryAddsNoCoverage accepts a degraded
// Emergency Alert and its clear while storage fails. Recovery persists the
// activation and stops before the clear. An unrelated write that
// reconciles in that window must not count the alert, because the
// synchronized degraded state already holds its clear.
func TestInterruptedDegradedRecoveryAddsNoCoverage(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	clearInput := acceptDegradedAlertAndClear(t, fixture, service, startedAt)
	var err error

	fixture.Clock.Set(startedAt.Add(2500 * time.Millisecond))
	// One step of Recover: the activation persists, and the clear stays
	// queued.
	service.degradedMu.Lock()
	first := service.degradedPending[0]
	service.degradedMu.Unlock()
	if first.kind != degradedActivate {
		t.Fatalf("first queued command = %+v, want the activation", first)
	}
	if err = service.persistDegradedCommand(t.Context(), first); err != nil {
		t.Fatalf("persist the degraded activation: %v", err)
	}
	service.degradedMu.Lock()
	service.degradedPending = service.degradedPending[1:]
	service.degradedMu.Unlock()
	if state := revealState(t, fixture); !state.RevealPausedAt.IsZero() {
		t.Fatalf("stored Reveal after the activation = %+v, want not paused", state)
	}
	// The clear and its evidence committed with the activation, so no
	// stop between the two queued commands leaves a clear with no receipt.
	requireDegradedClearEvidence(t, fixture, clearInput)
	// An unrelated write reconciles while recovery is stopped.
	ctx := fixture.Actor.Context(t.Context())
	transaction, err := fixture.Storage.BeginCommand(ctx)
	if err != nil {
		t.Fatalf("begin Technical Difficulties: %v", err)
	}
	writeAt := startedAt.Add(2600 * time.Millisecond)
	if _, err = transaction.Displays().ActivateTechnicalDifficulties(ctx, store.ActivateTechnicalDifficultiesParams{
		EventID: fixture.EventID, TargetGroupKey: "crew", UntilCleared: true,
		Now: writeAt, WriterAt: writeAt,
	}); err != nil {
		_ = transaction.Rollback()
		t.Fatalf("activate Technical Difficulties: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Technical Difficulties: %v", err)
	}
	if state := revealState(t, fixture); !state.RevealPausedAt.IsZero() {
		t.Fatalf("stored Reveal after an unrelated write = %+v, want not paused", state)
	}
	if recovered, recoverErr := service.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("finish recovery = %t, %v", recovered, recoverErr)
	}
	if state := revealState(t, fixture); !state.RevealPausedAt.IsZero() || state.RevealPausedNanos != 0 {
		t.Fatalf("stored Reveal after recovery = %+v, want never paused", state)
	}
}

// TestRecoverPersistsADegradedAlertAndItsClearWithNoPause runs the real
// recovery with the activation and its clear both in the degraded state.
// The activation persists already cleared, the clear persists as a repeat,
// and the Reveal never pauses.
func TestRecoverPersistsADegradedAlertAndItsClearWithNoPause(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	clearInput := acceptDegradedAlertAndClear(t, fixture, service, startedAt)
	fixture.Clock.Set(startedAt.Add(2500 * time.Millisecond))
	// Each clock read moves the clock, so a pause between the two persists
	// has a length.
	service.now = func() time.Time { return fixture.Clock.Add(100 * time.Millisecond) }
	if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, err)
	}
	if state := revealState(t, fixture); !state.RevealPausedAt.IsZero() || state.RevealPausedNanos != 0 {
		t.Fatalf("stored Reveal after recovery = %+v, want never paused", state)
	}
	if revision := fixture.Count(t,
		`SELECT revision FROM display_overrides WHERE id = ? AND cleared_at IS NOT NULL`, clearInput.OverrideID,
	); revision != 2 {
		t.Fatalf("persisted degraded Emergency Alert revision = %d, want cleared at 2", revision)
	}
	requireDegradedClearEvidence(t, fixture, clearInput)
	replayed, err := service.Clear(t.Context(), fixture.Actor, clearInput)
	if err != nil || replayed.Revision != 2 || replayed.ClearedAt.IsZero() {
		t.Fatalf("replay of the clear after recovery = %+v, %v; want the recorded clear", replayed, err)
	}
	requireDegradedClearEvidence(t, fixture, clearInput)
}

// requireDegradedClearEvidence checks that the clear has one Command
// Receipt and one Audit Entry.
func requireDegradedClearEvidence(t *testing.T, fixture *prizegivingtest.Fixture, input ClearInput) {
	t.Helper()
	if receipts := fixture.Count(t,
		`SELECT COUNT(*) FROM command_receipts WHERE command_id = ?`, input.CommandID,
	); receipts != 1 {
		t.Fatalf("Command Receipts of the clear = %d, want 1", receipts)
	}
	if audits := fixture.Count(t,
		`SELECT COUNT(*) FROM audit_entries WHERE action = 'ClearDisplayOverride'`,
	); audits != 1 {
		t.Fatalf("Audit Entries of the clear = %d, want 1", audits)
	}
}

// TestDegradedClearAcceptedDuringTheWriterWaitIsPaired accepts a degraded
// Emergency Alert. Recovery picks the activation and waits for the writer.
// A clear is accepted during that wait. The persist reads the pending clear
// after it holds the writer, so the activation and the clear commit
// together and the Reveal never pauses.
func TestDegradedClearAcceptedDuringTheWriterWaitIsPaired(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	activated := acceptDegradedAlert(t, fixture, service, startedAt)

	reached, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(release)
	degradedPersistHook = func(pending degradedCommand) {
		if pending.kind == degradedActivate {
			close(reached)
			<-proceed
		}
	}
	t.Cleanup(func() { degradedPersistHook = nil })
	// Each clock read moves the clock, so a wrong pause has a length.
	service.now = func() time.Time { return fixture.Clock.Add(100 * time.Millisecond) }
	done := make(chan error, 1)
	go func() {
		_, err := service.Recover(t.Context())
		done <- err
	}()
	prizegivingtest.AwaitSignal(t, reached, done)
	holder := fixture.HoldWriter(t)
	release()
	prizegivingtest.WaitForWriterWait(t, done)
	clearInput := clearDegradedAlert(t, fixture, service, activated)
	_ = holder.Rollback()
	if err := <-done; err != nil {
		t.Fatalf("recover: %v", err)
	}
	if state := revealState(t, fixture); !state.RevealPausedAt.IsZero() || state.RevealPausedNanos != 0 {
		t.Fatalf("stored Reveal after recovery = %+v, want never paused", state)
	}
	requireDegradedClearEvidence(t, fixture, clearInput)
}

// TestDurableClearReceiptWinsOverTheDegradedClear accepts a degraded clear
// whose command ID an earlier durable command already used. The durable
// record wins: the clear is not paired, the alert persists active, and the
// Reveal pauses from the persist time. The clear then records its conflict
// on its own path.
func TestDurableClearReceiptWinsOverTheDegradedClear(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	fixture.TakeAndReveal(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	usedCommandID := fixture.CommandID("used")
	if _, err := service.ActivateUrgentNotice(t.Context(), fixture.Actor, PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Banner", Presentation: string(store.DisplayOverrideOverlay), DurationSeconds: 60,
		CommandID: usedCommandID,
	}); err != nil {
		t.Fatalf("activate the Urgent Notice: %v", err)
	}
	activated := acceptDegradedAlert(t, fixture, service, startedAt)
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	if _, err := service.Clear(t.Context(), fixture.Actor, ClearInput{
		EventID: fixture.EventID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
		Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: usedCommandID,
	}); err != nil {
		t.Fatalf("clear degraded Emergency Alert: %v", err)
	}
	fixture.Clock.Set(startedAt.Add(2500 * time.Millisecond))
	if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, err)
	}
	if revision := fixture.Count(t,
		`SELECT revision FROM display_overrides WHERE id = ? AND cleared_at IS NULL`, activated.ID,
	); revision != 1 {
		t.Fatalf("persisted degraded Emergency Alert revision = %d, want active at 1", revision)
	}
	requirePausedFrom(t, fixture, startedAt.Add(2500*time.Millisecond))
}

func requirePausedFrom(t *testing.T, fixture *prizegivingtest.Fixture, pausedAt time.Time) {
	t.Helper()
	if state := revealState(t, fixture); !state.RevealPausedAt.Equal(pausedAt) {
		t.Fatalf("stored Reveal = %+v, want paused from %s", state, pausedAt)
	}
}
