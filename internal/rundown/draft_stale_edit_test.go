package rundown_test

import (
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// staleEdit runs one Draft edit at the given base revision. It does not
// read the current revision, so the edit can be stale.
func (harness *discardHarness) staleEdit(name string, base int, input rundown.EditDraftInput) (rundown.EditDraftResult, error) {
	input.EventID, input.ExpectedDraftRevision = harness.eventID, base
	input.CommandID = harness.commandID(name)
	return harness.commands.EditDraft(harness.t.Context(), harness.actor, input)
}

// requireOverlap asserts that the error refuses a stale edit, names the
// current Draft revision and gives exactly one overlapping change of the
// fact, with its current value.
func requireOverlap(t *testing.T, err error, revision int, factKey, valueJSON string) {
	t.Helper()
	if !errors.Is(err, rundown.ErrDraftRevisionConflict) {
		t.Fatalf("stale edit error = %v, want %v", err, rundown.ErrDraftRevisionConflict)
	}
	var conflict *rundown.DraftRevisionConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("stale edit error = %T, want the conflict detail", err)
	}
	if conflict.CurrentDraftRevision != revision {
		t.Errorf("conflict Draft revision = %d, want %d", conflict.CurrentDraftRevision, revision)
	}
	if len(conflict.OverlappingChanges) != 1 {
		t.Fatalf("overlapping changes = %+v, want one", conflict.OverlappingChanges)
	}
	overlap := conflict.OverlappingChanges[0]
	if overlap.FactKey != factKey || overlap.CurrentValueJSON != valueJSON {
		t.Errorf("overlapping change = %s %s, want %s %s", overlap.FactKey, overlap.CurrentValueJSON, factKey, valueJSON)
	}
}

// TestAStaleDraftEditConflictsOnlyOnTheSameFact pins that a Draft edit
// from an old revision succeeds when no later change touches its fact,
// and that an edit of a fact that a later change set is refused with the
// current revision and the current value of that fact, also after that
// change is Published. A Publish of the title alone leaves the notes in the
// Draft, and an explicit selection of a Discarded change is refused.
func TestAStaleDraftEditConflictsOnlyOnTheSameFact(t *testing.T) {
	harness := newSessionFactHarness(t, rundown.SessionBreak, "title",
		func(session *rundown.SessionDraftInput, label string) { session.Title = label },
		func(session rundown.CrewSession) string { return session.Title },
		strconv.Quote)
	sessionID := harness.targetID
	edit := func(session rundown.SessionDraftInput) rundown.EditDraftInput {
		session.ID = sessionID
		return rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{session}}
	}
	base := harness.revision()

	title, err := harness.staleEdit("title", base, edit(rundown.SessionDraftInput{Title: "Updated", UpdateFields: []string{"title"}}))
	if err != nil {
		t.Fatalf("edit the title: %v", err)
	}
	notes, err := harness.staleEdit("notes", base, edit(rundown.SessionDraftInput{CrewNotes: "cue notes", UpdateFields: []string{"crew_notes"}}))
	if err != nil {
		t.Fatalf("stale edit of a different fact: %v", err)
	}
	if notes.DraftRevision != title.DraftRevision+1 {
		t.Errorf("Draft revisions = %d then %d, want consecutive", title.DraftRevision, notes.DraftRevision)
	}

	_, err = harness.staleEdit("conflicting-title", base, edit(rundown.SessionDraftInput{Title: "Lost", UpdateFields: []string{"title"}}))
	requireOverlap(t, err, notes.DraftRevision, "title", `"Updated"`)
	if got := harness.revision(); got != notes.DraftRevision {
		t.Errorf("Draft revision after the refusal = %d, want %d", got, notes.DraftRevision)
	}
	harness.check("refused stale title", "Updated", "D")

	harness.publishSelection(title.Changes[0].ID)
	harness.check("Publish the title", "Updated", "Updated")
	if published, _ := harness.publishedSession(sessionID); published.CrewNotes != "" {
		t.Errorf("Published crew notes = %q, want the unselected notes left in the Draft", published.CrewNotes)
	}
	_, err = harness.staleEdit("stale-after-publish", base, edit(rundown.SessionDraftInput{Title: "Lost", UpdateFields: []string{"title"}}))
	requireOverlap(t, err, harness.revision(), "title", `"Updated"`)
	if failures := harness.preview(notes.Changes[0].ID).ValidationFailures; len(failures) != 0 {
		t.Errorf("unselected notes preview failures = %q, want the notes still Effective", failures)
	}

	harness.discard(notes.Changes[0].ID)
	if failures := harness.preview(notes.Changes[0].ID).ValidationFailures; len(failures) == 0 {
		t.Error("preview of a Discarded change has no failure, want the selection refused")
	}
}

// TestStaleMembershipEditsConflictPerLane pins that each Lane membership
// of a Session is its own Draft fact. Stale removals of two different
// Lanes both succeed, a stale removal of the same Lane is refused, and a
// Revert of a removal brings the Draft creation of the Lane into the
// Publish closure.
func TestStaleMembershipEditsConflictPerLane(t *testing.T) {
	harness := newSessionFactHarness(t, rundown.SessionBreak, "title",
		func(session *rundown.SessionDraftInput, label string) { session.Title = label },
		func(session rundown.CrewSession) string { return session.Title },
		strconv.Quote)
	sessionID := harness.targetID
	added := harness.editDraft(rundown.EditDraftInput{
		Locations: []rundown.LocationDraftInput{{Ref: "hall-two", Name: "Hall Two"}, {Ref: "hall-three", Name: "Hall Three"}},
		Lanes: []rundown.LaneDraftInput{
			{Ref: "two", Name: "Lane Two", Location: rundown.TargetRef{Ref: "hall-two"}},
			{Ref: "three", Name: "Lane Three", Location: rundown.TargetRef{Ref: "hall-three"}},
		},
		Sessions: []rundown.SessionDraftInput{{
			ID: sessionID, AddLanes: []rundown.TargetRef{{Ref: "two"}, {Ref: "three"}}, UpdateFields: []string{"add_lanes"},
		}},
	})
	var laneIDs, laneCreations []int
	for _, change := range added {
		if change.Kind == "CreateLane" {
			laneIDs = append(laneIDs, change.TargetID)
			laneCreations = append(laneCreations, change.ID)
		}
	}
	if len(laneIDs) != 2 {
		t.Fatalf("created Lanes = %v, want two", laneIDs)
	}
	removal := func(laneID int) rundown.EditDraftInput {
		return rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
			ID: sessionID, RemoveLanes: []rundown.TargetRef{{ID: laneID}}, UpdateFields: []string{"remove_lanes"},
		}}}
	}
	base := harness.revision()

	first, err := harness.staleEdit("remove-two", base, removal(laneIDs[0]))
	if err != nil {
		t.Fatalf("remove Lane Two: %v", err)
	}
	second, err := harness.staleEdit("remove-three", base, removal(laneIDs[1]))
	if err != nil {
		t.Fatalf("stale removal of a different Lane: %v", err)
	}
	if second.DraftRevision != first.DraftRevision+1 {
		t.Errorf("Draft revisions = %d then %d, want consecutive", first.DraftRevision, second.DraftRevision)
	}
	_, err = harness.staleEdit("repeat-remove-two", base, removal(laneIDs[0]))
	requireOverlap(t, err, second.DraftRevision, "lanes:"+strconv.Itoa(laneIDs[0]), "false")

	reverted, err := harness.history("revert", first.Changes[0].ID)
	if err != nil || len(reverted.Changes) != 1 {
		t.Fatalf("revert the removal of Lane Two = %+v, %v", reverted, err)
	}
	preview := harness.preview(reverted.Changes[0].ID)
	if !slices.Contains(preview.AutoIncludedChangeIDs, laneCreations[0]) {
		t.Errorf("auto-included changes = %v, want the creation of Lane Two (change %d)", preview.AutoIncludedChangeIDs, laneCreations[0])
	}
}
