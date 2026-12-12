package attachments

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/rundown"
)

// fourByteText returns count copies of a letter that UTF-8 encodes in four
// bytes. A limit that counts bytes refuses it at a quarter of the count.
func fourByteText(count int) string {
	return strings.Repeat("\U00020000", count)
}

// TestUploadCountsNameCharacters proves that an Attachment name of 200
// characters and an original filename of 255 characters reach storage, and
// that one character more is refused as an invalid name or filename, not as
// an internal error.
func TestUploadCountsNameCharacters(t *testing.T) {
	storage, producer, eventID := openAttachmentAuthorizationTest(t)
	now := time.Date(2026, time.August, 21, 10, 0, 0, 0, time.UTC)
	commands, err := rundown.NewCommands(storage, func() time.Time { return now }, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	start := time.Date(2026, time.August, 21, 12, 0, 0, 0, time.UTC)
	edited, err := commands.EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-upload-target",
		Locations: []rundown.LocationDraftInput{{Ref: "hall", Name: "Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "lane", Name: "Lane", Location: rundown.TargetRef{Ref: "hall"},
		}},
		Sessions: []rundown.SessionDraftInput{{
			Ref: "talk", Title: "Talk", Type: rundown.SessionPresentation,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       start, PlannedEnd: start.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
			Lanes:     []rundown.TargetRef{{Ref: "lane"}},
			Locations: []rundown.TargetRef{{Ref: "hall"}},
		}},
	})
	if err != nil {
		t.Fatalf("create upload target Draft: %v", err)
	}
	changeIDs := make([]int, 0, len(edited.Changes))
	sessionID := 0
	for _, change := range edited.Changes {
		changeIDs = append(changeIDs, change.ID)
		if change.TargetType == "Session" {
			sessionID = change.TargetID
		}
	}
	preview, err := queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{
		EventID: eventID, ChangeIDs: changeIDs,
	})
	if err != nil {
		t.Fatalf("preview upload target Publish: %v", err)
	}
	if _, err = commands.Publish(t.Context(), producer, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-upload-target",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish upload target: %v", err)
	}
	service, err := New(t.Context(), storage, t.TempDir(), func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Attachment service: %v", err)
	}
	upload := func(commandID, name, filename string) (Version, error) {
		return service.UploadForCrew(t.Context(), producer, CrewUploadInput{
			EventID: eventID, TargetID: sessionID, TargetType: TargetPresentation,
			CommandID: commandID, Name: name, OriginalFilename: filename,
			Body: strings.NewReader("payload"),
		})
	}

	refusals := []struct {
		name           string
		uploadName     string
		uploadFilename string
		want           error
	}{
		{name: "name", uploadName: fourByteText(201), uploadFilename: "slides.bin", want: ErrInvalidName},
		{name: "filename", uploadName: "Slides", uploadFilename: fourByteText(256), want: ErrInvalidFilename},
	}
	for _, refusal := range refusals {
		t.Run("refuse "+refusal.name, func(t *testing.T) {
			if _, uploadErr := upload("refuse-long-"+refusal.name, refusal.uploadName, refusal.uploadFilename); !errors.Is(uploadErr, refusal.want) {
				t.Fatalf("upload with a %s one character over the limit: error = %v, want %v",
					refusal.name, uploadErr, refusal.want)
			}
		})
	}
	created, err := upload("upload-at-character-limits", fourByteText(200), fourByteText(255))
	if err != nil {
		t.Fatalf("upload at every character limit: %v", err)
	}
	if utf8.RuneCountInString(created.Name) != 200 || utf8.RuneCountInString(created.OriginalFilename) != 255 {
		t.Errorf("uploaded Attachment name and filename have %d and %d characters, want 200 and 255",
			utf8.RuneCountInString(created.Name), utf8.RuneCountInString(created.OriginalFilename))
	}
}
