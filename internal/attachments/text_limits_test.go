package attachments

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store"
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
	sessionID := publishUploadTarget(t, storage, producer, eventID, now)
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

// publishUploadTarget publishes one Presentation Session for uploads and
// returns its ID.
func publishUploadTarget(
	t *testing.T,
	storage *store.SQLite,
	producer auth.Account,
	eventID int,
	now time.Time,
) int {
	t.Helper()

	sessionID := 0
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
	return sessionID
}

// TestReopenReasonCountsCharacters proves that a Reopen Window keeps a
// reason of 1000 four-byte characters, and that one character more is
// refused as invalid input, not as an internal error.
func TestReopenReasonCountsCharacters(t *testing.T) {
	storage, producer, eventID := openAttachmentAuthorizationTest(t)
	now := time.Date(2026, time.August, 21, 10, 0, 0, 0, time.UTC)
	sessionID := publishUploadTarget(t, storage, producer, eventID, now)
	service, err := New(t.Context(), storage, t.TempDir(), func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Attachment service: %v", err)
	}
	reopen := func(commandID string, count int) (store.ReopenWindow, error) {
		return service.CreateReopenWindow(t.Context(), producer, ReopenInput{
			EventID: eventID, TargetID: sessionID, TargetType: TargetPresentation,
			Reason: fourByteText(count), ExpiresAt: now.Add(time.Hour), CommandID: commandID,
		})
	}
	if _, err = reopen("refuse-long-reopen-reason", MaxReopenReasonCharacters+1); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Reopen Window reason one character over the limit: error = %v, want %v", err, ErrInvalidInput)
	}
	window, err := reopen("reopen-at-reason-limit", MaxReopenReasonCharacters)
	if err != nil {
		t.Fatalf("Reopen Window reason at the character limit: %v", err)
	}
	if count := utf8.RuneCountInString(window.Reason); count != MaxReopenReasonCharacters {
		t.Errorf("stored Reopen Window reason has %d characters, want %d", count, MaxReopenReasonCharacters)
	}
}

// TestUploadLimitsMediaType proves that an upload keeps a media type of 255
// bytes, and that both upload callers refuse one byte more as an invalid
// media type, not as an internal error.
func TestUploadLimitsMediaType(t *testing.T) {
	storage, producer, eventID := openAttachmentAuthorizationTest(t)
	now := time.Date(2026, time.August, 21, 10, 0, 0, 0, time.UTC)
	sessionID := publishUploadTarget(t, storage, producer, eventID, now)
	service, err := New(t.Context(), storage, t.TempDir(), func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Attachment service: %v", err)
	}
	mediaType := func(length int) string {
		return "application/" + strings.Repeat("x", length-len("application/"))
	}
	crewUpload := func(commandID, value string) (Version, error) {
		return service.UploadForCrew(t.Context(), producer, CrewUploadInput{
			EventID: eventID, TargetID: sessionID, TargetType: TargetPresentation,
			CommandID: commandID, Name: "Slides", OriginalFilename: "slides.bin",
			MediaType: value, Body: strings.NewReader("payload"),
		})
	}
	if _, err = crewUpload("refuse-long-media-type", mediaType(maxMediaTypeBytes+1)); !errors.Is(err, ErrInvalidMediaType) ||
		!errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Crew upload with a media type one byte over the limit: error = %v, want %v", err, ErrInvalidMediaType)
	}
	holder := producer
	holder.Administrator = false
	holder.EventRoles = nil
	holder.EventScopes = nil
	if _, err = service.UploadForAccount(t.Context(), holder, AccountUploadInput{
		EventID: eventID, TargetID: sessionID, TargetType: TargetPresentation,
		CommandID: "refuse-long-account-media-type", Name: "Slides", OriginalFilename: "slides.bin",
		MediaType: mediaType(maxMediaTypeBytes + 1), Body: strings.NewReader("payload"),
	}); !errors.Is(err, ErrInvalidMediaType) {
		t.Fatalf("Account upload with a media type one byte over the limit: error = %v, want %v", err, ErrInvalidMediaType)
	}
	created, err := crewUpload("upload-at-media-type-limit", mediaType(maxMediaTypeBytes))
	if err != nil {
		t.Fatalf("upload with a media type at the limit: %v", err)
	}
	if len(created.MediaType) != maxMediaTypeBytes {
		t.Errorf("stored media type has %d bytes, want %d", len(created.MediaType), maxMediaTypeBytes)
	}
}

// TestUploadStoresCheckedFilename proves that an upload stores the
// filename that it checks: the last path element without surrounding
// spaces.
func TestUploadStoresCheckedFilename(t *testing.T) {
	storage, producer, eventID := openAttachmentAuthorizationTest(t)
	now := time.Date(2026, time.August, 21, 10, 0, 0, 0, time.UTC)
	sessionID := publishUploadTarget(t, storage, producer, eventID, now)
	service, err := New(t.Context(), storage, t.TempDir(), func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Attachment service: %v", err)
	}
	created, err := service.UploadForCrew(t.Context(), producer, CrewUploadInput{
		EventID: eventID, TargetID: sessionID, TargetType: TargetPresentation,
		CommandID: "upload-padded-filename", Name: "Slides",
		OriginalFilename: "  talks/slides.pdf  ", Body: strings.NewReader("payload"),
	})
	if err != nil {
		t.Fatalf("upload with a padded filename: %v", err)
	}
	if created.OriginalFilename != "slides.pdf" {
		t.Errorf("stored filename = %q, want %q", created.OriginalFilename, "slides.pdf")
	}
}
