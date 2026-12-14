package store

import (
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
)

// TestPublishImpactLoadsTheShownLocationsOfASession pins that the Publish
// Preview impact reads the Locations where the Display Snapshot shows a
// Session. A reinstated Session keeps a forecast placement that replaces
// its Published Locations, so the Displays in its Published Location do not
// show it, and the Displays in the forecast Location do. It also pins that
// the impact reads the View of each Display.
func TestPublishImpactLoadsTheShownLocationsOfASession(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client, reader: client}
	ctx := hostMaintenanceContext(t.Context())
	fixture := buildPublicScheduleFixture(t, client, 2)
	client.Rundown.Create().
		SetEventID(fixture.eventID).SetDraftRevision(1).SetPublishedRevision(1).
		SaveX(ctx)
	display := client.Display.Create().
		SetName("Hall timeline").
		SetEnrolledAt(time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)).
		SaveX(ctx)
	client.DisplayAssignment.Create().
		SetDisplayID(display.ID).SetEventID(fixture.eventID).
		SetLocationID(fixture.locationIDs[0]).SetViewKey("timeline").
		SaveX(ctx)
	plannedStart := time.Date(2026, 8, 21, 11, 0, 0, 0, time.UTC)
	identity := client.Session.Create().
		SetEventID(fixture.eventID).SetLifecycle(session.LifecycleScheduled).SetEntryOrderSeed(9).
		SetForecastLaneIds([]int{fixture.laneIDs[1]}).
		SetForecastLocationIds([]int{fixture.locationIDs[1]}).
		SaveX(ctx)
	client.SessionPublishedVersion.Create().
		SetSessionID(identity.ID).SetPublishedRevision(1).
		SetTitle("Reinstated talk").
		SetType(sessionpublishedversion.TypePresentation).
		SetAudienceVisibility(sessionpublishedversion.AudienceVisibilityPublic).
		SetPlannedStart(plannedStart).SetPlannedEnd(plannedStart.Add(time.Hour)).
		SetTimingPolicy(sessionpublishedversion.TimingPolicyFixedEnd).
		SetMinimumDurationSeconds(1800).
		SetStartBoundary(sessionpublishedversion.StartBoundaryHard).
		SetEndBoundary(sessionpublishedversion.EndBoundaryHard).
		AddLaneIDs(fixture.laneIDs[0]).
		AddLocationIDs(fixture.locationIDs[0]).
		SaveX(ctx)

	impact, err := installationStore.Rundown().LoadPublishImpact(ctx, fixture.eventID)
	if err != nil {
		t.Fatalf("load Publish impact: %v", err)
	}
	if got := impact.ShownLocationIDs[identity.ID]; !slices.Equal(got, []int{fixture.locationIDs[1]}) {
		t.Fatalf("shown Locations = %v, want the forecast Location %d", got, fixture.locationIDs[1])
	}
	if !slices.ContainsFunc(impact.Published.Sessions, func(found PublishedSession) bool {
		return found.ID == identity.ID && slices.Equal(found.LocationIDs, []int{fixture.locationIDs[0]})
	}) {
		t.Fatalf("Published Sessions = %+v, want the Published Location", impact.Published.Sessions)
	}
	if len(impact.Displays) != 1 || impact.Displays[0].ID != display.ID ||
		impact.Displays[0].ViewKey != "timeline" {
		t.Fatalf("Displays = %+v, want the Timeline Display", impact.Displays)
	}
}
