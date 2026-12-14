package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/displayassignment"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
)

// TestCrewOverviewLoadsCrewOnlySessionDetails pins ADR 0022 through the real
// store. Crew Overview is a crew surface, so it gets the title, the speaker
// and the details of a Crew Only Session. Every other View gets none of them.
func TestCrewOverviewLoadsCrewOnlySessionDetails(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client, reader: client}
	ctx := hostMaintenanceContext(t.Context())
	fixture := buildPublicScheduleFixture(t, client, 1)
	credentialHash := strings.Repeat("c", 64)
	display := client.Display.Create().
		SetName("Crew display").
		SetEnrolledAt(time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)).
		SaveX(ctx)
	client.DisplayCredential.Create().
		SetDisplayID(display.ID).SetTokenHash(credentialHash).
		SaveX(ctx)
	client.Rundown.Create().
		SetEventID(fixture.eventID).SetDraftRevision(1).SetPublishedRevision(1).
		SaveX(ctx)
	assignment := client.DisplayAssignment.Create().
		SetDisplayID(display.ID).
		SetEventID(fixture.eventID).
		SetLocationID(fixture.locationIDs[0]).
		SetViewKey("crew-overview").
		SaveX(ctx)
	plannedStart := time.Date(2026, 8, 21, 11, 0, 0, 0, time.UTC)
	identity := client.Session.Create().
		SetEventID(fixture.eventID).SetLifecycle(session.LifecycleScheduled).SetEntryOrderSeed(9).
		SaveX(ctx)
	client.SessionPublishedVersion.Create().
		SetSessionID(identity.ID).SetPublishedRevision(1).
		SetTitle("Soundcheck").
		SetSpeaker("Stage Manager").
		SetPublicDetails("Line check").
		SetType(sessionpublishedversion.TypePresentation).
		SetAudienceVisibility(sessionpublishedversion.AudienceVisibilityCrewOnly).
		SetPlannedStart(plannedStart).SetPlannedEnd(plannedStart.Add(time.Hour)).
		SetTimingPolicy(sessionpublishedversion.TimingPolicyFixedEnd).
		SetMinimumDurationSeconds(1800).
		SetStartBoundary(sessionpublishedversion.StartBoundaryHard).
		SetEndBoundary(sessionpublishedversion.EndBoundaryHard).
		AddLaneIDs(fixture.laneIDs[0]).
		AddLocationIDs(fixture.locationIDs[0]).
		SaveX(ctx)
	now := time.Date(2026, 8, 21, 9, 30, 0, 0, time.UTC)
	crewOnly := func(sessions []DisplaySessionState) DisplaySessionState {
		t.Helper()
		for _, found := range sessions {
			if found.ID == identity.ID {
				return found
			}
		}
		t.Fatalf("Snapshot Sessions = %+v, want the Crew Only Session", sessions)
		return DisplaySessionState{}
	}

	crew, err := installationStore.Displays().LoadDisplaySnapshot(ctx, credentialHash, now)
	if err != nil {
		t.Fatalf("load Crew Overview Snapshot: %v", err)
	}
	if found := crewOnly(crew.Sessions); found.Title != "Soundcheck" ||
		found.Speaker != "Stage Manager" ||
		found.PublicDetails != "Line check" {
		t.Fatalf("Crew Overview Session = %+v, want the Crew Only Session in full", found)
	}

	client.DisplayAssignment.UpdateOneID(assignment.ID).
		SetViewKey("location-signage").
		ExecX(ctx)
	if client.DisplayAssignment.Query().
		Where(displayassignment.ViewKeyEQ("location-signage")).CountX(ctx) != 1 {
		t.Fatal("reassign test Display to Location Signage")
	}
	public, err := installationStore.Displays().LoadDisplaySnapshot(ctx, credentialHash, now)
	if err != nil {
		t.Fatalf("load Location Signage Snapshot: %v", err)
	}
	if found := crewOnly(public.Sessions); found.Title != "" ||
		found.Speaker != "" ||
		found.PublicDetails != "" {
		t.Fatalf("Location Signage Session = %+v, want no Crew Only details", found)
	}
}

// programChannelFixture is one Location with two Lanes, as a Rundown with
// shared occupancy holds it. Each Competition runs in its own Lane.
type programChannelFixture struct {
	eventID        int
	locationID     int
	laneIDs        [2]int
	credentialHash string
}

func buildProgramChannelFixture(t *testing.T, client *ent.Client) programChannelFixture {
	t.Helper()
	ctx := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(ctx)
	client.Rundown.Create().
		SetEventID(event.ID).SetDraftRevision(1).SetPublishedRevision(1).
		SaveX(ctx)
	location := client.Location.Create().SetEventID(event.ID).SaveX(ctx)
	client.LocationPublishedVersion.Create().
		SetLocationID(location.ID).SetPublishedRevision(1).SetName("Main Hall").
		SaveX(ctx)
	fixture := programChannelFixture{
		eventID: event.ID, locationID: location.ID,
		credentialHash: strings.Repeat("e", 64),
	}
	for index, name := range []string{"Lane A", "Lane B"} {
		lane := client.Lane.Create().SetEventID(event.ID).SaveX(ctx)
		client.LanePublishedVersion.Create().
			SetLaneID(lane.ID).SetPublishedRevision(1).SetLocationID(location.ID).
			SetName(name).SaveX(ctx)
		fixture.laneIDs[index] = lane.ID
	}
	display := client.Display.Create().
		SetName("Program display").
		SetEnrolledAt(time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)).
		SaveX(ctx)
	client.DisplayCredential.Create().
		SetDisplayID(display.ID).SetTokenHash(fixture.credentialHash).
		SaveX(ctx)
	client.DisplayAssignment.Create().
		SetDisplayID(display.ID).SetEventID(event.ID).
		SetLocationID(location.ID).SetViewKey("competition-output").
		SaveX(ctx)
	return fixture
}

// createProgramCompetition creates one Published Competition in a Lane of
// the fixture. A nonzero actualStart makes it Live with that Actual Start.
func createProgramCompetition(
	t *testing.T,
	client *ent.Client,
	fixture programChannelFixture,
	lane int,
	plannedStart time.Time,
	actualStart time.Time,
) int {
	t.Helper()
	ctx := hostMaintenanceContext(t.Context())
	lifecycle := session.LifecycleScheduled
	if !actualStart.IsZero() {
		lifecycle = session.LifecycleLive
	}
	identity := client.Session.Create().
		SetEventID(fixture.eventID).SetLifecycle(lifecycle).SetEntryOrderSeed(int64(lane + 1)).
		SaveX(ctx)
	plannedEnd := plannedStart.Add(time.Hour)
	client.SessionPublishedVersion.Create().
		SetSessionID(identity.ID).SetPublishedRevision(1).
		SetTitle(fmt.Sprintf("Competition %d", identity.ID)).
		SetType(sessionpublishedversion.TypeCompetition).
		SetAudienceVisibility(sessionpublishedversion.AudienceVisibilityPublic).
		SetPlannedStart(plannedStart).SetPlannedEnd(plannedEnd).
		SetTimingPolicy(sessionpublishedversion.TimingPolicyFixedEnd).
		SetMinimumDurationSeconds(1800).
		SetStartBoundary(sessionpublishedversion.StartBoundaryHard).
		SetEndBoundary(sessionpublishedversion.EndBoundaryHard).
		SetSubmissionDeadline(plannedEnd).
		AddLaneIDs(fixture.laneIDs[lane]).
		AddLocationIDs(fixture.locationID).
		SaveX(ctx)
	if !actualStart.IsZero() {
		client.SessionRun.Create().
			SetSessionID(identity.ID).
			SetActualStart(actualStart).
			SetSnapshotJSON(fmt.Sprintf(
				`{"type":"Competition","timing_policy":"FixedEnd",`+
					`"planned_start":%q,"planned_end":%q,"lane_ids":[%d],"location_ids":[%d]}`,
				plannedStart.Format(time.RFC3339), plannedEnd.Format(time.RFC3339),
				fixture.laneIDs[lane], fixture.locationID,
			)).
			SaveX(ctx)
	}
	return identity.ID
}

// TestProgramChannelSelectionAgreesForTheDisplayAndTheCrewList pins one
// Program Channel selector for a Location with two Live Sessions. The Live
// Session with the latest Actual Start wins, so the expected Session is
// neither the first in Published order nor the lower ID. The Display
// Snapshot and the crew Displays list must both name it.
func TestProgramChannelSelectionAgreesForTheDisplayAndTheCrewList(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client, reader: client}
	ctx := hostMaintenanceContext(t.Context())
	fixture := buildProgramChannelFixture(t, client)
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	overrunning := createProgramCompetition(t, client, fixture, 0, start, start.Add(time.Minute))
	latest := createProgramCompetition(t, client, fixture, 1, start.Add(time.Hour), start.Add(70*time.Minute))
	if latest <= overrunning {
		t.Fatalf("fixture Session IDs %d and %d, want the latest start to have the higher ID", overrunning, latest)
	}
	now := start.Add(75 * time.Minute)

	snapshot, err := installationStore.Displays().LoadDisplaySnapshot(ctx, fixture.credentialHash, now)
	if err != nil {
		t.Fatalf("load Display Snapshot: %v", err)
	}
	if snapshot.ProgramChannelID != latest {
		t.Fatalf("Display Snapshot Program Channel = %d, want the latest Live start %d (other Live %d)",
			snapshot.ProgramChannelID, latest, overrunning)
	}
	// A Display in the Location tells the two Live Sessions apart by Lane.
	lanes := make(map[int][]string)
	for _, found := range snapshot.Sessions {
		lanes[found.ID] = found.LaneNames
	}
	if !slices.Equal(lanes[overrunning], []string{"Lane A"}) || !slices.Equal(lanes[latest], []string{"Lane B"}) {
		t.Fatalf("Display Session Lane names = %v, want Lane A for %d and Lane B for %d", lanes, overrunning, latest)
	}
	_, statuses, err := installationStore.Displays().ListDisplayStatuses(ctx)
	if err != nil {
		t.Fatalf("list Display statuses: %v", err)
	}
	if len(statuses) != 1 || statuses[0].ProgramChannelID != snapshot.ProgramChannelID {
		t.Fatalf("crew list Program Channels = %+v, want %d as on the Display", statuses, snapshot.ProgramChannelID)
	}
}

// TestProgramChannelSelectorBreaksATieByTheHigherSessionID pins the tie
// rule and the fallback when no Session at the Location is Live.
func TestProgramChannelSelectorBreaksATieByTheHigherSessionID(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	routing := programChannelRouting{sessions: []programChannelSession{
		{id: 4, lifecycle: "Scheduled", locationIDs: []int{7}},
		{id: 9, lifecycle: "Live", actualStart: start, locationIDs: []int{7}},
		{id: 12, lifecycle: "Live", actualStart: start, locationIDs: []int{7}},
		{id: 5, lifecycle: "Live", actualStart: start, locationIDs: []int{7}},
		{id: 30, lifecycle: "Live", actualStart: start.Add(time.Hour), locationIDs: []int{8}},
	}}
	if got := routing.channelAt(7); got != 12 {
		t.Fatalf("tied Program Channel = %d, want the higher Session ID 12", got)
	}
	if got := routing.channelAt(8); got != 30 {
		t.Fatalf("other Location Program Channel = %d, want 30", got)
	}
	idle := programChannelRouting{sessions: []programChannelSession{
		{id: 4, lifecycle: "Scheduled", locationIDs: []int{7}},
		{id: 2, lifecycle: "Scheduled", locationIDs: []int{7}},
	}}
	if got := idle.channelAt(7); got != 4 {
		t.Fatalf("idle Program Channel = %d, want the first in Published order 4", got)
	}
	if got := idle.channelAt(99); got != 0 {
		t.Fatalf("Program Channel without eligible Sessions = %d, want 0", got)
	}
}
