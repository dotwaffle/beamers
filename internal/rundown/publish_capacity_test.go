package rundown_test

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// ratedSessions is the Sessions and Entries of the rated ceiling profile
// in docs/capacity.md.
const ratedSessions = 5000

// BenchmarkPublishCheckAtTheRatedProfile measures a Preview and a refused
// Publish of 5,000 Session creations that use a Track without a
// Published version. Each Session fails, and each has the same fix.
func BenchmarkPublishCheckAtTheRatedProfile(b *testing.B) {
	storage, actor, eventID, _ := openRundownTestIn(b)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		b.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		b.Fatalf("create Rundown Queries: %v", err)
	}
	commandID, revision := 0, 0
	edit := func(input rundown.EditDraftInput) rundown.EditDraftResult {
		b.Helper()
		commandID++
		input.EventID, input.ExpectedDraftRevision = eventID, revision
		input.CommandID = "capacity-edit-" + strconv.Itoa(commandID)
		edited, editErr := commands.EditDraft(b.Context(), actor, input)
		if editErr != nil {
			b.Fatalf("edit the Draft: %v", editErr)
		}
		revision = edited.DraftRevision
		return edited
	}
	structure := edit(rundown.EditDraftInput{
		Locations: []rundown.LocationDraftInput{{Ref: "hall", Name: "Hall"}},
		Lanes:     []rundown.LaneDraftInput{{Ref: "main", Name: "Main", Location: rundown.TargetRef{Ref: "hall"}}},
	})
	preview := func(changeIDs ...int) rundown.PublishPreview {
		b.Helper()
		found, previewErr := queries.PublishPreview(b.Context(), actor, rundown.PublishPreviewInput{
			EventID: eventID, ChangeIDs: changeIDs,
		})
		if previewErr != nil {
			b.Fatalf("preview the Publish: %v", previewErr)
		}
		return found
	}
	publish := func(found rundown.PublishPreview) error {
		commandID++
		published, publishErr := commands.Publish(b.Context(), actor, rundown.PublishInput{
			EventID: eventID, CommandID: "capacity-publish-" + strconv.Itoa(commandID),
			Confirmation: rundown.PublishConfirmation{
				DraftRevision: found.DraftRevision, PublishedRevision: found.PublishedRevision,
				ChangeIDs: found.ChangeIDs, Fingerprint: found.Fingerprint,
			},
		})
		if publishErr == nil {
			revision = published.DraftRevision
		}
		return publishErr
	}
	if err = publish(preview()); err != nil {
		b.Fatalf("publish the Location and Lane: %v", err)
	}
	var locationID, laneID, trackID int
	for _, change := range structure.Changes {
		switch change.TargetType {
		case "Location":
			locationID = change.TargetID
		case "Lane":
			laneID = change.TargetID
		}
	}
	for _, change := range edit(rundown.EditDraftInput{Tracks: []rundown.TrackDraftInput{{Ref: "track", Name: "Track"}}}).Changes {
		trackID = change.TargetID
	}
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	var creations []int
	for batch := range ratedSessions / 500 {
		sessions := make([]rundown.SessionDraftInput, 0, 500)
		for index := range 500 {
			number := batch*500 + index
			sessions = append(sessions, rundown.SessionDraftInput{
				Ref: "session-" + strconv.Itoa(number), Title: "Session " + strconv.Itoa(number),
				Type: rundown.SessionBreak, AudienceVisibility: rundown.AudiencePublic,
				PlannedStart: start, PlannedEnd: start.Add(time.Hour), TimingPolicy: rundown.TimingFixedEnd,
				StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
				Lanes:     []rundown.TargetRef{{ID: laneID}},
				Locations: []rundown.TargetRef{{ID: locationID}},
				Tracks:    []rundown.TargetRef{{ID: trackID}},
			})
		}
		for _, change := range edit(rundown.EditDraftInput{Sessions: sessions}).Changes {
			if change.TargetType == "Session" {
				creations = append(creations, change.ID)
			}
		}
	}
	if len(creations) != ratedSessions {
		b.Fatalf("Session creations = %d, want %d", len(creations), ratedSessions)
	}
	b.Run("Preview", func(b *testing.B) {
		for b.Loop() {
			if failures := preview(creations...).ValidationFailures; len(failures) != ratedSessions {
				b.Fatalf("Preview failures = %d, want %d", len(failures), ratedSessions)
			}
		}
	})
	refused := preview(creations...)
	b.Run("refused Publish", func(b *testing.B) {
		for b.Loop() {
			if publishErr := publish(refused); !errors.Is(publishErr, rundown.ErrStalePreview) {
				b.Fatalf("Publish = %v, want %v", publishErr, rundown.ErrStalePreview)
			}
		}
	})
}
