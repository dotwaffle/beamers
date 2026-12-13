package rundown_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// validCreation returns a Session creation on the Lane that the edit
// creates with the reference "lane".
func validCreation() rundown.SessionDraftInput {
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	return rundown.SessionDraftInput{
		Ref: "talk", Title: "Talk", Type: rundown.SessionBreak,
		AudienceVisibility: rundown.AudiencePublic, PlannedStart: start, PlannedEnd: start.Add(time.Hour),
		TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
		StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
		Lanes: []rundown.TargetRef{{Ref: "lane"}},
	}
}

// validCreationEdit returns an edit that creates a Location, a Lane in it
// and the Session.
func validCreationEdit(session rundown.SessionDraftInput) rundown.EditDraftInput {
	return rundown.EditDraftInput{
		EventID: 1, CommandID: "create",
		Locations: []rundown.LocationDraftInput{{Ref: "hall", Name: "Hall"}},
		Lanes:     []rundown.LaneDraftInput{{Ref: "lane", Name: "Lane", Location: rundown.TargetRef{Ref: "hall"}}},
		Sessions:  []rundown.SessionDraftInput{session},
	}
}

func requireValidationField(t *testing.T, err error, field string) {
	t.Helper()
	var invalid *rundown.ValidationError
	if !errors.As(err, &invalid) || invalid.Field != field {
		t.Fatalf("error = %v, want a %s validation error", err, field)
	}
}

// TestValidateEditDraftAppliesEveryRuleToACreation pins that a creation is
// checked with the whole rule set, so a creation that breaks a text limit
// is a validation error, and that a Location inferred from a Lane counts.
func TestValidateEditDraftAppliesEveryRuleToACreation(t *testing.T) {
	if _, err := rundown.ValidateEditDraft(validCreationEdit(validCreation())); err != nil {
		t.Fatalf("validate a creation with an inferred Location: %v", err)
	}
	for field, change := range map[string]func(*rundown.SessionDraftInput){
		"sessions.public_details": func(s *rundown.SessionDraftInput) { s.PublicDetails = strings.Repeat("p", 10001) },
		"sessions.crew_notes":     func(s *rundown.SessionDraftInput) { s.CrewNotes = strings.Repeat("c", 10001) },
		"sessions.speaker":        func(s *rundown.SessionDraftInput) { s.Speaker = strings.Repeat("s", 201) },
		"sessions.planned_end":    func(s *rundown.SessionDraftInput) { s.PlannedEnd = s.PlannedStart },
		"sessions.lanes":          func(s *rundown.SessionDraftInput) { s.Lanes = nil },
	} {
		t.Run(field, func(t *testing.T) {
			session := validCreation()
			change(&session)
			_, err := rundown.ValidateEditDraft(validCreationEdit(session))
			requireValidationField(t, err, field)
		})
	}
}

// TestValidateEditDraftRefusesNegativeIDs pins that no entity and no
// nested reference of an edit can carry a negative ID. A negative ID
// names neither a creation nor an existing identity, so the store would
// read it as a creation and skip the update rules.
func TestValidateEditDraftRefusesNegativeIDs(t *testing.T) {
	update := func(session rundown.SessionDraftInput) rundown.EditDraftInput {
		session.ID = 7
		if session.UpdateFields == nil {
			session.UpdateFields = []string{"title"}
			session.Title = "Retitled"
		}
		return rundown.EditDraftInput{
			EventID: 1, CommandID: "update",
			Locations: []rundown.LocationDraftInput{{Ref: "hall", Name: "Hall"}},
			Lanes:     []rundown.LaneDraftInput{{Ref: "lane", Name: "Lane", Location: rundown.TargetRef{Ref: "hall"}}},
			Sessions:  []rundown.SessionDraftInput{session},
		}
	}
	tests := map[string]struct {
		input rundown.EditDraftInput
		field string
	}{
		"Session": {func() rundown.EditDraftInput {
			edit := validCreationEdit(validCreation())
			edit.Sessions[0].ID, edit.Sessions[0].Ref = -1, ""
			return edit
		}(), "sessions.id"},
		"Location": {rundown.EditDraftInput{EventID: 1, CommandID: "location", Locations: []rundown.LocationDraftInput{
			{ID: -1, Name: "Hall", UpdateFields: []string{"name"}},
		}}, "locations.id"},
		"Lane": {rundown.EditDraftInput{EventID: 1, CommandID: "lane", Lanes: []rundown.LaneDraftInput{
			{ID: -1, Name: "Lane", UpdateFields: []string{"name"}},
		}}, "lanes.id"},
		"Track": {rundown.EditDraftInput{EventID: 1, CommandID: "track", Tracks: []rundown.TrackDraftInput{
			{ID: -1, Name: "Track", UpdateFields: []string{"name"}},
		}}, "tracks.id"},
		"Lane Location": {rundown.EditDraftInput{EventID: 1, CommandID: "lane-location", Lanes: []rundown.LaneDraftInput{
			{ID: 5, Name: "Lane", Location: rundown.TargetRef{ID: -1, Ref: "hall"}, UpdateFields: []string{"name"}},
		}}, "lanes.location"},
		"added Lane with a reference": {update(rundown.SessionDraftInput{
			AddLanes: []rundown.TargetRef{{ID: -1, Ref: "lane"}}, UpdateFields: []string{"add_lanes"},
		}), "sessions.lanes"},
		"added Location with a reference": {update(rundown.SessionDraftInput{
			AddLocations: []rundown.TargetRef{{ID: -1, Ref: "hall"}}, UpdateFields: []string{"add_locations"},
		}), "sessions.locations"},
		"removed Track": {update(rundown.SessionDraftInput{
			RemoveTracks: []rundown.TargetRef{{ID: -3}}, UpdateFields: []string{"remove_tracks"},
		}), "sessions.tracks"},
		"created Session Lane": {func() rundown.EditDraftInput {
			session := validCreation()
			session.Lanes = []rundown.TargetRef{{ID: -1, Ref: "lane"}}
			return validCreationEdit(session)
		}(), "sessions.lanes"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := rundown.ValidateEditDraft(test.input)
			requireValidationField(t, err, test.field)
		})
	}
}

// TestDraftEditRefusesANegativeReferenceInTwoUpdates runs the schedule
// that a negative ID made possible: one update replaces the only Lane or
// Location with a new one named by a reference and a negative ID, and a
// second update removes it by its reference alone.
func TestDraftEditRefusesANegativeReferenceInTwoUpdates(t *testing.T) {
	for _, family := range []string{"Lane", "Location"} {
		t.Run(family, func(t *testing.T) {
			harness := newSessionTypeHarness(t)
			current := harness.draftSession()
			input := rundown.EditDraftInput{
				EventID: harness.eventID, CommandID: harness.commandID("negative-" + family),
				ExpectedDraftRevision: harness.revision(),
				Locations:             []rundown.LocationDraftInput{{Ref: "side", Name: "Side Hall"}},
				Lanes:                 []rundown.LaneDraftInput{{Ref: "second", Name: "Second Lane", Location: rundown.TargetRef{Ref: "side"}}},
			}
			field := "sessions.lanes"
			if family == "Lane" {
				input.Sessions = []rundown.SessionDraftInput{
					{
						ID: harness.targetID, RemoveLanes: []rundown.TargetRef{{ID: current.LaneIDs[0]}},
						AddLanes: []rundown.TargetRef{{ID: -1, Ref: "second"}}, UpdateFields: []string{"add_lanes", "remove_lanes"},
					},
					{ID: harness.targetID, RemoveLanes: []rundown.TargetRef{{Ref: "second"}}, UpdateFields: []string{"remove_lanes"}},
				}
			} else {
				field = "sessions.locations"
				input.Sessions = []rundown.SessionDraftInput{
					{
						ID: harness.targetID, RemoveLocations: []rundown.TargetRef{{ID: current.LocationIDs[0]}},
						AddLocations: []rundown.TargetRef{{ID: -1, Ref: "side"}}, UpdateFields: []string{"add_locations", "remove_locations"},
					},
					{ID: harness.targetID, RemoveLocations: []rundown.TargetRef{{Ref: "side"}}, UpdateFields: []string{"remove_locations"}},
				}
			}
			revision := harness.revision()
			_, err := harness.commands.EditDraft(t.Context(), harness.actor, input)
			requireValidationField(t, err, field)
			if after := harness.revision(); after != revision {
				t.Errorf("Draft revision = %d, want %d", after, revision)
			}
			if after := harness.draftSession(); len(after.LaneIDs) != 1 || len(after.LocationIDs) != 1 {
				t.Errorf("Draft Session memberships = %v %v, want one Lane and one Location", after.LaneIDs, after.LocationIDs)
			}
		})
	}
}
