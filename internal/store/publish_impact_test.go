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
// its Published Locations. An Ended Session is shown in the Locations of
// its Run Snapshot, before its forecast and its Published Locations. It
// also pins the projection of each Display Assignment.
func TestPublishImpactLoadsTheShownLocationsOfASession(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client, reader: client}
	ctx := hostMaintenanceContext(t.Context())
	fixture := buildPublicScheduleFixture(t, client, 3)
	client.Rundown.Create().
		SetEventID(fixture.eventID).SetDraftRevision(1).SetPublishedRevision(1).
		SaveX(ctx)
	display := client.Display.Create().
		SetName("Hall timeline").
		SetEnrolledAt(time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)).
		SaveX(ctx)
	client.DisplayAssignment.Create().
		SetDisplayID(display.ID).SetEventID(fixture.eventID).
		SetLocationID(fixture.locationIDs[2]).SetViewKey("timeline").
		SaveX(ctx)
	plannedStart := time.Date(2026, 8, 21, 11, 0, 0, 0, time.UTC)
	publish := func(identity int, title string) {
		t.Helper()
		client.SessionPublishedVersion.Create().
			SetSessionID(identity).SetPublishedRevision(1).
			SetTitle(title).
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
	}
	reinstated := client.Session.Create().
		SetEventID(fixture.eventID).SetLifecycle(session.LifecycleScheduled).SetEntryOrderSeed(9).
		SetForecastLaneIds([]int{fixture.laneIDs[1]}).
		SetForecastLocationIds([]int{fixture.locationIDs[1]}).
		SaveX(ctx)
	publish(reinstated.ID, "Reinstated talk")
	ended := client.Session.Create().
		SetEventID(fixture.eventID).SetLifecycle(session.LifecycleEnded).SetEntryOrderSeed(10).
		SetForecastLaneIds([]int{fixture.laneIDs[1]}).
		SetForecastLocationIds([]int{fixture.locationIDs[1]}).
		SaveX(ctx)
	publish(ended.ID, "Ended talk")
	client.SessionRun.Create().
		SetSessionID(ended.ID).SetActualStart(plannedStart).
		SetActualEnd(plannedStart.Add(time.Hour)).
		SetSnapshotJSON(publicScheduleTestSnapshotJSON(
			plannedStart, fixture.laneIDs[2], fixture.locationIDs[2],
		)).
		SaveX(ctx)

	impact, err := loadPublishImpact(ctx, installationStore.readClient(), fixture.eventID)
	if err != nil {
		t.Fatalf("load Publish impact: %v", err)
	}
	if got := impact.ShownLocationIDs[reinstated.ID]; !slices.Equal(got, []int{fixture.locationIDs[1]}) {
		t.Fatalf("reinstated shown Locations = %v, want the forecast Location %d", got, fixture.locationIDs[1])
	}
	if got := impact.ShownLocationIDs[ended.ID]; !slices.Equal(got, []int{fixture.locationIDs[2]}) {
		t.Fatalf("Ended shown Locations = %v, want the Run Snapshot Location %d", got, fixture.locationIDs[2])
	}
	if !slices.ContainsFunc(impact.Published.Sessions, func(found PublishedSession) bool {
		return found.ID == reinstated.ID && slices.Equal(found.LocationIDs, []int{fixture.locationIDs[0]})
	}) {
		t.Fatalf("Published Sessions = %+v, want the Published Location", impact.Published.Sessions)
	}
	want := []PublishImpactDisplay{{
		ID: display.ID, Name: "Hall timeline", LocationID: fixture.locationIDs[2], ViewKey: "timeline",
	}}
	if !slices.Equal(impact.Displays, want) {
		t.Fatalf("Displays = %+v, want %+v", impact.Displays, want)
	}
}
