package rundown

import (
	"testing"

	"github.com/dotwaffle/beamers/internal/store"
)

// TestDraftHistoryOffersRevertOnlyWithCurrentEvidence pins the order of the
// history and the rules for Reversible and Revertible.
func TestDraftHistoryOffersRevertOnlyWithCurrentEvidence(t *testing.T) {
	state := store.PublishState{DraftRevision: 7, Changes: []store.PendingDraftChange{
		{ID: 1, TargetType: "Location", TargetID: 1, FactKey: "name", Status: "Published",
			PayloadJSON: `{"version":1,"before":null,"after":"A"}`},
		{ID: 2, TargetType: "Location", TargetID: 1, FactKey: "name", Status: "Superseded",
			PayloadJSON: `{"version":1,"before":"A","after":"B"}`},
		{ID: 3, TargetType: "Session", TargetID: 9, FactKey: "entity", Status: "Discarded",
			PayloadJSON: `{"version":1,"after":{"title":"Gone"}}`},
		{ID: 4, TargetType: "Session", TargetID: 9, FactKey: "title", Status: "Discarded",
			PayloadJSON: `{"version":1,"before":"Gone","after":"Renamed"}`},
		{ID: 5, TargetType: "Location", TargetID: 2, FactKey: "name", Status: "Effective",
			PayloadJSON: `{"version":1,"before":"C","after":"D"}`},
		{ID: 6, TargetType: "Track", TargetID: 3, FactKey: "name", Status: "Superseded",
			PayloadJSON: `{"version":1,"before":"E","after":"F"}`},
		{ID: 7, TargetType: "Track", TargetID: 3, FactKey: "name", Status: "Reverted",
			PayloadJSON: `{"version":1,"before":"F","after":"E"}`},
	}}
	history, err := formDraftHistory(state)
	if err != nil {
		t.Fatalf("form Draft history: %v", err)
	}
	want := []struct {
		id                     int
		reversible, revertible bool
	}{
		{7, true, false}, // Reverted and Superseded changes are no evidence
		{6, true, false},
		{5, true, true},   // its own Effective change is the evidence
		{4, true, false},  // no Effective or Published change for the fact
		{3, false, false}, // a creation has no prior value
		{2, true, true},   // the Published change is the evidence
		{1, false, false}, // a null prior value is no prior value
	}
	if history.DraftRevision != 7 || len(history.Changes) != len(want) {
		t.Fatalf("Draft history = revision %d, %d changes", history.DraftRevision, len(history.Changes))
	}
	for index, expected := range want {
		got := history.Changes[index]
		if got.Change.ID != expected.id || got.Reversible != expected.reversible || got.Revertible != expected.revertible {
			t.Errorf("Draft history entry %d = change %d, reversible %t, revertible %t; want %+v",
				index, got.Change.ID, got.Reversible, got.Revertible, expected)
		}
	}
}
