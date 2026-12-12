package displays

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/store"
)

// cachingProjector models the degraded snapshot cache of the Override
// service. Each call reads the Assignment that the store holds at that
// moment, and while storage is healthy it writes that read to the cache.
// When storage is degraded it returns the cache. When pauseNext is set, the
// next call reports its read on paused and waits for resume before its
// cache write.
type cachingProjector struct {
	mu         sync.Mutex
	assignment store.DisplaySnapshotState
	cache      *store.DisplaySnapshotState
	writes     []string
	degraded   bool
	pauseNext  bool
	paused     chan struct{}
	resume     chan struct{}
}

func (projector *cachingProjector) ProjectDisplaySnapshot(
	_ string,
	_ store.DisplaySnapshotState,
	_ error,
	_ time.Time,
) (store.DisplaySnapshotState, error) {
	projector.mu.Lock()
	if projector.degraded {
		defer projector.mu.Unlock()
		return *projector.cache, nil
	}
	read := projector.assignment
	pause := projector.pauseNext
	projector.pauseNext = false
	projector.mu.Unlock()
	if pause {
		projector.paused <- struct{}{}
		<-projector.resume
	}
	projector.mu.Lock()
	defer projector.mu.Unlock()
	projector.cache = &read
	projector.writes = append(projector.writes, read.ViewKey)
	return read, nil
}

func (projector *cachingProjector) set(update func(*cachingProjector)) {
	projector.mu.Lock()
	defer projector.mu.Unlock()
	update(projector)
}

// TestCurrentCannotReturnTheDegradedCacheToAnOlderAssignment guards the
// shared capture lock (final review, blocker 2). An entry or event stream
// capture reads Crew Overview Assignment A and pauses. The Display is then
// assigned to public Location Signage B, and a frame of B is captured.
// The paused capture must not write A over B in the degraded cache, so a
// public Display never shows the Crew Only Session of its former
// Assignment.
func TestCurrentCannotReturnTheDegradedCacheToAnOlderAssignment(t *testing.T) {
	at := frameFixtureAt
	crewOnly := scheduledDisplaySession(43, "Soundcheck", at.Add(30*time.Minute), at.Add(time.Hour), 7)
	crewOnly.AudienceVisibility = "CrewOnly"
	public := scheduledDisplaySession(42, "Workshop", at.Add(time.Hour), at.Add(2*time.Hour), 7)
	assignmentA := store.DisplaySnapshotState{
		Display:       store.Display{ID: 3, Name: "Main Hall Left"},
		ActiveEventID: 1, EventName: "Beamers Conference", EventTimezone: "Europe/Berlin",
		EventDayBoundary: "06:00", ActivationGeneration: 2, PublishedRevision: 5,
		LocationID: 7, LocationName: "Main Hall", ViewKey: displayviews.CrewOverview,
		Sessions: []store.DisplaySessionState{crewOnly, public},
	}
	assignmentB := assignmentA
	assignmentB.ViewKey = displayviews.LocationSignage
	assignmentB.Sessions = slices.Clone(assignmentA.Sessions)

	projector := &cachingProjector{
		assignment: assignmentA, pauseNext: true,
		paused: make(chan struct{}, 1), resume: make(chan struct{}),
	}
	service := newFrameTestService(t, func() time.Time { return at }, projector)
	contended := make(chan struct{}, 1)
	service.frameHook = func(ctx context.Context, point string) {
		if label, _ := ctx.Value(captureLabel{}).(string); label == "B" && point == frameSeamContended {
			contended <- struct{}{}
		}
	}
	tickets := &fakeTickets{}
	credential := testDisplayCredential()

	type currentResult struct {
		snapshot Snapshot
		err      error
	}
	current := make(chan currentResult, 1)
	go func() {
		snapshot, err := service.Current(t.Context(), credential)
		current <- currentResult{snapshot: snapshot, err: err}
	}()
	<-projector.paused

	projector.set(func(projector *cachingProjector) { projector.assignment = assignmentB })
	type frameResult struct {
		frame Frame
		err   error
	}
	frameB := make(chan frameResult, 1)
	go func() {
		frame, err := service.Frame(context.WithValue(t.Context(), captureLabel{}, "B"), credential, tickets)
		frameB <- frameResult{frame: frame, err: err}
	}()
	var resultB frameResult
	select {
	case <-contended:
		// B waits for the paused capture. Let the paused capture finish.
		close(projector.resume)
		resultB = <-frameB
	case resultB = <-frameB:
		// B passed the paused capture. Let the paused capture write now.
		close(projector.resume)
	}
	if found := <-current; found.err != nil || found.snapshot.ViewKey != displayviews.CrewOverview {
		t.Fatalf("paused capture = %q, %v; want the Crew Overview read", found.snapshot.ViewKey, found.err)
	}
	if resultB.err != nil || !strings.Contains(resultB.frame.Main, "Workshop") {
		t.Fatalf("frame of Assignment B = %v", resultB.err)
	}

	projector.set(func(projector *cachingProjector) { projector.degraded = true })
	degraded, err := service.Frame(t.Context(), credential, tickets)
	if err != nil {
		t.Fatalf("degraded frame: %v", err)
	}
	projector.set(func(projector *cachingProjector) {
		if last := projector.writes[len(projector.writes)-1]; last != displayviews.LocationSignage {
			t.Errorf("cache writes %v end with %q, want the later Assignment", projector.writes, last)
		}
	})
	if degraded.Ticket.Sequence <= resultB.frame.Ticket.Sequence {
		t.Fatalf("degraded frame sequence %d is not after %d", degraded.Ticket.Sequence, resultB.frame.Ticket.Sequence)
	}
	if strings.Contains(degraded.Main, "Soundcheck") || degraded.Snapshot.ViewKey != displayviews.LocationSignage {
		t.Errorf("degraded frame of the public Display shows the former Crew Overview (view %q)", degraded.Snapshot.ViewKey)
	}
}
