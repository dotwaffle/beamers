package overrides

import (
	"testing"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestDegradedLaneEmergencyNeedsEveryLaneInItsLocation proves that the
// degraded Emergency Alert path judges a Lane target as the durable path
// does: the actor needs a grant on every Lane that the Displays it reaches
// show.
func TestDegradedLaneEmergencyNeedsEveryLaneInItsLocation(t *testing.T) {
	t.Parallel()
	const (
		eventID   = 7
		talks     = 11
		workshops = 12
		annex     = 13
	)
	service := &Service{displaySnapshots: map[string]store.DisplaySnapshotState{
		"hall": {
			ActiveEventID: eventID, LocationID: 1, ViewKey: "location-signage",
			TargetLaneIDs: []int{talks, workshops},
		},
		"annex": {
			ActiveEventID: eventID, LocationID: 2, ViewKey: "location-signage",
			TargetLaneIDs: []int{annex},
		},
	}}
	operator := func(laneIDs ...int) auth.Account {
		scope := viewer.EventScope{
			LaneIDs:      make(map[int]struct{}, len(laneIDs)),
			Capabilities: map[viewer.Capability]struct{}{viewer.EmergencyAlert: {}},
		}
		for _, laneID := range laneIDs {
			scope.LaneIDs[laneID] = struct{}{}
		}
		return auth.Account{
			ID: 2, EventRoles: map[int]viewer.Role{eventID: viewer.Operator},
			EventScopes: map[int]viewer.EventScope{eventID: scope},
		}
	}
	lane := func(laneID int) Target {
		return Target{Type: store.DisplayOverrideTargetLane, ID: laneID}
	}
	for _, test := range []struct {
		name   string
		actor  auth.Account
		target Target
		want   bool
	}{
		{"a grant on one of two Lanes", operator(talks), lane(talks), false},
		{"a grant on both Lanes", operator(talks, workshops), lane(talks), true},
		{"the only Lane in a Location", operator(annex), lane(annex), true},
		{"a Lane that is not granted", operator(annex), lane(talks), false},
		{"a Lane that no Display shows", operator(99), lane(99), true},
	} {
		if got := service.canOperateDegradedEmergencyLocked(test.actor, eventID, test.target); got != test.want {
			t.Errorf("%s: allowed = %t, want %t", test.name, got, test.want)
		}
	}
}
