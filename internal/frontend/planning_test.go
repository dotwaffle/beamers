package frontend

import (
	"testing"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// TestReversibleMatchesTheStoreRule pins that a change is reversible only
// with a recorded prior value, as the store requires: a creation records
// none, and a fact set from nothing records null.
func TestReversibleMatchesTheStoreRule(t *testing.T) {
	for previous, want := range map[string]bool{
		"":          false,
		"null":      false,
		`"Keynote"`: true,
		"false":     true,
		`{"id": 1}`: true,
	} {
		if got := reversible(rundown.DraftChange{PreviousValueJSON: previous}); got != want {
			t.Errorf("reversible(%q) = %t, want %t", previous, got, want)
		}
	}
}
