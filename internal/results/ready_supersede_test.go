package results_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/results"
)

// TestAnEntryUpdateSupersedesReadyResults pins that an update of an Entry
// of the Competition turns a Ready Results Draft into a new revision that
// is not Ready, and that a review of the old revision is then refused.
func TestAnEntryUpdateSupersedesReadyResults(t *testing.T) {
	t.Parallel()
	storage, actor, eventID, _ := openPrizegivingApplicationTest(t)
	now := func() time.Time { return time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC) }
	_, competitionID := publishPrizegivingSessions(t, storage, actor, eventID, now)
	entries, err := competition.New(storage, now, nil, nil)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}
	entry, err := entries.CreateEntry(t.Context(), actor, competition.CreateEntryInput{
		EventID: eventID, SessionID: competitionID, CommandID: "create-entry", Name: "Aurora",
	})
	if err != nil {
		t.Fatalf("create Entry: %v", err)
	}
	// The Event has no default disposition, so the new Entry is Pending.
	entry, err = entries.ChangeDisposition(t.Context(), actor, competition.ChangeDispositionInput{
		EventID: eventID, SessionID: competitionID, EntryID: entry.ID, CommandID: "include-entry",
		ExpectedRevision: entry.Revision, Disposition: competition.DispositionIncluded,
	})
	if err != nil {
		t.Fatalf("include the Entry: %v", err)
	}
	service, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	saved, err := service.Save(t.Context(), actor, results.SaveInput{
		EventID: eventID, SessionID: competitionID, CommandID: "save-results",
		Disposition: results.Publish, Score: results.ScorePolicy{Type: results.None},
		Standings: []results.Standing{{EntryID: entry.ID, Standing: results.Unplaced, DisplayOrder: 1}},
	})
	if err != nil || saved.Revision != 1 || saved.Ready {
		t.Fatalf("save the Results Draft = %+v, %v", saved, err)
	}
	ready, err := service.MarkReady(t.Context(), actor, results.MarkReadyInput{
		EventID: eventID, SessionID: competitionID, CommandID: "ready-results", ExpectedRevision: saved.Revision,
	})
	if err != nil || !ready.Ready || ready.Revision != saved.Revision {
		t.Fatalf("mark the Results Ready = %+v, %v", ready, err)
	}

	if _, err = entries.UpdateEntry(t.Context(), actor, competition.UpdateEntryInput{
		EventID: eventID, SessionID: competitionID, EntryID: entry.ID,
		CommandID: "rename-entry", ExpectedRevision: entry.Revision, Name: "Renamed Aurora",
	}); err != nil {
		t.Fatalf("update the reviewed Entry: %v", err)
	}
	superseded, err := service.Get(t.Context(), actor, eventID, competitionID)
	if err != nil || superseded.Revision != ready.Revision+1 || superseded.Ready {
		t.Fatalf("Results Draft after the Entry update = %+v, %v, want revision %d not Ready", superseded, err, ready.Revision+1)
	}
	if _, err = service.MarkReady(t.Context(), actor, results.MarkReadyInput{
		EventID: eventID, SessionID: competitionID, CommandID: "stale-ready", ExpectedRevision: ready.Revision,
	}); !errors.Is(err, results.ErrRevisionConflict) {
		t.Fatalf("review of the superseded revision = %v, want %v", err, results.ErrRevisionConflict)
	}
}
