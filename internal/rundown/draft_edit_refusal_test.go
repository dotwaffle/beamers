package rundown_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// refusedEdit runs a Draft edit that must be refused and asserts that it
// returns a validation error of the field and leaves the Draft revision,
// the Draft history, and the Session unchanged. A Session rule refusal
// names a Session field and the Session. Unknown or malformed structure
// keeps the references field.
func (harness *discardHarness) refusedEdit(field string, input rundown.EditDraftInput) {
	harness.t.Helper()
	revision, statuses, before := harness.revision(), harness.historyStatuses(), harness.draftSession()
	input.EventID = harness.eventID
	input.ExpectedDraftRevision = revision
	_, err := harness.commands.EditDraft(harness.t.Context(), harness.actor, input)
	var invalid *rundown.ValidationError
	if !errors.As(err, &invalid) || invalid.Field != field {
		harness.t.Fatalf("refused Draft edit = %v, want a %s validation error", err, field)
	}
	if field != "references" && (invalid.SessionID != harness.targetID || invalid.Rule == "") {
		harness.t.Errorf("refused Draft edit names Session %d and rule %q, want Session %d and its rule",
			invalid.SessionID, invalid.Rule, harness.targetID)
	}
	if after := harness.revision(); after != revision {
		harness.t.Errorf("Draft revision after the refused edit = %d, want %d", after, revision)
	}
	if after := harness.historyStatuses(); !slices.Equal(after, statuses) {
		harness.t.Errorf("Draft history after the refused edit = %v, want %v", after, statuses)
	}
	after := harness.draftSession()
	if after.Title != before.Title || after.Type != before.Type ||
		!after.SubmissionDeadline.Equal(before.SubmissionDeadline) || !slices.Equal(after.LaneIDs, before.LaneIDs) {
		harness.t.Errorf("Draft Session after the refused edit = %q %s %v %v, want %q %s %v %v",
			after.Title, after.Type, after.SubmissionDeadline, after.LaneIDs,
			before.Title, before.Type, before.SubmissionDeadline, before.LaneIDs)
	}
}

// addSecondLane adds a Lane in a new Location to the Session and returns
// the ID of the Lane.
func (harness *discardHarness) addSecondLane() int {
	harness.t.Helper()
	added, err := harness.commands.EditDraft(harness.t.Context(), harness.actor, rundown.EditDraftInput{
		EventID: harness.eventID, CommandID: harness.commandID("add-lane"), ExpectedDraftRevision: harness.revision(),
		Locations: []rundown.LocationDraftInput{{Ref: "side", Name: "Side Hall"}},
		Lanes:     []rundown.LaneDraftInput{{Ref: "second", Name: "Second Lane", Location: rundown.TargetRef{Ref: "side"}}},
		Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, AddLanes: []rundown.TargetRef{{Ref: "second"}}, UpdateFields: []string{"add_lanes"},
		}},
	})
	if err != nil {
		harness.t.Fatalf("add a second Lane: %v", err)
	}
	for _, change := range added.Changes {
		if change.TargetType == "Lane" {
			return change.TargetID
		}
	}
	harness.t.Fatalf("adding a Lane changed no Lane: %+v", added.Changes)
	return 0
}

// TestARefusedDraftEditWritesNothing pins that a Draft edit that the store
// refuses writes nothing but its rejection receipt.
func TestARefusedDraftEditWritesNothing(t *testing.T) {
	t.Run("remove the last Lane", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		first := harness.draftSession().LaneIDs[0]
		removal := rundown.EditDraftInput{
			CommandID: harness.commandID("remove-last-lane"),
			Sessions: []rundown.SessionDraftInput{{
				ID: harness.targetID, RemoveLanes: []rundown.TargetRef{{ID: first}}, UpdateFields: []string{"remove_lanes"},
			}},
		}
		harness.refusedEdit("sessions.lanes", removal)
		// With a second Lane the removal is valid, so only the recorded
		// rejection refuses the same command again.
		harness.addSecondLane()
		removal.EventID, removal.ExpectedDraftRevision = harness.eventID, harness.revision()-1
		_, err := harness.commands.EditDraft(t.Context(), harness.actor, removal)
		var invalid *rundown.ValidationError
		if !errors.As(err, &invalid) || invalid.Field != "sessions.lanes" || invalid.SessionID != harness.targetID {
			t.Errorf("retry of the refused edit = %v, want its recorded rejection", err)
		}
		if lanes := harness.draftSession().LaneIDs; !slices.Contains(lanes, first) {
			t.Errorf("Session Lanes after the retry = %v, want them to keep Lane %d", lanes, first)
		}
	})
	t.Run("remove each Lane in its own update of the Session", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		first := harness.draftSession().LaneIDs[0]
		second := harness.addSecondLane()
		harness.refusedEdit("sessions.lanes", rundown.EditDraftInput{
			CommandID: harness.commandID("remove-both-lanes"),
			Sessions: []rundown.SessionDraftInput{
				{ID: harness.targetID, RemoveLanes: []rundown.TargetRef{{ID: first}}, UpdateFields: []string{"remove_lanes"}},
				{ID: harness.targetID, RemoveLanes: []rundown.TargetRef{{ID: second}}, UpdateFields: []string{"remove_lanes"}},
			},
		})
	})
	t.Run("clear the deadline in a second update of the Session", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		harness.refusedEdit("sessions.submission_deadline", rundown.EditDraftInput{
			CommandID: harness.commandID("competition-without-deadline"),
			Sessions: []rundown.SessionDraftInput{
				{
					ID: harness.targetID, Type: rundown.SessionCompetition,
					SubmissionDeadline: time.Date(2026, 8, 20, 8, 0, 0, 0, time.UTC),
					UpdateFields:       []string{"type", "submission_deadline"},
				},
				{ID: harness.targetID, UpdateFields: []string{"submission_deadline"}},
			},
		})
	})
	t.Run("select a Lane change without a Lane", func(t *testing.T) {
		harness := newSessionTypeHarness(t)
		harness.refusedEdit("references", rundown.EditDraftInput{
			CommandID: harness.commandID("empty-lane-change"),
			Sessions: []rundown.SessionDraftInput{{
				ID: harness.targetID, Title: "Retitled", UpdateFields: []string{"title", "add_lanes"},
			}},
		})
	})
	for name, input := range map[string]rundown.EditDraftInput{
		"Location": {Locations: []rundown.LocationDraftInput{{ID: 1 << 20, Name: "Elsewhere", UpdateFields: []string{"name"}}}},
		"Lane":     {Lanes: []rundown.LaneDraftInput{{ID: 1 << 20, Name: "Elsewhere", UpdateFields: []string{"name"}}}},
		"Track":    {Tracks: []rundown.TrackDraftInput{{ID: 1 << 20, Name: "Elsewhere", UpdateFields: []string{"name"}}}},
	} {
		t.Run("rename a "+name+" of another Event", func(t *testing.T) {
			harness := newSessionTypeHarness(t)
			input.CommandID = harness.commandID("unknown-target")
			input.Sessions = []rundown.SessionDraftInput{{ID: harness.targetID, Title: "Retitled", UpdateFields: []string{"title"}}}
			harness.refusedEdit("references", input)
		})
	}
}

// TestADraftEditCanReplaceTheOnlyLane pins that the Lane check counts the
// Lanes that the edit adds, also when the edit creates them.
func TestADraftEditCanReplaceTheOnlyLane(t *testing.T) {
	harness := newSessionTypeHarness(t)
	first := harness.draftSession().LaneIDs[0]
	if _, err := harness.commands.EditDraft(t.Context(), harness.actor, rundown.EditDraftInput{
		EventID: harness.eventID, CommandID: harness.commandID("replace-lane"), ExpectedDraftRevision: harness.revision(),
		Locations: []rundown.LocationDraftInput{{Ref: "side", Name: "Side Hall"}},
		Lanes:     []rundown.LaneDraftInput{{Ref: "second", Name: "Second Lane", Location: rundown.TargetRef{Ref: "side"}}},
		Sessions: []rundown.SessionDraftInput{{
			ID: harness.targetID, AddLanes: []rundown.TargetRef{{Ref: "second"}}, RemoveLanes: []rundown.TargetRef{{ID: first}},
			UpdateFields: []string{"add_lanes", "remove_lanes"},
		}},
	}); err != nil {
		t.Fatalf("replace the only Lane: %v", err)
	}
	if lanes := harness.draftSession().LaneIDs; len(lanes) != 1 || lanes[0] == first {
		t.Errorf("Session Lanes = %v, want only the new Lane", lanes)
	}
}
