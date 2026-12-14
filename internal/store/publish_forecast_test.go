package store

import (
	"testing"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/session"
)

// TestPublishClearsForecastLocationsOnlyForALocationChange pins when a
// Publish clears the forecast Locations of a reinstated Session. A change
// of the Published Locations of a Scheduled or Canceled Session clears
// them. A Live or Ended Session keeps them, because its Run Snapshot gives
// its Locations. The same Locations in another order are no change.
func TestPublishClearsForecastLocationsOnlyForALocationChange(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		lifecycle     session.Lifecycle
		forecast      []int
		before, after []int
		want          bool
	}{
		{"scheduled move", session.LifecycleScheduled, []int{2}, []int{1}, []int{3}, true},
		{"canceled move", session.LifecycleCanceled, []int{2}, []int{1}, []int{3}, true},
		{"live move", session.LifecycleLive, []int{2}, []int{1}, []int{3}, false},
		{"ended move", session.LifecycleEnded, []int{2}, []int{1}, []int{3}, false},
		{"no forecast", session.LifecycleScheduled, nil, []int{1}, []int{3}, false},
		{"same Locations", session.LifecycleScheduled, []int{2}, []int{1, 3}, []int{3, 1}, false},
	} {
		identity := &ent.Session{Lifecycle: test.lifecycle, ForecastLocationIds: test.forecast}
		if got := clearsForecastLocations(identity, test.before, test.after); got != test.want {
			t.Errorf("%s: clears forecast Locations = %v, want %v", test.name, got, test.want)
		}
	}
}
