package store

import (
	"testing"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/session"
)

// TestPublishClearsForecastPlacementOnlyForAPlacementChange pins when a
// Publish clears the forecast Lanes and Locations of a reinstated
// Session. A change of the Published Lanes or the Published Locations of
// a Scheduled or Canceled Session clears both lists. A Live or Ended
// Session keeps them, because its Run Snapshot gives its placement. The
// same IDs in another order are no change.
func TestPublishClearsForecastPlacementOnlyForAPlacementChange(t *testing.T) {
	t.Parallel()
	facts := func(lanes, locations []int) sessionFacts {
		return sessionFacts{laneIDs: lanes, locationIDs: locations}
	}
	for _, test := range []struct {
		name             string
		lifecycle        session.Lifecycle
		forecastLanes    []int
		forecastLocation []int
		before, after    sessionFacts
		want             bool
	}{
		{"scheduled Location move", session.LifecycleScheduled, []int{2}, []int{2}, facts([]int{1}, []int{1}), facts([]int{1}, []int{3}), true},
		{"canceled Location move", session.LifecycleCanceled, []int{2}, []int{2}, facts([]int{1}, []int{1}), facts([]int{1}, []int{3}), true},
		{"scheduled Lane move", session.LifecycleScheduled, []int{2}, []int{2}, facts([]int{1}, []int{1}), facts([]int{3}, []int{1}), true},
		{"canceled Lane move", session.LifecycleCanceled, []int{2}, []int{2}, facts([]int{1}, []int{1}), facts([]int{3}, []int{1}), true},
		{"Lane move, forecast Lanes only", session.LifecycleScheduled, []int{2}, nil, facts([]int{1}, []int{1}), facts([]int{3}, []int{1}), true},
		{"Location move, forecast Locations only", session.LifecycleScheduled, nil, []int{2}, facts([]int{1}, []int{1}), facts([]int{1}, []int{3}), true},
		{"live move", session.LifecycleLive, []int{2}, []int{2}, facts([]int{1}, []int{1}), facts([]int{3}, []int{3}), false},
		{"ended move", session.LifecycleEnded, []int{2}, []int{2}, facts([]int{1}, []int{1}), facts([]int{3}, []int{3}), false},
		{"no forecast", session.LifecycleScheduled, nil, nil, facts([]int{1}, []int{1}), facts([]int{3}, []int{3}), false},
		{"title only", session.LifecycleScheduled, []int{2}, []int{2}, facts([]int{1}, []int{1}), facts([]int{1}, []int{1}), false},
		{"same IDs in another order", session.LifecycleScheduled, []int{2}, []int{2}, facts([]int{1, 3}, []int{4, 5}), facts([]int{3, 1}, []int{5, 4}), false},
	} {
		identity := &ent.Session{
			Lifecycle: test.lifecycle, ForecastLaneIds: test.forecastLanes, ForecastLocationIds: test.forecastLocation,
		}
		if got := clearsForecastPlacement(identity, test.before, test.after); got != test.want {
			t.Errorf("%s: clears forecast placement = %v, want %v", test.name, got, test.want)
		}
	}
}
