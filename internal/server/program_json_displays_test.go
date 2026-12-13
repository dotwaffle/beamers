package server

import (
	"net"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/rundown"
)

// TestProgramJSONChannelWithoutActiveEventCrew reads the channel of a
// Competition as a Producer of its Event while no Event is Active. The
// Account has no Crew role in the Active Event, so it sees no Display
// summaries, and the read still answers the channel.
func TestProgramJSONChannelWithoutActiveEventCrew(t *testing.T) {
	t.Parallel()
	_, token, installation, displayStream := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	administrator, err := installation.Authentication().Sessions().Authenticate(t.Context(), token)
	if err != nil {
		t.Fatalf("authenticate Administrator: %v", err)
	}
	event, err := installation.Events().Create(t.Context(), administrator, events.CreateInput{
		Name: "Inactive Event", PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-22",
		Timezone: "UTC", EventLocale: "en-GB", ContentLanguage: "en",
		EventDayBoundary: "06:00", EntryDefaultDisposition: "Included",
		CommandID: "inactive-create-event",
	})
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	if _, err = installation.Events().GrantEventAccess(
		t.Context(), administrator, event.ID, administrator.ID, "Producer", "inactive-grant-producer",
	); err != nil {
		t.Fatalf("grant Producer: %v", err)
	}
	producer, err := installation.Authentication().Sessions().Authenticate(t.Context(), token)
	if err != nil {
		t.Fatalf("refresh authorization: %v", err)
	}
	sessionID := publishInactiveCompetition(t, installation.RundownCommands(), installation.RundownQueries(), producer, event.ID)
	producer.Administrator = false
	handlers := programJSONHandlers{
		service: installation.ProgramControl(), displays: installation.Displays(),
		displayStream: displayStream,
	}
	answer, err := handlers.channel(t.Context(), producer, nil, programJSONRead{
		eventID: event.ID, sessionID: sessionID,
	})
	if err != nil {
		t.Fatalf("channel read without Active Event Crew role = %v, want the channel", err)
	}
	if answer.Channel.SessionID != sessionID || len(answer.Channel.ConsumingDisplays) != 0 {
		t.Fatalf("channel = Session %d with %d Displays, want Session %d with none",
			answer.Channel.SessionID, len(answer.Channel.ConsumingDisplays), sessionID)
	}
}

func publishInactiveCompetition(
	t *testing.T,
	commands *rundown.Commands,
	queries *rundown.Queries,
	producer auth.Account,
	eventID int,
) int {
	t.Helper()
	start := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	edited, err := commands.EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: eventID, CommandID: "inactive-create-draft",
		Locations: []rundown.LocationDraftInput{{Ref: "hall", Name: "Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "lane", Name: "Lane", Location: rundown.TargetRef{Ref: "hall"},
		}},
		Sessions: []rundown.SessionDraftInput{{
			Ref: "competition", Title: "Competition", Type: rundown.SessionCompetition,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       start, PlannedEnd: start.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundaryHard,
			SubmissionDeadline: start.Add(-time.Hour),
			Lanes:              []rundown.TargetRef{{Ref: "lane"}},
			Locations:          []rundown.TargetRef{{Ref: "hall"}},
		}},
	})
	if err != nil {
		t.Fatalf("create Draft: %v", err)
	}
	changeIDs := make([]int, 0, len(edited.Changes))
	for _, change := range edited.Changes {
		changeIDs = append(changeIDs, change.ID)
	}
	preview, err := queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{
		EventID: eventID, ChangeIDs: changeIDs,
	})
	if err != nil {
		t.Fatalf("preview Publish: %v", err)
	}
	if _, err = commands.Publish(t.Context(), producer, rundown.PublishInput{
		EventID: eventID, CommandID: "inactive-publish",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish Rundown: %v", err)
	}
	crew, err := queries.CrewRundown(t.Context(), producer, eventID)
	if err != nil || len(crew.Sessions) != 1 {
		t.Fatalf("load Competition Session = %+v, %v", crew, err)
	}
	return crew.Sessions[0].ID
}
