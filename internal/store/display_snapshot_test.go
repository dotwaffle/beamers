package store

import (
	"encoding/json"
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

// programSession describes one Published Session of the fixture. A
// nonzero actualStart gives it a Session Run with that Actual Start.
type programSession struct {
	sessionType  sessionpublishedversion.Type
	lifecycle    session.Lifecycle
	laneIDs      []int
	locationIDs  []int
	plannedStart time.Time
	actualStart  time.Time
	actualEnd    time.Time
}

// competition is a Competition in one Lane of the fixture. A nonzero
// actualStart makes it Live.
func (fixture programChannelFixture) competition(lane int, plannedStart, actualStart time.Time) programSession {
	lifecycle := session.LifecycleScheduled
	if !actualStart.IsZero() {
		lifecycle = session.LifecycleLive
	}
	return programSession{
		sessionType: sessionpublishedversion.TypeCompetition, lifecycle: lifecycle,
		laneIDs: []int{fixture.laneIDs[lane]}, locationIDs: []int{fixture.locationID},
		plannedStart: plannedStart, actualStart: actualStart,
	}
}

func createProgramSession(t *testing.T, client *ent.Client, eventID int, spec programSession) int {
	t.Helper()
	ctx := hostMaintenanceContext(t.Context())
	identity := client.Session.Create().
		SetEventID(eventID).SetLifecycle(spec.lifecycle).SetEntryOrderSeed(1).
		SaveX(ctx)
	plannedEnd := spec.plannedStart.Add(time.Hour)
	version := client.SessionPublishedVersion.Create().
		SetSessionID(identity.ID).SetPublishedRevision(1).
		SetTitle(fmt.Sprintf("Session %d", identity.ID)).
		SetType(spec.sessionType).
		SetAudienceVisibility(sessionpublishedversion.AudienceVisibilityPublic).
		SetPlannedStart(spec.plannedStart).SetPlannedEnd(plannedEnd).
		SetTimingPolicy(sessionpublishedversion.TimingPolicyFixedEnd).
		SetMinimumDurationSeconds(1800).
		SetStartBoundary(sessionpublishedversion.StartBoundaryHard).
		SetEndBoundary(sessionpublishedversion.EndBoundaryHard).
		AddLaneIDs(spec.laneIDs...).
		AddLocationIDs(spec.locationIDs...)
	if spec.sessionType == sessionpublishedversion.TypeCompetition {
		version.SetSubmissionDeadline(plannedEnd)
	}
	version.SaveX(ctx)
	if !spec.actualStart.IsZero() {
		laneIDs, err := json.Marshal(spec.laneIDs)
		if err != nil {
			t.Fatal(err)
		}
		locationIDs, err := json.Marshal(spec.locationIDs)
		if err != nil {
			t.Fatal(err)
		}
		run := client.SessionRun.Create().
			SetSessionID(identity.ID).
			SetActualStart(spec.actualStart).
			SetSnapshotJSON(fmt.Sprintf(
				`{"type":%q,"timing_policy":"FixedEnd",`+
					`"planned_start":%q,"planned_end":%q,"lane_ids":%s,"location_ids":%s}`,
				spec.sessionType,
				spec.plannedStart.Format(time.RFC3339), plannedEnd.Format(time.RFC3339),
				laneIDs, locationIDs,
			))
		if !spec.actualEnd.IsZero() {
			run.SetActualEnd(spec.actualEnd)
		}
		run.SaveX(ctx)
	}
	return identity.ID
}

// lockCeremony gives a Ceremony a locked Prizegiving.
func lockCeremony(t *testing.T, client *ent.Client, eventID, ceremonyID int) {
	t.Helper()
	client.Prizegiving.Create().
		SetEventID(eventID).SetCeremonySessionID(ceremonyID).
		SetLocked(true).SetCreatedByAccountID(1).
		SaveX(hostMaintenanceContext(t.Context()))
}

// TestProgramChannelSelectionAgreesForTheDisplayAndTheCrewList pins one
// Program Channel selector for a Location with more than one eligible
// Session. The Live Session with the latest Actual Start wins. The Display
// Snapshot and the crew Displays list must both name it. In each case a
// Session that must lose has a higher ID than the winner, or comes before
// it, so a selector that takes the highest ID or the first Live Session
// fails. An Ended Session with a later Actual Start,
// a Canceled Session and an unlocked Ceremony are not candidates. A locked
// Ceremony is.
func TestProgramChannelSelectionAgreesForTheDisplayAndTheCrewList(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	now := start.Add(75 * time.Minute)
	for _, test := range []struct {
		name string
		// build creates the Sessions in ID order and returns the winner.
		build func(t *testing.T, client *ent.Client, fixture programChannelFixture) int
	}{
		{"the later starter has the lower ID", func(t *testing.T, client *ent.Client, fixture programChannelFixture) int {
			t.Helper()
			latest := createProgramSession(t, client, fixture.eventID,
				fixture.competition(1, start.Add(time.Hour), start.Add(70*time.Minute)))
			createProgramSession(t, client, fixture.eventID,
				fixture.competition(0, start, start.Add(time.Minute)))
			return latest
		}},
		{"the winner is neither the first nor the highest ID", func(t *testing.T, client *ent.Client, fixture programChannelFixture) int {
			t.Helper()
			createProgramSession(t, client, fixture.eventID,
				fixture.competition(0, start, start.Add(time.Minute)))
			latest := createProgramSession(t, client, fixture.eventID,
				fixture.competition(1, start.Add(time.Hour), start.Add(70*time.Minute)))
			createProgramSession(t, client, fixture.eventID,
				fixture.competition(0, start.Add(30*time.Minute), start.Add(30*time.Minute)))
			return latest
		}},
		{"Ended and Canceled Sessions are not Live", func(t *testing.T, client *ent.Client, fixture programChannelFixture) int {
			t.Helper()
			live := createProgramSession(t, client, fixture.eventID,
				fixture.competition(0, start, start.Add(time.Minute)))
			ended := fixture.competition(1, start.Add(time.Hour), start.Add(70*time.Minute))
			ended.lifecycle, ended.actualEnd = session.LifecycleEnded, start.Add(74*time.Minute)
			createProgramSession(t, client, fixture.eventID, ended)
			canceled := fixture.competition(1, start.Add(2*time.Hour), time.Time{})
			canceled.lifecycle = session.LifecycleCanceled
			createProgramSession(t, client, fixture.eventID, canceled)
			return live
		}},
		{"an unlocked Ceremony is not a candidate", func(t *testing.T, client *ent.Client, fixture programChannelFixture) int {
			t.Helper()
			live := createProgramSession(t, client, fixture.eventID,
				fixture.competition(0, start, start.Add(time.Minute)))
			ceremony := fixture.competition(1, start.Add(time.Hour), start.Add(70*time.Minute))
			ceremony.sessionType = sessionpublishedversion.TypeCeremony
			createProgramSession(t, client, fixture.eventID, ceremony)
			return live
		}},
		{"a locked Ceremony is a candidate", func(t *testing.T, client *ent.Client, fixture programChannelFixture) int {
			t.Helper()
			ceremony := fixture.competition(1, start.Add(time.Hour), start.Add(70*time.Minute))
			ceremony.sessionType = sessionpublishedversion.TypeCeremony
			locked := createProgramSession(t, client, fixture.eventID, ceremony)
			lockCeremony(t, client, fixture.eventID, locked)
			createProgramSession(t, client, fixture.eventID,
				fixture.competition(0, start, start.Add(time.Minute)))
			return locked
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			client := openEntTestClient(t)
			installationStore := &SQLite{client: client, reader: client}
			ctx := hostMaintenanceContext(t.Context())
			fixture := buildProgramChannelFixture(t, client)
			want := test.build(t, client, fixture)

			snapshot, err := installationStore.Displays().LoadDisplaySnapshot(ctx, fixture.credentialHash, now)
			if err != nil {
				t.Fatalf("load Display Snapshot: %v", err)
			}
			if snapshot.ProgramChannelID != want {
				t.Fatalf("Display Snapshot Program Channel = %d, want %d", snapshot.ProgramChannelID, want)
			}
			_, statuses, err := installationStore.Displays().ListDisplayStatuses(ctx)
			if err != nil {
				t.Fatalf("list Display statuses: %v", err)
			}
			if len(statuses) != 1 || statuses[0].ProgramChannelID != want {
				t.Fatalf("crew list Program Channels = %+v, want %d as on the Display", statuses, want)
			}
		})
	}
}

// TestProgramChannelFallbackIsTheFirstSessionInPublishedOrder pins the
// Program Channel of a Location with no Live Session. The Sessions are
// created so that their ID order differs from their Planned Start order.
// The Display Snapshot and the crew Displays list must both name the first
// Session in Published order, not the first one that the database returns.
func TestProgramChannelFallbackIsTheFirstSessionInPublishedOrder(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client, reader: client}
	ctx := hostMaintenanceContext(t.Context())
	fixture := buildProgramChannelFixture(t, client)
	createProgramSession(t, client, fixture.eventID,
		fixture.competition(0, start.Add(2*time.Hour), time.Time{}))
	createProgramSession(t, client, fixture.eventID,
		fixture.competition(1, start.Add(3*time.Hour), time.Time{}))
	want := createProgramSession(t, client, fixture.eventID,
		fixture.competition(1, start, time.Time{}))

	snapshot, err := installationStore.Displays().LoadDisplaySnapshot(
		ctx, fixture.credentialHash, start.Add(-time.Hour))
	if err != nil {
		t.Fatalf("load Display Snapshot: %v", err)
	}
	if snapshot.ProgramChannelID != want {
		t.Fatalf("Display Snapshot Program Channel = %d, want the first in Published order %d",
			snapshot.ProgramChannelID, want)
	}
	_, statuses, err := installationStore.Displays().ListDisplayStatuses(ctx)
	if err != nil {
		t.Fatalf("list Display statuses: %v", err)
	}
	if len(statuses) != 1 || statuses[0].ProgramChannelID != want {
		t.Fatalf("crew list Program Channels = %+v, want %d as on the Display", statuses, want)
	}
}

// TestDisplayLaneNamesFollowThePublishedLocationOfEachLane pins the Lane
// names of a Session shared by two Locations. A Display names only the
// Lanes that are Published in its own Location, also after a Publish
// moves a Lane there.
func TestDisplayLaneNamesFollowThePublishedLocationOfEachLane(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client, reader: client}
	ctx := hostMaintenanceContext(t.Context())
	fixture := buildProgramChannelFixture(t, client)
	annex := client.Location.Create().SetEventID(fixture.eventID).SaveX(ctx)
	client.LocationPublishedVersion.Create().
		SetLocationID(annex.ID).SetPublishedRevision(1).SetName("Annex").
		SaveX(ctx)
	moving := client.Lane.Create().SetEventID(fixture.eventID).SaveX(ctx)
	client.LanePublishedVersion.Create().
		SetLaneID(moving.ID).SetPublishedRevision(1).SetLocationID(annex.ID).
		SetName("Lane C").SaveX(ctx)
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	shared := createProgramSession(t, client, fixture.eventID, programSession{
		sessionType: sessionpublishedversion.TypeCompetition, lifecycle: session.LifecycleLive,
		laneIDs:      []int{moving.ID, fixture.laneIDs[0]},
		locationIDs:  []int{annex.ID, fixture.locationID},
		plannedStart: start, actualStart: start,
	})
	laneNames := func() []string {
		t.Helper()
		snapshot, err := installationStore.Displays().LoadDisplaySnapshot(ctx, fixture.credentialHash, start)
		if err != nil {
			t.Fatalf("load Display Snapshot: %v", err)
		}
		for _, found := range snapshot.Sessions {
			if found.ID == shared {
				return found.LaneNames
			}
		}
		t.Fatalf("Display Snapshot Sessions = %+v, want the shared Session", snapshot.Sessions)
		return nil
	}

	if got := laneNames(); !slices.Equal(got, []string{"Lane A"}) {
		t.Fatalf("Lane names before the move = %q, want only the Lane in the Location of the Display", got)
	}
	client.LanePublishedVersion.Create().
		SetLaneID(moving.ID).SetPublishedRevision(2).SetLocationID(fixture.locationID).
		SetName("Lane C").SaveX(ctx)
	client.Rundown.Update().SetPublishedRevision(2).ExecX(ctx)
	if got := laneNames(); !slices.Equal(got, []string{"Lane C", "Lane A"}) {
		t.Fatalf("Lane names after the move = %q, want both Lanes in the order of the Session", got)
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
