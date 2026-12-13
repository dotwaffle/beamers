package activation

import (
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/store"
)

func TestValidPublishedSessionAcceptsCompetitionConfiguration(t *testing.T) {
	plannedStart := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	if violations := publishedSessionViolations(store.PublishedSession{
		ID: 1, Title: "Demo Competition", Type: "Competition", AudienceVisibility: "Public",
		PlannedStart: plannedStart, PlannedEnd: plannedStart.Add(time.Hour),
		TimingPolicy: "FixedEnd", MinimumDurationSeconds: 1800,
		StartBoundary: "Hard", EndBoundary: "Hard",
		SubmissionDeadline:      plannedStart.Add(-30 * time.Minute),
		EntryDefaultDisposition: "Included",
		LaneIDs:                 []int{2}, LocationIDs: []int{3},
	}); len(violations) != 0 {
		t.Fatalf("valid published Competition failed Activation validation: %+v", violations)
	}
}

// TestStructuralBlockersClassifyEachSessionRuleOnce pins that Activation
// applies the whole Session rule set once per Published Session: a scalar
// rule, such as an upload deadline on a Session that is not a
// Presentation, is one structure blocker, and a missing membership is one
// reference blocker.
func TestStructuralBlockersClassifyEachSessionRuleOnce(t *testing.T) {
	plannedStart := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	session := store.PublishedSession{
		ID: 9, Title: "Break", Type: "Break", AudienceVisibility: "Public",
		PlannedStart: plannedStart, PlannedEnd: plannedStart.Add(time.Hour),
		TimingPolicy: "FixedEnd", MinimumDurationSeconds: 1800,
		StartBoundary: "Soft", EndBoundary: "Soft",
		LaneIDs: []int{2}, LocationIDs: []int{3},
	}
	codes := func(sessions ...store.PublishedSession) []string {
		blockers := structuralBlockers(store.ActivationPreflightState{
			Timezone: "UTC",
			PublishedRundown: store.CrewRundownState{
				PublishedRevision: 1,
				Locations:         []store.PublishedLocation{{ID: 3, Name: "Hall"}},
				Lanes:             []store.PublishedLane{{ID: 2, Name: "Main", LocationID: 3}},
				Sessions:          sessions,
			},
		})
		found := make([]string, 0, len(blockers))
		for _, blocker := range blockers {
			found = append(found, blocker.Code)
		}
		return found
	}
	if got := codes(session); len(got) != 0 {
		t.Fatalf("blockers of a valid Session = %v, want none", got)
	}
	uploading := session
	uploading.UploadDeadline = plannedStart.Add(-time.Hour)
	if got := codes(uploading); !slices.Equal(got, []string{"published_structure_invalid"}) {
		t.Errorf("blockers of a Break with an upload deadline = %v, want one structure blocker", got)
	}
	placeless := session
	placeless.LocationIDs = nil
	if got := codes(placeless); !slices.Equal(got, []string{"published_reference_invalid"}) {
		t.Errorf("blockers of a Session without a Location = %v, want one reference blocker", got)
	}
	both := uploading
	both.LaneIDs = nil
	if got := codes(both); !slices.Equal(got, []string{"published_structure_invalid", "published_reference_invalid"}) {
		t.Errorf("blockers of a Session that breaks both kinds = %v, want one of each", got)
	}
	// A minimum duration that a duration cannot hold is a structure
	// blocker, and the missing Location is still a reference blocker.
	overflowing := placeless
	overflowing.MinimumDurationSeconds = 9223372037
	if got := codes(overflowing); !slices.Equal(got, []string{"published_structure_invalid", "published_reference_invalid"}) {
		t.Errorf("blockers of an overflowing minimum without a Location = %v, want one of each", got)
	}
}
