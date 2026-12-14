package overrides

import (
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/store"
)

// TestRestartDoesNotReuseADegradedEmergencyID gives a degraded Emergency
// Alert an ID in one process, which then exits before recovery. The next
// process reserves its own block. A durable Override and the next degraded
// alert both get IDs above the block of the first process, so a client
// that holds the first ID cannot name another alert with it.
func TestRestartDoesNotReuseADegradedEmergencyID(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	first := newOverrideService(t, fixture)
	lost := acceptDegradedAlert(t, fixture, first, startedAt)
	if lost.ID <= first.degradedIDLimit-degradedEmergencyIDBlock || lost.ID > first.degradedIDLimit {
		t.Fatalf("degraded Emergency Alert ID = %d, want inside the reserved block ending at %d",
			lost.ID, first.degradedIDLimit)
	}

	second := newOverrideService(t, fixture)
	if second.nextDegradedID < first.degradedIDLimit {
		t.Fatalf("next process ID floor = %d, want at least %d", second.nextDegradedID, first.degradedIDLimit)
	}
	durable, err := second.ActivateUrgentNotice(t.Context(), fixture.Actor, PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Banner", Presentation: string(store.DisplayOverrideOverlay), DurationSeconds: 60,
		CommandID: fixture.CommandID("durable-notice"),
	})
	if err != nil {
		t.Fatalf("activate a durable Urgent Notice: %v", err)
	}
	if durable.ID <= second.degradedIDLimit {
		t.Fatalf("durable Override ID = %d, want above the reserved block ending at %d",
			durable.ID, second.degradedIDLimit)
	}
	reused := acceptDegradedAlert(t, fixture, second, startedAt)
	if reused.ID == lost.ID || reused.ID <= first.degradedIDLimit {
		t.Fatalf("next process degraded Emergency Alert ID = %d, want above %d and not %d",
			reused.ID, first.degradedIDLimit, lost.ID)
	}
	if reused.ID <= second.degradedIDLimit-degradedEmergencyIDBlock || reused.ID > second.degradedIDLimit {
		t.Fatalf("next process degraded Emergency Alert ID = %d, want inside its reserved block ending at %d",
			reused.ID, second.degradedIDLimit)
	}
}

// TestDegradedActivationStopsAtTheEndOfTheReservedBlock accepts a degraded
// activation with the last ID of the reserved block. The next degraded
// activation is refused, and nothing is queued for it, so no alert gets an
// ID outside the block.
func TestDegradedActivationStopsAtTheEndOfTheReservedBlock(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	input := previewDegradedAlert(t, fixture, service, startedAt)
	service.degradedMu.Lock()
	service.nextDegradedID = service.degradedIDLimit - 1
	service.degradedMu.Unlock()
	last, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil || last.ID != service.degradedIDLimit {
		t.Fatalf("degraded activation with the last ID = %+v, %v; want ID %d", last, err, service.degradedIDLimit)
	}
	clearDegradedAlert(t, fixture, service, last)
	service.degradedMu.Lock()
	queuedBefore := len(service.degradedPending)
	service.degradedMu.Unlock()
	input = previewDegradedAlert(t, fixture, service, startedAt)
	activated, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err == nil || !strings.Contains(err.Error(), "exhausted") {
		t.Fatalf("degraded activation after the block = %+v, %v; want an exhausted block", activated, err)
	}
	service.degradedMu.Lock()
	queued := len(service.degradedPending)
	service.degradedMu.Unlock()
	if queued != queuedBefore {
		t.Fatalf("queued commands = %d, want %d", queued, queuedBefore)
	}
}
