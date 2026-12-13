package acceptance_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	competitionv1 "github.com/dotwaffle/beamers/gen/beamers/competition/v1"
	"github.com/dotwaffle/beamers/gen/beamers/competition/v1/competitionv1connect"
	rundownv1 "github.com/dotwaffle/beamers/gen/beamers/rundown/v1"
	"github.com/dotwaffle/beamers/gen/beamers/rundown/v1/rundownv1connect"
	sessionv1 "github.com/dotwaffle/beamers/gen/beamers/session/v1"
	"github.com/dotwaffle/beamers/gen/beamers/session/v1/sessionv1connect"
)

func TestAnonymousUploadLinkRoutesAreRemoved(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	presentationID := prepareActiveSchedule(t, administrator, server)
	issued := requestJSON(
		t.Context(),
		administrator,
		server.address,
		"/crew/events/1/upload-links",
		map[string]any{
			"target_type": "Presentation",
			"target_id":   presentationID,
			"command_id":  "removed-upload-link-issuance",
		},
	)
	if issued.status != http.StatusNotFound {
		t.Fatalf("removed Upload Link issuance = %d %q", issued.status, issued.body)
	}
	for _, path := range []string{
		"/crew/events/1/upload-links/1/revoke",
		"/upload/retired-credential",
	} {
		result := requestJSON(
			t.Context(),
			administrator,
			server.address,
			path,
			map[string]string{"command_id": "removed-upload-link-route"},
		)
		if result.status != http.StatusNotFound {
			t.Fatalf("removed Upload Link route %q = %d %q", path, result.status, result.body)
		}
	}
	server.stop(t)
}

func TestFinalAttachmentsReleaseByPolicyAndSurviveRestart(t *testing.T) {
	fixture := prepareReleasedEntryAttachments(t)
	administrator, server := fixture.administrator, fixture.server
	competitionID, entryID := fixture.competitionID, fixture.entryID
	competitionClient := fixture.competitionClient
	publicVersion := fixture.publicVersion
	sessionClient := connectClient(sessionv1connect.NewSessionControlServiceClient, administrator, server.address)

	override := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		fmt.Sprintf("/crew/events/1/competitions/%d/attachment-release", competitionID),
		map[string]any{
			"policy": "OnEventReleaseCue", "override": true, "expected_revision": 0,
			"command_id": "configure-cue-attachment-release",
		},
	)
	if override.status != http.StatusOK {
		t.Fatalf("configure Competition Attachment release = %d: %s", override.status, override.body)
	}
	assertReleasedAttachmentsOnListeners(t, server)
	staleOverride := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		fmt.Sprintf("/crew/events/1/competitions/%d/attachment-release", competitionID),
		map[string]any{
			"policy": "OnEnded", "override": true, "expected_revision": 0,
			"command_id": "stale-competition-attachment-release",
		},
	)
	if staleOverride.status != http.StatusConflict {
		t.Fatalf("stale Competition Attachment release = %d: %s", staleOverride.status, staleOverride.body)
	}
	staleOverrideRetry := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		fmt.Sprintf("/crew/events/1/competitions/%d/attachment-release", competitionID),
		map[string]any{
			"policy": "OnEnded", "override": true, "expected_revision": 0,
			"command_id": "stale-competition-attachment-release",
		},
	)
	if staleOverrideRetry.status != http.StatusConflict {
		t.Fatalf(
			"retried stale Competition Attachment release = %d: %s",
			staleOverrideRetry.status,
			staleOverrideRetry.body,
		)
	}
	rundownClient := connectClient(rundownv1connect.NewRundownServiceClient, administrator, server.address)
	rundown, err := rundownClient.GetCrewRundown(t.Context(), connect.NewRequest(
		&rundownv1.GetCrewRundownRequest{EventId: 1},
	))
	if err != nil {
		t.Fatalf("load ceremony Session for Attachment Release Cue: %v", err)
	}
	var cueSessionID, presentationID int64
	for _, candidate := range rundown.Msg.GetSessions() {
		if candidate.GetType() == rundownv1.SessionType_SESSION_TYPE_CEREMONY {
			cueSessionID = candidate.GetId()
		}
		if candidate.GetType() == rundownv1.SessionType_SESSION_TYPE_PRESENTATION {
			presentationID = candidate.GetId()
		}
	}
	if cueSessionID == 0 || presentationID == 0 {
		t.Fatal("published Ceremony or Presentation missing for bound Attachment Release Cue")
	}
	invalidBinding := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		"/crew/events/1/attachment-release",
		map[string]any{
			"policy": "OnEventReleaseCue", "cue_session_id": presentationID,
			"expected_revision": 1, "command_id": "reject-nonceremony-release-cue",
		},
	)
	if invalidBinding.status != http.StatusNotFound {
		t.Fatalf("non-Ceremony Attachment Release Cue = %d: %s", invalidBinding.status, invalidBinding.body)
	}
	bound := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		"/crew/events/1/attachment-release",
		map[string]any{
			"policy": "OnEventReleaseCue", "cue_session_id": cueSessionID,
			"expected_revision": 1, "command_id": "bind-attachment-release-cue",
		},
	)
	if bound.status != http.StatusOK {
		t.Fatalf("bind Attachment Release Cue = %d: %s", bound.status, bound.body)
	}
	if _, err = sessionClient.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: cueSessionID, CommandId: "start-attachment-release-cue",
		ExpectedLiveStateRevision: proto.Int64(0),
	})); err != nil {
		t.Fatalf("start bound Attachment Release Cue Session: %v", err)
	}
	assertReleasedAttachmentsOnListeners(t, server, publicVersion.ID)
	cuePreview := requestJSONMethod(
		t.Context(), http.MethodGet, administrator, server.address,
		"/crew/events/1/attachment-release-cue", nil,
	)
	var releaseImpact struct {
		Fingerprint string `json:"fingerprint"`
	}
	if err = json.Unmarshal([]byte(cuePreview.body), &releaseImpact); err != nil ||
		cuePreview.status != http.StatusOK || releaseImpact.Fingerprint == "" {
		t.Fatalf("preview Attachment Release Cue = %d: %s (%v)", cuePreview.status, cuePreview.body, err)
	}
	cue := requestJSON(
		t.Context(), administrator, server.address, "/crew/events/1/attachment-release-cue",
		map[string]any{
			"expected_revision": 3, "preview_fingerprint": releaseImpact.Fingerprint,
			"confirmed": true, "command_id": "fire-attachment-release-cue",
		},
	)
	if cue.status != http.StatusOK {
		t.Fatalf("fire Attachment Release Cue = %d: %s", cue.status, cue.body)
	}
	assertReleasedAttachmentsOnListeners(t, server, publicVersion.ID)

	current, err := competitionClient.GetCompetition(t.Context(), connect.NewRequest(
		&competitionv1.GetCompetitionRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil || len(current.Msg.GetEntries()) != 1 {
		t.Fatalf("load Entry for Release Hold = %+v, %v", current, err)
	}
	entryHeld, err := competitionClient.SetEntryReleaseHold(t.Context(), connect.NewRequest(
		&competitionv1.SetEntryReleaseHoldRequest{
			EventId: 1, SessionId: competitionID, EntryId: entryID,
			CommandId:        "hold-entry-attachments",
			ExpectedRevision: current.Msg.GetEntries()[0].GetRevision(),
			Hold:             true,
			CrewReason:       "review public package",
		},
	))
	if err != nil || !entryHeld.Msg.GetEntry().GetReleaseHold() {
		t.Fatalf("apply Entry Release Hold = %+v, %v", entryHeld, err)
	}
	assertReleasedAttachmentsOnListeners(t, server)
	assertPublicAttachmentOnListeners(
		t, server, publicVersion.ID,
		http.StatusNotFound, "Attachment Version not found\n",
	)
	entryLifted, err := competitionClient.SetEntryReleaseHold(t.Context(), connect.NewRequest(
		&competitionv1.SetEntryReleaseHoldRequest{
			EventId: 1, SessionId: competitionID, EntryId: entryID,
			CommandId:        "lift-entry-attachment-hold",
			ExpectedRevision: entryHeld.Msg.GetEntry().GetRevision(),
			CrewReason:       "public package reviewed",
		},
	))
	if err != nil || entryLifted.Msg.GetEntry().GetReleaseHold() {
		t.Fatalf("lift Entry Release Hold = %+v, %v", entryLifted, err)
	}
	assertReleasedAttachmentsOnListeners(t, server, publicVersion.ID)

	held := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		fmt.Sprintf("/crew/events/1/attachment-versions/%d/release", publicVersion.ID),
		map[string]any{
			"hold": true, "expected_revision": 0,
			"command_id": "hold-public-attachment",
		},
	)
	if held.status != http.StatusOK {
		t.Fatalf("hold public Attachment = %d: %s", held.status, held.body)
	}
	staleHold := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		fmt.Sprintf("/crew/events/1/attachment-versions/%d/release", publicVersion.ID),
		map[string]any{
			"hold": false, "expected_revision": 0,
			"command_id": "reject-stale-public-attachment-hold",
		},
	)
	if staleHold.status != http.StatusConflict {
		t.Fatalf("stale public Attachment hold = %d: %s", staleHold.status, staleHold.body)
	}
	assertReleasedAttachmentsOnListeners(t, server)
	assertPublicAttachmentOnListeners(
		t, server, publicVersion.ID,
		http.StatusNotFound, "Attachment Version not found\n",
	)
	lifted := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		fmt.Sprintf("/crew/events/1/attachment-versions/%d/release", publicVersion.ID),
		map[string]any{
			"hold": false, "expected_revision": 1,
			"command_id": "lift-public-attachment-hold",
		},
	)
	if lifted.status != http.StatusOK {
		t.Fatalf("lift public Attachment hold = %d: %s", lifted.status, lifted.body)
	}
	staleHoldRetry := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		fmt.Sprintf("/crew/events/1/attachment-versions/%d/release", publicVersion.ID),
		map[string]any{
			"hold": false, "expected_revision": 0,
			"command_id": "reject-stale-public-attachment-hold",
		},
	)
	if staleHoldRetry.status != http.StatusConflict {
		t.Fatalf(
			"retried stale public Attachment hold = %d: %s",
			staleHoldRetry.status,
			staleHoldRetry.body,
		)
	}
	audit := get(t, administrator, server.address, "/admin/audit")
	auditBody, readErr := io.ReadAll(audit.Body)
	closeErr := audit.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read Attachment release Audit history: %v", err)
	}
	if bytes.Count(auditBody, []byte(`"action":"ConfigureCompetitionAttachmentRelease"`)) != 2 ||
		bytes.Count(auditBody, []byte(`"reason":"stale_revision"`)) != 2 ||
		!bytes.Contains(auditBody, []byte(`"reason":"attachment_target_not_found"`)) {
		t.Fatalf("Attachment release rejection Audit evidence = %s", auditBody)
	}

	dataDir, bin := server.dataDir, server.bin
	server.stop(t)
	restarted := startBeamersWithPublicListener(t, bin, dataDir)
	assertReleasedAttachmentsOnListeners(t, restarted, publicVersion.ID)
	assertPublicAttachmentOnListeners(
		t, restarted, publicVersion.ID, http.StatusOK, "public release",
	)
	prepareAndActivateSecondEvent(t, administrator, restarted)
	assertReleasedAttachmentsOnListeners(t, restarted)
	assertPublicAttachmentOnListeners(
		t, restarted, publicVersion.ID,
		http.StatusNotFound, "Attachment Version not found\n",
	)
	restarted.stop(t)
}

func TestFinalFilesExportDownloadAndDestination(t *testing.T) {
	fixture := prepareReleasedEntryAttachments(t)
	administrator, server := fixture.administrator, fixture.server

	unauthenticatedPreview := requestJSON(
		t.Context(), http.DefaultClient, server.address,
		"/admin/final-files/preview",
		map[string]any{"event_id": 1},
	)
	if unauthenticatedPreview.status != http.StatusUnauthorized {
		t.Fatalf(
			"unauthenticated Final Files Export preview = %d: %s",
			unauthenticatedPreview.status, unauthenticatedPreview.body,
		)
	}
	webPreview := requestJSON(
		t.Context(), administrator, server.address,
		"/admin/final-files/preview",
		map[string]any{"event_id": 1},
	)
	var downloadable struct {
		PreviewDigest string `json:"preview_digest"`
		Files         []struct {
			Path string `json:"path"`
		} `json:"files"`
	}
	if decodeErr := json.Unmarshal([]byte(webPreview.body), &downloadable); decodeErr != nil ||
		webPreview.status != http.StatusOK ||
		downloadable.PreviewDigest == "" ||
		len(downloadable.Files) != 1 {
		t.Fatalf(
			"Administrator Final Files Export preview = %d: %s (%v)",
			webPreview.status, webPreview.body, decodeErr,
		)
	}
	download := requestJSON(
		t.Context(), administrator, server.address,
		"/admin/final-files",
		map[string]any{
			"event_id":       1,
			"preview_digest": downloadable.PreviewDigest,
		},
	)
	if download.status != http.StatusOK ||
		download.header.Get("Content-Type") != "application/zip" {
		t.Fatalf(
			"Administrator Final Files Export download = %d, %q: %s",
			download.status, download.header.Get("Content-Type"), download.body,
		)
	}
	archive, err := zip.NewReader(
		bytes.NewReader([]byte(download.body)),
		int64(len(download.body)),
	)
	if err != nil {
		t.Fatalf("open Final Files Export download: %v", err)
	}
	if len(archive.File) != 2 ||
		archive.File[0].Name != downloadable.Files[0].Path ||
		archive.File[1].Name != "manifest.json" {
		t.Fatalf("Final Files Export download entries = %+v", archive.File)
	}

	dataDir, bin := server.dataDir, server.bin
	server.stop(t)

	outputDir := filepath.Join(t.TempDir(), "final-files")
	var preview struct {
		PreviewDigest string   `json:"preview_digest"`
		Collisions    []string `json:"collisions"`
		Files         []struct {
			Path             string `json:"path"`
			SHA256           string `json:"sha256"`
			OriginalFilename string `json:"original_filename"`
		} `json:"files"`
	}
	if err = json.Unmarshal([]byte(runBeamersOutput(
		t, bin,
		"export-final-files", "preview",
		"--data-dir", dataDir,
		"--event-id", "1",
		"--output", outputDir,
	)), &preview); err != nil {
		t.Fatalf("decode Final Files Export preview: %v", err)
	}
	if preview.PreviewDigest == "" || len(preview.Collisions) != 0 || len(preview.Files) != 1 {
		t.Fatalf("Final Files Export preview = %+v", preview)
	}
	exported := preview.Files[0]
	if !strings.HasPrefix(exported.Path, "untracked/competitions/") ||
		exported.OriginalFilename != "public.txt" ||
		exported.SHA256 == "" {
		t.Fatalf("Final Files Export file = %+v", exported)
	}
	otherOutput := filepath.Join(t.TempDir(), "other-final-files")
	var otherPreview struct {
		PreviewDigest string `json:"preview_digest"`
	}
	if err = json.Unmarshal([]byte(runBeamersOutput(
		t, bin,
		"export-final-files", "preview",
		"--data-dir", dataDir,
		"--event-id", "1",
		"--output", otherOutput,
	)), &otherPreview); err != nil {
		t.Fatalf("decode alternate Final Files Export preview: %v", err)
	}
	if otherPreview.PreviewDigest == preview.PreviewDigest {
		t.Fatal("Final Files Export preview digest did not bind the destination")
	}
	runBeamersFails(
		t, bin,
		"export-final-files", "apply",
		"--data-dir", dataDir,
		"--event-id", "1",
		"--output", otherOutput,
		"--preview-digest", preview.PreviewDigest,
		"--approve-export",
	)
	if _, statErr := os.Lstat(otherOutput); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("mismatched Final Files Export created output: %v", statErr)
	}
	runBeamersFails(
		t, bin,
		"export-final-files", "apply",
		"--data-dir", dataDir,
		"--event-id", "1",
		"--output", outputDir,
		"--preview-digest", "stale-preview",
		"--approve-export",
	)
	if _, statErr := os.Lstat(outputDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stale Final Files Export created output: %v", statErr)
	}
	runBeamers(
		t, bin,
		"export-final-files", "apply",
		"--data-dir", dataDir,
		"--event-id", "1",
		"--output", outputDir,
		"--preview-digest", preview.PreviewDigest,
		"--approve-export",
	)
	content, err := os.ReadFile(filepath.Join(outputDir, filepath.FromSlash(exported.Path)))
	if err != nil || string(content) != "public release" {
		t.Fatalf("read Final Files Export content = %q, %v", content, err)
	}
	firstManifest, err := os.ReadFile(filepath.Join(outputDir, "manifest.json"))
	if err != nil || !bytes.Contains(firstManifest, []byte(`"original_filename":"public.txt"`)) ||
		bytes.Contains(firstManifest, []byte(`"original_filename":"crew.txt"`)) {
		t.Fatalf("Final Files Export manifest = %s, %v", firstManifest, err)
	}
	var repeated struct {
		PreviewDigest string   `json:"preview_digest"`
		Collisions    []string `json:"collisions"`
	}
	if err = json.Unmarshal([]byte(runBeamersOutput(
		t, bin,
		"export-final-files", "preview",
		"--data-dir", dataDir,
		"--event-id", "1",
		"--output", outputDir,
	)), &repeated); err != nil {
		t.Fatalf("decode repeated Final Files Export preview: %v", err)
	}
	if repeated.PreviewDigest == preview.PreviewDigest || len(repeated.Collisions) == 0 {
		t.Fatalf("repeated Final Files Export preview = %+v", repeated)
	}
	runBeamersFails(
		t, bin,
		"export-final-files", "apply",
		"--data-dir", dataDir,
		"--event-id", "1",
		"--output", outputDir,
		"--preview-digest", preview.PreviewDigest,
		"--approve-export",
	)
}

type releasedEntryAttachments struct {
	administrator     *http.Client
	server            *runningServer
	competitionClient competitionv1connect.CompetitionServiceClient
	competitionID     int64
	entryID           int64
	publicVersion     attachmentVersionResponse
	crewVersion       attachmentVersionResponse
}

func prepareReleasedEntryAttachments(t *testing.T) releasedEntryAttachments {
	t.Helper()
	administrator, server := startAuthenticatedAdministratorWithPublicListener(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	competitionClient := connectClient(competitionv1connect.NewCompetitionServiceClient, administrator, server.address)
	created, err := competitionClient.CreateEntry(t.Context(), connect.NewRequest(
		&competitionv1.CreateEntryRequest{
			EventId: 1, SessionId: competitionID, CommandId: "create-release-entry",
			Name: "Release Project",
		},
	))
	if err != nil {
		t.Fatalf("create Entry for Attachment release: %v", err)
	}
	entryID := created.Msg.GetEntry().GetId()
	publicVersion := decodeAttachmentVersion(t, requestMultipart(
		t.Context(), administrator, server.address, "/crew/events/1/attachments",
		map[string]string{
			"target_type": "Entry",
			"target_id":   strconv.FormatInt(entryID, 10),
			"name":        "public",
			"command_id":  "upload-public-release",
		},
		"public.txt", "text/plain", []byte("public release"),
	))
	crewVersion := decodeAttachmentVersion(t, requestMultipart(
		t.Context(), administrator, server.address, "/crew/events/1/attachments",
		map[string]string{
			"target_type": "Entry",
			"target_id":   strconv.FormatInt(entryID, 10),
			"name":        "crew",
			"command_id":  "upload-crew-release",
			"crew_only":   "true",
		},
		"crew.txt", "text/plain", []byte("crew only"),
	))
	if publicVersion.ReleaseEligibility != "Public" ||
		crewVersion.ReleaseEligibility != "CrewOnly" {
		t.Fatalf(
			"upload release eligibility = %q then %q",
			publicVersion.ReleaseEligibility, crewVersion.ReleaseEligibility,
		)
	}
	assertPublicAttachmentOnListeners(
		t, server, publicVersion.ID,
		http.StatusNotFound, "Attachment Version not found\n",
	)
	for _, version := range []attachmentVersionResponse{publicVersion, crewVersion} {
		_, err = competitionClient.SetEntryAttachmentReadiness(t.Context(), connect.NewRequest(
			&competitionv1.SetEntryAttachmentReadinessRequest{
				EventId: 1, SessionId: competitionID, EntryId: entryID,
				AttachmentVersionId: int64(version.ID),
				CommandId:           fmt.Sprintf("finalize-release-%d", version.ID),
				ExpectedRevision:    int64(version.ReadinessRevision),
				Final:               true,
				Primary:             version.ID == publicVersion.ID,
			},
		))
		if err != nil {
			t.Fatalf("finalize Attachment Version %d: %v", version.ID, err)
		}
	}
	configured := requestJSONMethod(
		t.Context(), http.MethodPatch, administrator, server.address,
		"/crew/events/1/attachment-release",
		map[string]any{
			"policy": "OnLive", "expected_revision": 0,
			"command_id": "configure-live-attachment-release",
		},
	)
	if configured.status != http.StatusOK {
		t.Fatalf("configure Attachment Release Policy = %d: %s", configured.status, configured.body)
	}
	assertReleasedAttachmentsOnListeners(t, server)
	sessionClient := connectClient(sessionv1connect.NewSessionControlServiceClient, administrator, server.address)
	if _, err = sessionClient.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: competitionID, CommandId: "start-release-competition",
		ExpectedLiveStateRevision: proto.Int64(0),
	})); err != nil {
		t.Fatalf("start Competition for Attachment release: %v", err)
	}
	assertReleasedAttachmentsOnListeners(t, server, publicVersion.ID)
	assertPublicAttachmentOnListeners(
		t, server, publicVersion.ID, http.StatusOK, "public release",
	)
	assertPublicAttachmentOnListeners(
		t, server, crewVersion.ID,
		http.StatusNotFound, "Attachment Version not found\n",
	)
	assertPublicAttachmentOnListeners(
		t, server, 999999,
		http.StatusNotFound, "Attachment Version not found\n",
	)
	return releasedEntryAttachments{
		administrator: administrator, server: server,
		competitionClient: competitionClient,
		competitionID:     competitionID, entryID: entryID,
		publicVersion: publicVersion, crewVersion: crewVersion,
	}
}

func setPresentationUploadDeadline(
	t *testing.T,
	client *http.Client,
	server *runningServer,
	presentationID int64,
	deadline time.Time,
) {
	t.Helper()
	changes := planningEditSession(t, client, server.address, presentationID, "set-presentation-upload-deadline",
		url.Values{"upload_deadline": {eventLocalMinute(t, deadline, "Europe/Berlin")}})
	planningPublish(t, client, server.address, 1, "publish-presentation-upload-deadline", changes)
}

type attachmentVersionResponse struct {
	ID                 int    `json:"id"`
	AttachmentID       int    `json:"attachment_id"`
	Version            int    `json:"version"`
	SHA256             string `json:"sha256"`
	UploaderType       string `json:"uploader_type"`
	UploaderID         int    `json:"uploader_id"`
	Primary            bool   `json:"primary"`
	Final              bool   `json:"final"`
	ReadinessRevision  int    `json:"readiness_revision"`
	ReleaseEligibility string `json:"release_eligibility"`
	ReleaseRevision    int    `json:"release_revision"`
}

func decodeAttachmentVersion(t *testing.T, response jsonResponse) attachmentVersionResponse {
	t.Helper()
	var version attachmentVersionResponse
	if err := json.Unmarshal([]byte(response.body), &version); err != nil ||
		response.status != http.StatusCreated || version.ID <= 0 {
		t.Fatalf("decode Attachment Version = %d %+v: %s (%v)", response.status, version, response.body, err)
	}
	return version
}

func assertReleasedAttachmentIDs(t *testing.T, address string, want ...int) {
	t.Helper()
	response := get(t, http.DefaultClient, address, "/public/attachments")
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read released Attachment list: %v", err)
	}
	var versions []struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(body, &versions); err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("released Attachments = %d %q (%v)", response.StatusCode, body, err)
	}
	got := make([]int, 0, len(versions))
	for _, version := range versions {
		got = append(got, version.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("released Attachment IDs = %v, want %v", got, want)
	}
}

func assertPublicAttachmentBytes(
	t *testing.T,
	address string,
	versionID, wantStatus int,
	wantBody string,
) {
	t.Helper()
	response := get(
		t, http.DefaultClient, address,
		fmt.Sprintf("/public/attachments/%d", versionID),
	)
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read public Attachment Version %d: %v", versionID, err)
	}
	if response.StatusCode != wantStatus || string(body) != wantBody {
		t.Fatalf(
			"public Attachment Version %d = %d %q, want %d %q",
			versionID, response.StatusCode, body, wantStatus, wantBody,
		)
	}
}

func assertReleasedAttachmentsOnListeners(
	t *testing.T,
	server *runningServer,
	want ...int,
) {
	t.Helper()
	assertReleasedAttachmentIDs(t, server.address, want...)
	if server.publicAddress != "" {
		assertReleasedAttachmentIDs(t, server.publicAddress, want...)
	}
}

func assertPublicAttachmentOnListeners(
	t *testing.T,
	server *runningServer,
	versionID, wantStatus int,
	wantBody string,
) {
	t.Helper()
	assertPublicAttachmentBytes(t, server.address, versionID, wantStatus, wantBody)
	if server.publicAddress != "" {
		assertPublicAttachmentBytes(
			t, server.publicAddress, versionID, wantStatus, wantBody,
		)
	}
}

func addCompetitionSession(
	t *testing.T,
	client *http.Client,
	server *runningServer,
) (int64, time.Time) {
	t.Helper()
	deadline := time.Date(2099, 8, 21, 11, 30, 0, 0, time.UTC)
	plannedStart := time.Date(2099, 8, 21, 12, 0, 0, 0, time.UTC)
	changes := planningDraft(t, client, server.address, 1, "add-competition-session", planningSession{
		Title: "Demo Competition", Type: "Competition", Visibility: "Public",
		PublicDetails: "Projects presented by attendees",
		Start:         plannedStart, End: plannedStart.Add(time.Hour),
		TimingPolicy: "FixedEnd", MinimumDuration: 30 * time.Minute,
		StartBoundary: "Hard", EndBoundary: "Hard",
		LaneID:             planningFirstStructureID(t, client, server.address, "session_lane_id"),
		LocationID:         planningFirstStructureID(t, client, server.address, "session_location_id"),
		SubmissionDeadline: deadline, EntryDefault: "Included", Timezone: "Europe/Berlin",
	}.values(t))
	planningPublish(t, client, server.address, 1, "publish-competition-session", changes)
	return planningSessionID(t, client, server.address, "Demo Competition"), deadline
}

func setCompetitionSubmissionDeadline(
	t *testing.T,
	client *http.Client,
	server *runningServer,
	competitionID int64,
	deadline time.Time,
) {
	t.Helper()
	changes := planningEditSession(t, client, server.address, competitionID, "close-competition-uploads",
		url.Values{"submission_deadline": {eventLocalMinute(t, deadline, "Europe/Berlin")}})
	planningPublish(t, client, server.address, 1, "publish-closed-competition-uploads", changes)
}

func prepareCommunicatedTimeSchedule(
	t *testing.T,
	client *http.Client,
	server *runningServer,
	plannedStart time.Time,
) int64 {
	t.Helper()
	assertJSONRequest(
		t, client, server.address, "/admin/events",
		map[string]string{
			"name": "Communicated Time", "planned_start_date": plannedStart.Format(time.DateOnly),
			"planned_end_date": plannedStart.AddDate(0, 0, 1).Format(time.DateOnly), "timezone": "UTC",
			"event_locale": "en-GB", "content_language": "en-GB",
			"event_day_boundary": "00:00", "command_id": "create-communicated-time-event",
		},
		http.StatusCreated,
		fmt.Sprintf(
			"{\"id\":1,\"name\":\"Communicated Time\",\"planned_start_date\":%q,\"planned_end_date\":%q,\"timezone\":\"UTC\",\"event_locale\":\"en-GB\",\"content_language\":\"en-GB\",\"event_day_boundary\":\"00:00\",\"revision\":1}\n",
			plannedStart.Format(time.DateOnly), plannedStart.AddDate(0, 0, 1).Format(time.DateOnly),
		),
	)
	assertJSONRequest(
		t, client, server.address, "/admin/events/1/grants",
		map[string]any{"account_id": 1, "role": "Producer", "command_id": "grant-communicated-time-producer"},
		http.StatusCreated, "{\"event_id\":1,\"account_id\":1,\"role\":\"Producer\"}\n",
	)
	publishEventListing(
		t,
		client,
		server,
		"Communicated Time",
		"communicated-time",
		plannedStart.Format(time.DateOnly),
		plannedStart.AddDate(0, 0, 1).Format(time.DateOnly),
		"UTC",
		"00:00",
	)
	fields := planningSession{
		Title: "Communicated Session", Type: "Presentation", Visibility: "Public",
		Start: plannedStart, End: plannedStart.Add(30 * time.Minute),
		TimingPolicy: "FixedEnd", MinimumDuration: 15 * time.Minute,
		StartBoundary: "Hard", EndBoundary: "Hard", Timezone: "UTC",
	}.values(t)
	fields.Set("location_name", "Room")
	fields.Set("lane_name", "Lane")
	planningDraft(t, client, server.address, 1, "edit-communicated-time", fields)
	planningPublishAll(t, client, server.address, 1, "publish-communicated-time")
	activateEvent(t, client, server.address, 1, "activate-communicated-time")
	return planningSessionID(t, client, server.address, "Communicated Session")
}

func prepareActiveSchedule(t *testing.T, client *http.Client, server *runningServer) int64 {
	t.Helper()
	assertJSONRequest(
		t, client, server.address, "/admin/events",
		map[string]string{
			"name": "BeamConf 2099", "planned_start_date": "2099-08-21",
			"planned_end_date": "2099-08-23", "timezone": "Europe/Berlin",
			"event_locale": "en-GB", "content_language": "en-GB",
			"event_day_boundary": "06:00", "command_id": "create-schedule-event",
		},
		http.StatusCreated,
		"{\"id\":1,\"name\":\"BeamConf 2099\",\"planned_start_date\":\"2099-08-21\",\"planned_end_date\":\"2099-08-23\",\"timezone\":\"Europe/Berlin\",\"event_locale\":\"en-GB\",\"content_language\":\"en-GB\",\"event_day_boundary\":\"06:00\",\"revision\":1}\n",
	)
	assertJSONRequest(
		t, client, server.address, "/admin/events/1/grants",
		map[string]any{"account_id": 1, "role": "Producer", "command_id": "grant-schedule-producer"},
		http.StatusCreated, "{\"event_id\":1,\"account_id\":1,\"role\":\"Producer\"}\n",
	)
	publishEventListing(
		t,
		client,
		server,
		"BeamConf 2099",
		"beamconf-2099",
		"2099-08-21",
		"2099-08-23",
		"Europe/Berlin",
		"06:00",
	)

	plannedStart := time.Date(2099, 8, 21, 8, 0, 0, 0, time.UTC)
	keynote := planningSession{
		Title: "Opening Keynote", Speaker: "Original Speaker",
		Type: "Presentation", Visibility: "Public",
		PublicDetails: "Welcome to BeamConf 2099",
		CrewNotes:     "Call Pat on +44 20 7946 0958; /srv/beamers/private/keynote.pdf",
		Start:         plannedStart, End: plannedStart.Add(time.Hour),
		TimingPolicy: "FixedEnd", MinimumDuration: 30 * time.Minute,
		StartBoundary: "Hard", EndBoundary: "Hard", Timezone: "Europe/Berlin",
	}
	// The form creates one Location, Lane and Track per edit, so the
	// structure comes with the keynote and each later Session is one more
	// edit. The Sessions keep the IDs and order of a single edit.
	first := keynote.values(t)
	first.Set("location_name", "Main Hall")
	first.Set("lane_name", "Main Lane")
	first.Set("track_name", "General")
	planningDraft(t, client, server.address, 1, "edit-schedule", first)
	page := getFrontendPage(t, client, server.address, planningPagePath(1))
	laneID := planningStructureID(t, page.body, "session_lane_id", "Main Lane")
	locationID := planningStructureID(t, page.body, "session_location_id", "Main Hall")
	for _, later := range []struct {
		commandID string
		session   planningSession
	}{
		{"edit-schedule-soundcheck", planningSession{
			Title: "Private Soundcheck", Type: "Activity", Visibility: "CrewOnly",
			PublicDetails: "must remain undiscoverable", CrewNotes: "radio channel 4",
			Start: plannedStart.Add(-time.Hour), End: plannedStart,
		}},
		{"edit-schedule-old-announcement", planningSession{
			Title: "Old Announcement", Type: "Presentation", Visibility: "Public",
			PublicDetails: "This historical Session is no longer upcoming",
			Start:         time.Date(2000, 1, 1, 8, 0, 0, 0, time.UTC),
			End:           time.Date(2000, 1, 1, 9, 0, 0, 0, time.UTC),
		}},
		{"edit-schedule-closing", planningSession{
			Title: "Closing Session", Type: "Ceremony", Visibility: "Public",
			PublicDetails: "The unchanged later Session",
			Start:         plannedStart.Add(2 * time.Hour), End: plannedStart.Add(3 * time.Hour),
		}},
	} {
		session := later.session
		session.TimingPolicy, session.MinimumDuration = "FixedEnd", 30*time.Minute
		session.StartBoundary, session.EndBoundary = "Hard", "Soft"
		session.LaneID, session.LocationID, session.Timezone = laneID, locationID, "Europe/Berlin"
		planningDraft(t, client, server.address, 1, later.commandID, session.values(t))
	}
	planningPublishAll(t, client, server.address, 1, "publish-schedule")
	activateEvent(t, client, server.address, 1, "activate-schedule")
	return planningSessionID(t, client, server.address, "Opening Keynote")
}

func addSoftRippleSession(t *testing.T, client *http.Client, server *runningServer) int64 {
	t.Helper()
	plannedStart := time.Date(2099, 8, 21, 9, 0, 0, 0, time.UTC)
	changes := planningDraft(t, client, server.address, 1, "add-soft-ripple-session", planningSession{
		Title: "Soft Ripple Session", Type: "Presentation", Visibility: "Public",
		Start: plannedStart, End: plannedStart.Add(time.Hour),
		TimingPolicy: "FixedDuration", MinimumDuration: 55 * time.Minute,
		StartBoundary: "Soft", EndBoundary: "Soft",
		LaneID: 1, LocationID: 1, Timezone: "Europe/Berlin",
	}.values(t))
	planningPublish(t, client, server.address, 1, "publish-soft-ripple-session", changes)
	return planningSessionID(t, client, server.address, "Soft Ripple Session")
}

func publishEventListing(
	t *testing.T,
	client *http.Client,
	server *runningServer,
	name, slug, startDate, endDate, timezone, dayBoundary string,
) {
	t.Helper()
	result := requestJSONMethod(
		t.Context(),
		http.MethodPut,
		client,
		server.address,
		"/crew/events/1",
		map[string]any{
			"name": name, "public": true, "public_slug": slug,
			"planned_start_date": startDate, "planned_end_date": endDate,
			"timezone": timezone, "event_locale": "en-GB",
			"content_language": "en-GB", "event_day_boundary": dayBoundary,
			"expected_revision": 1, "command_id": "publish-test-event-listing",
		},
	)
	if result.err != nil || result.status != http.StatusOK {
		t.Fatalf("publish test Event listing = %d %q, %v", result.status, result.body, result.err)
	}
}

func addPlacementLane(
	t *testing.T,
	client *http.Client,
	server *runningServer,
) (int64, int64) {
	t.Helper()
	changes := planningDraft(t, client, server.address, 1, "add-placement-lane", url.Values{
		"location_name": {"Side Hall"}, "lane_name": {"Side Lane"},
	})
	planningPublish(t, client, server.address, 1, "publish-placement-lane", changes)
	page := getFrontendPage(t, client, server.address, planningPagePath(1))
	return planningStructureID(t, page.body, "session_location_id", "Side Hall"),
		planningStructureID(t, page.body, "session_lane_id", "Side Lane")
}

func prepareAndActivateSecondEvent(t *testing.T, client *http.Client, server *runningServer) {
	t.Helper()
	assertJSONRequest(
		t, client, server.address, "/admin/events",
		map[string]string{
			"name": "Revision 2100", "planned_start_date": "2100-09-01",
			"planned_end_date": "2100-09-02", "timezone": "Europe/Berlin",
			"event_locale": "en-GB", "content_language": "en-GB",
			"event_day_boundary": "06:00", "command_id": "create-second-display-event",
		},
		http.StatusCreated,
		"{\"id\":2,\"name\":\"Revision 2100\",\"planned_start_date\":\"2100-09-01\",\"planned_end_date\":\"2100-09-02\",\"timezone\":\"Europe/Berlin\",\"event_locale\":\"en-GB\",\"content_language\":\"en-GB\",\"event_day_boundary\":\"06:00\",\"revision\":1}\n",
	)
	assertJSONRequest(
		t, client, server.address, "/admin/events/2/grants",
		map[string]any{"account_id": 1, "role": "Producer", "command_id": "grant-second-display-event"},
		http.StatusCreated, "{\"event_id\":2,\"account_id\":1,\"role\":\"Producer\"}\n",
	)
	start := time.Date(2100, 9, 1, 8, 0, 0, 0, time.UTC)
	fields := planningSession{
		Title: "Annex Opening", Type: "Presentation", Visibility: "Public",
		Start: start, End: start.Add(time.Hour),
		TimingPolicy: "FixedEnd", MinimumDuration: 30 * time.Minute,
		StartBoundary: "Soft", EndBoundary: "Soft", Timezone: "Europe/Berlin",
	}.values(t)
	fields.Set("location_name", "Annex")
	fields.Set("lane_name", "Annex Lane")
	planningDraft(t, client, server.address, 2, "edit-second-display-event", fields)
	planningPublishAll(t, client, server.address, 2, "publish-second-display-event")
	activateEvent(t, client, server.address, 2, "activate-second-display-event")
}
