package attachments

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// assertFinalFilesPaths fails when a component of an exported path does
// not fit, when a file path lacks the IDs of its Track, Session, Entry, or
// Attachment Version, or when two files share a path. A failure prints
// lengths, not names.
func assertFinalFilesPaths(t *testing.T, files []FinalFilesFile) {
	t.Helper()

	seen := make(map[string]bool, len(files))
	for index, file := range files {
		if seen[file.Path] {
			t.Errorf("file %d shares its exported path with another file", index)
		}
		seen[file.Path] = true
		assertPathComponents(t, fmt.Sprintf("file %d", index), file.Path)
		wants := []string{
			fmt.Sprintf("--session-%d/", file.SessionID),
			fmt.Sprintf("--attachment-%d-version-%d", file.AttachmentID, file.Version),
		}
		if file.TrackID != 0 {
			wants = append(wants, fmt.Sprintf("--track-%d/", file.TrackID))
		}
		if file.EntryID != 0 {
			wants = append(wants, fmt.Sprintf("--entry-%d/", file.EntryID))
		}
		for _, want := range wants {
			if !strings.Contains(file.Path, want) {
				t.Errorf("file %d path lacks the ID suffix %q", index, want)
			}
		}
	}
}

// assertPathComponents fails when a component of an exported path is empty,
// longer than maxExportComponentBytes, or not valid UTF-8.
func assertPathComponents(t *testing.T, label, exported string) {
	t.Helper()

	for component := range strings.SplitSeq(exported, "/") {
		if component == "" || len(component) > maxExportComponentBytes ||
			!utf8.ValidString(component) {
			t.Errorf("%s has a path component of %d bytes (valid UTF-8: %t), want 1 to %d",
				label, len(component), utf8.ValidString(component), maxExportComponentBytes)
		}
	}
}

// TestFinalFilesPathComponentsFitNameLimit proves that a Track, Session,
// Entry, and filename at their character limits give components of at most
// 255 bytes, that names that differ only after the cut stay distinct, and
// that a long extension cannot push out the stem.
func TestFinalFilesPathComponentsFitNameLimit(t *testing.T) {
	long := fourByteText(199)
	version := func(id, sessionID int, sessionTitle, filename string) store.FinalFileVersion {
		return store.FinalFileVersion{
			AttachmentVersion: store.AttachmentVersion{
				ID: id, AttachmentID: id, Version: 1, EventID: 4,
				OwnerType: store.UploadTargetEntry, OwnerID: 9,
				Name: fourByteText(200), OriginalFilename: filename,
			},
			SessionID: sessionID, SessionTitle: sessionTitle, SessionType: "Competition",
			EntryID: 9, EntryName: fourByteText(200),
			Tracks: []store.FinalFileTrack{{ID: 3, Name: fourByteText(200)}},
		}
	}
	versions := []store.FinalFileVersion{
		version(11, 6, long+"A", fourByteText(250)+"A.pdf"),
		version(12, 6, long+"A", fourByteText(250)+"B.pdf"),
		version(13, 7, long+"B", fourByteText(255)),
		version(14, 7, long+"B", "x."+fourByteText(253)),
		version(15, 7, long+"B", strings.Repeat("a", 251)+".pdf"),
	}
	var files []FinalFilesFile
	for _, candidate := range versions {
		files = append(files, finalFilesFiles(candidate)...)
	}
	assertFinalFilesPaths(t, files)
	for _, file := range files[:2] {
		if !strings.HasSuffix(file.Path, ".pdf") {
			t.Errorf("file %d lost the .pdf extension", file.AttachmentID)
		}
	}
	if extension := filepath.Ext(files[3].Path); len(extension) > maxExportExtensionBytes ||
		!strings.HasPrefix(files[3].Path[strings.LastIndex(files[3].Path, "/")+1:], "x--attachment-14-") {
		t.Errorf("long extension has %d bytes, want at most %d, after the stem and suffix",
			len(extension), maxExportExtensionBytes)
	}
}

// TestFinalFilesExportFitsLongNames writes a directory export and a ZIP
// export for a Track, two Sessions, and three filenames at their character
// limits. The names of each pair differ only after the cut.
func TestFinalFilesExportFitsLongNames(t *testing.T) {
	dataDir := t.TempDir()
	storage, producer, eventID := openAttachmentAuthorizationTestIn(t, dataDir)
	now := time.Date(2026, time.August, 21, 10, 0, 0, 0, time.UTC)
	long := fourByteText(199)
	sessionIDs := publishLongNameSessions(t, storage, producer, eventID, now, long+"A", long+"B")
	service, err := New(t.Context(), storage, t.TempDir(), func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Attachment service: %v", err)
	}
	uploads := []struct {
		sessionID int
		filename  string
	}{
		{sessionID: sessionIDs[0], filename: fourByteText(250) + "A.pdf"},
		{sessionID: sessionIDs[0], filename: fourByteText(250) + "B.pdf"},
		{sessionID: sessionIDs[1], filename: fourByteText(255)},
	}
	for index, upload := range uploads {
		created, uploadErr := service.UploadForCrew(t.Context(), producer, CrewUploadInput{
			EventID: eventID, TargetID: upload.sessionID, TargetType: TargetPresentation,
			CommandID: fmt.Sprintf("upload-long-name-%d", index), Name: fourByteText(200),
			OriginalFilename: upload.filename,
			Body:             strings.NewReader(fmt.Sprintf("payload-%d", index)),
		})
		if uploadErr != nil {
			t.Fatalf("upload long-name file %d: %v", index, uploadErr)
		}
		if err = storetest.MarkAttachmentVersionFinal(
			t.Context(), filepath.Join(dataDir, "beamers.db"), created.ID,
		); err != nil {
			t.Fatalf("mark long-name file %d Final: %v", index, err)
		}
	}
	fireLongNameReleaseCue(t, service, producer, eventID)

	outputDir := filepath.Join(t.TempDir(), "final-files")
	plan, err := service.PlanFinalFiles(t.Context(), eventID, outputDir)
	if err != nil {
		t.Fatalf("plan Final Files Export: %v", err)
	}
	if len(plan.Files) != len(uploads) {
		t.Fatalf("Final Files Export plan has %d files, want %d", len(plan.Files), len(uploads))
	}
	assertFinalFilesPaths(t, plan.Files)
	want := make([]string, 0, len(plan.Files))
	for _, file := range plan.Files {
		want = append(want, file.Path)
	}

	t.Run("directory", func(t *testing.T) {
		if _, writeErr := service.WriteFinalFilesDirectory(
			t.Context(), eventID, outputDir, plan.PreviewDigest,
		); writeErr != nil {
			t.Fatalf("write Final Files Export directory: %v", writeErr)
		}
		var written []string
		if walkErr := filepath.WalkDir(outputDir, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return walkErr
			}
			relative, relErr := filepath.Rel(outputDir, name)
			if relErr == nil && relative != "manifest.json" {
				assertPathComponents(t, "written file", filepath.ToSlash(relative))
				written = append(written, filepath.ToSlash(relative))
			}
			return relErr
		}); walkErr != nil {
			t.Fatalf("list Final Files Export directory: %v", walkErr)
		}
		slices.Sort(written)
		if !slices.Equal(written, want) {
			t.Errorf("directory export wrote %d files that differ from the %d planned paths", len(written), len(want))
		}
	})

	t.Run("ZIP", func(t *testing.T) {
		zipPlan, planErr := service.PlanFinalFiles(t.Context(), eventID, "")
		if planErr != nil {
			t.Fatalf("plan Final Files Export download: %v", planErr)
		}
		var archive bytes.Buffer
		if writeErr := service.WriteFinalFilesZIP(
			t.Context(), eventID, zipPlan.PreviewDigest, &archive,
		); writeErr != nil {
			t.Fatalf("write Final Files Export ZIP: %v", writeErr)
		}
		reader, readErr := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
		if readErr != nil {
			t.Fatalf("open Final Files Export ZIP: %v", readErr)
		}
		var entries []string
		for _, file := range reader.File {
			if file.Name != "manifest.json" {
				assertPathComponents(t, "ZIP entry", file.Name)
				entries = append(entries, file.Name)
			}
		}
		slices.Sort(entries)
		if !slices.Equal(entries, want) {
			t.Errorf("ZIP export has %d entries that differ from the %d planned paths", len(entries), len(want))
		}
	})
}

// publishLongNameSessions publishes one Track and two Presentation Sessions
// in it, and returns the Session IDs in the order of titles.
func publishLongNameSessions(
	t *testing.T,
	storage *store.SQLite,
	producer auth.Account,
	eventID int,
	now time.Time,
	titles ...string,
) []int {
	t.Helper()

	commands, err := rundown.NewCommands(storage, func() time.Time { return now }, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	start := time.Date(2026, time.August, 21, 12, 0, 0, 0, time.UTC)
	sessions := make([]rundown.SessionDraftInput, 0, len(titles))
	for index, title := range titles {
		planned := start.Add(time.Duration(index) * time.Hour)
		sessions = append(sessions, rundown.SessionDraftInput{
			Ref: fmt.Sprintf("talk-%d", index), Title: title, Type: rundown.SessionPresentation,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       planned, PlannedEnd: planned.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
			Lanes:     []rundown.TargetRef{{Ref: "lane"}},
			Locations: []rundown.TargetRef{{Ref: "hall"}},
			Tracks:    []rundown.TargetRef{{Ref: "track"}},
		})
	}
	edited, err := commands.EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-long-name-sessions",
		Locations: []rundown.LocationDraftInput{{Ref: "hall", Name: "Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "lane", Name: "Lane", Location: rundown.TargetRef{Ref: "hall"},
		}},
		Tracks:   []rundown.TrackDraftInput{{Ref: "track", Name: fourByteText(200)}},
		Sessions: sessions,
	})
	if err != nil {
		t.Fatalf("create long-name Draft: %v", err)
	}
	changeIDs := make([]int, 0, len(edited.Changes))
	for _, change := range edited.Changes {
		changeIDs = append(changeIDs, change.ID)
	}
	preview, err := queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{
		EventID: eventID, ChangeIDs: changeIDs,
	})
	if err != nil {
		t.Fatalf("preview long-name Publish: %v", err)
	}
	if _, err = commands.Publish(t.Context(), producer, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-long-name-sessions",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish long-name Sessions: %v", err)
	}
	published, err := queries.CrewRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("load long-name Rundown: %v", err)
	}
	ids := make([]int, len(titles))
	for _, session := range published.Sessions {
		if index := slices.Index(titles, session.Title); index >= 0 {
			ids[index] = session.ID
		}
	}
	if slices.Contains(ids, 0) {
		t.Fatalf("published Rundown lacks a long-name Session: IDs %v", ids)
	}
	return ids
}

// fireLongNameReleaseCue makes every Final public Version of the Event
// eligible for export.
func fireLongNameReleaseCue(t *testing.T, service *Service, producer auth.Account, eventID int) {
	t.Helper()

	if _, err := service.ConfigureEventRelease(t.Context(), producer, ConfigureEventReleaseInput{
		EventID: eventID, Policy: ReleaseOnEventCue, CommandID: "configure-long-name-release",
	}); err != nil {
		t.Fatalf("configure Event release cue: %v", err)
	}
	preview, err := service.PreviewReleaseCue(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("preview Event release cue: %v", err)
	}
	if _, err = service.FireReleaseCue(t.Context(), producer, FireReleaseCueInput{
		EventID: eventID, ExpectedRevision: preview.Configuration.Revision,
		PreviewFingerprint: preview.Fingerprint, Confirmed: true,
		CommandID: "fire-long-name-release",
	}); err != nil {
		t.Fatalf("fire Event release cue: %v", err)
	}
}
