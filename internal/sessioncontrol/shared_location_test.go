package sessioncontrol_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestTwoLanesInOneLocationSavePublishAndRun pins that a Location can
// hold two active Lanes. The Draft saves them, a Publish makes them
// authoritative, and each Lane runs its own Session at the same time.
// Each Session defaults to the Location of its Lane. The Lane scope of
// live control follows the Lane of the Session, not its Location.
func TestTwoLanesInOneLocationSavePublishAndRun(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	start := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	session := func(ref, title, laneRef string) rundown.SessionDraftInput {
		return rundown.SessionDraftInput{
			Ref: ref, Title: title, Type: rundown.SessionPresentation,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       start, PlannedEnd: start.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 10 * time.Minute,
			StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
			Lanes: []rundown.TargetRef{{Ref: laneRef}},
		}
	}
	edited, err := commands.EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-shared-location-draft",
		Locations: []rundown.LocationDraftInput{{Ref: "hall", Name: "Hall"}},
		Lanes: []rundown.LaneDraftInput{
			{Ref: "talks", Name: "Talks", Location: rundown.TargetRef{Ref: "hall"}},
			{Ref: "workshops", Name: "Workshops", Location: rundown.TargetRef{Ref: "hall"}},
		},
		Sessions: []rundown.SessionDraftInput{
			session("talk", "Talk", "talks"),
			session("workshop", "Workshop", "workshops"),
		},
	})
	if err != nil {
		t.Fatalf("save two Lanes in one Location: %v", err)
	}
	changeIDs := make([]int, 0, len(edited.Changes))
	for _, change := range edited.Changes {
		changeIDs = append(changeIDs, change.ID)
	}
	preview, err := queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{
		EventID: eventID, ChangeIDs: changeIDs,
	})
	if err != nil || len(preview.ValidationFailures) != 0 {
		t.Fatalf("preview two Lanes in one Location = %+v, %v", preview.ValidationFailures, err)
	}
	if len(preview.AffectedLanes) != 2 {
		t.Errorf("Publish Preview affected Lanes = %v, want both Lanes", preview.AffectedLanes)
	}
	if _, err = commands.Publish(t.Context(), producer, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-shared-location",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish two Lanes in one Location: %v", err)
	}

	crew, err := queries.CrewRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("load the Crew Rundown: %v", err)
	}
	if len(crew.Locations) != 1 || len(crew.Lanes) != 2 {
		t.Fatalf("Published structure = %+v %+v, want one Location and two Lanes", crew.Locations, crew.Lanes)
	}
	hall := crew.Locations[0].ID
	laneIDs := make(map[string]int, len(crew.Lanes))
	for _, lane := range crew.Lanes {
		if lane.LocationID != hall {
			t.Errorf("Published Lane %q Location = %d, want %d", lane.Name, lane.LocationID, hall)
		}
		laneIDs[lane.Name] = lane.ID
	}
	sessionIDs := make(map[string]int, len(crew.Sessions))
	for _, found := range crew.Sessions {
		if !slices.Equal(found.LocationIDs, []int{hall}) {
			t.Errorf("Published Session %q Locations = %v, want the Location of its Lane", found.Title, found.LocationIDs)
		}
		sessionIDs[found.Title] = found.ID
	}
	if !slices.Equal(crewSession(t, crew, "Talk").LaneIDs, []int{laneIDs["Talks"]}) ||
		!slices.Equal(crewSession(t, crew, "Workshop").LaneIDs, []int{laneIDs["Workshops"]}) {
		t.Fatalf("Published Sessions = %+v, want one Session in each Lane", crew.Sessions)
	}

	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	talksOperator := producer
	talksOperator.Administrator = false
	talksOperator.EventRoles = map[int]viewer.Role{eventID: viewer.Operator}
	talksOperator.EventScopes = map[int]viewer.EventScope{
		eventID: {LaneIDs: map[int]struct{}{laneIDs["Talks"]: {}}},
	}
	if _, err = service.Start(t.Context(), talksOperator, sessioncontrol.StartInput{
		EventID: eventID, SessionID: sessionIDs["Workshop"], CommandID: "refused-start-workshop",
	}); !errors.Is(err, sessioncontrol.ErrSessionScopeRequired) {
		t.Fatalf("start the Workshop as the Talks Operator = %v, want %v", err, sessioncontrol.ErrSessionScopeRequired)
	}
	talk, err := service.Start(t.Context(), talksOperator, sessioncontrol.StartInput{
		EventID: eventID, SessionID: sessionIDs["Talk"], CommandID: "start-talk",
	})
	if err != nil {
		t.Fatalf("start the Talk as the Talks Operator: %v", err)
	}
	workshop, err := service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: sessionIDs["Workshop"], CommandID: "start-workshop",
	})
	if err != nil {
		t.Fatalf("start the Workshop while the Talk is Live: %v", err)
	}
	if talk.Lifecycle != "Live" || workshop.Lifecycle != "Live" {
		t.Fatalf("Session lifecycles = %q %q, want both Live", talk.Lifecycle, workshop.Lifecycle)
	}
	for title, state := range map[string]sessioncontrol.State{"Talk": talk, "Workshop": workshop} {
		ended, endErr := service.End(t.Context(), producer, sessioncontrol.EndInput{
			EventID: eventID, SessionID: state.SessionID, CommandID: "end-" + title,
			ExpectedLiveStateRevision: state.LiveStateRevision,
		})
		if endErr != nil || ended.Lifecycle != "Ended" {
			t.Fatalf("end the %s = %+v, %v", title, ended, endErr)
		}
	}
}

// crewSession returns the Published Session with the title.
func crewSession(t *testing.T, crew rundown.CrewRundown, title string) rundown.CrewSession {
	t.Helper()
	for _, found := range crew.Sessions {
		if found.Title == title {
			return found
		}
	}
	t.Fatalf("no Published Session %q", title)
	return rundown.CrewSession{}
}
