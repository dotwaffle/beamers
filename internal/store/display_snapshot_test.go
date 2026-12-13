package store

import (
	"strings"
	"testing"
	"time"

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
