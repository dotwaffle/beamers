package server

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/rundown"
)

// fourByteText returns count copies of a letter that UTF-8 encodes in four
// bytes. A browser sends each one as twelve bytes in a URL-encoded form.
func fourByteText(count int) string {
	return strings.Repeat("\U00020000", count)
}

// backstageFormFixture is one Event with a published Presentation and a
// published Competition, and a browser client for its Administrator.
type backstageFormFixture struct {
	installation   *operations.Installation
	administrator  auth.Account
	client         *http.Client
	baseURL, csrf  string
	eventID        int
	competitionID  int
	presentationID int
}

func openBackstageFormFixture(t *testing.T) backstageFormFixture {
	t.Helper()

	application, administratorToken, installation, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	administrator, err := installation.Authentication().Authenticate(t.Context(), administratorToken)
	if err != nil {
		t.Fatalf("authenticate Administrator: %v", err)
	}
	now := time.Now().UTC()
	event, err := installation.Events().Create(t.Context(), administrator, events.CreateInput{
		Name: "Form Limit Event", PlannedStartDate: now.Format(time.DateOnly),
		PlannedEndDate: now.AddDate(0, 0, 1).Format(time.DateOnly),
		Timezone:       "UTC", EventLocale: "en-US", ContentLanguage: "en",
		EventDayBoundary: "06:00", EntryDefaultDisposition: "Pending",
		CommandID: "form-limit-create-event",
	})
	if err != nil {
		t.Fatalf("create form limit Event: %v", err)
	}
	if _, err = installation.Events().GrantEventAccess(
		t.Context(), administrator, event.ID, administrator.ID, "Producer", "form-limit-grant-producer",
	); err != nil {
		t.Fatalf("grant form limit Producer: %v", err)
	}
	administrator, err = installation.Authentication().Authenticate(t.Context(), administratorToken)
	if err != nil {
		t.Fatalf("refresh form limit Producer: %v", err)
	}
	edit := capacityDraft(event.ID, now, capacityEnvelope{Locations: 2, Lanes: 2})
	edit.CommandID = "form-limit-stage-rundown"
	if _, err = installation.RundownCommands().EditDraft(t.Context(), administrator, edit); err != nil {
		t.Fatalf("stage form limit Rundown: %v", err)
	}
	preview, err := installation.RundownQueries().PublishPreview(
		t.Context(), administrator, rundown.PublishPreviewInput{EventID: event.ID},
	)
	if err != nil || len(preview.ValidationFailures) != 0 {
		t.Fatalf("preview form limit Rundown: %d failures, error %v", len(preview.ValidationFailures), err)
	}
	if _, err = installation.RundownCommands().Publish(t.Context(), administrator, rundown.PublishInput{
		EventID: event.ID, CommandID: "form-limit-publish-rundown",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish form limit Rundown: %v", err)
	}
	published, err := installation.RundownQueries().CrewRundown(t.Context(), administrator, event.ID)
	if err != nil {
		t.Fatalf("load form limit Rundown: %v", err)
	}
	fixture := backstageFormFixture{
		installation: installation, administrator: administrator, eventID: event.ID,
	}
	for _, session := range published.Sessions {
		switch session.Type {
		case rundown.SessionCompetition:
			fixture.competitionID = session.ID
		case rundown.SessionPresentation:
			fixture.presentationID = session.ID
		default:
		}
	}
	if fixture.competitionID == 0 || fixture.presentationID == 0 {
		t.Fatal("published form limit Competition or Presentation missing")
	}
	// The route body limits come from the interface policy, which wraps the
	// application as the listener does.
	beamers := httptestServer(t, protectInterfaces(application, interfacePolicy{
		logger: slog.New(slog.DiscardHandler), listenerAddress: loopbackListener(),
	}))
	fixture.baseURL = beamers.URL
	fixture.client = submissionBrowserClient(t, beamers.URL, administratorToken)
	fixture.client.Timeout = 30 * time.Second
	fixture.csrf = submissionCSRF(t, fixture.client, beamers.URL)
	return fixture
}

// postBackstageForm submits values and returns the final status code and
// the length of the request body that the browser would send.
func (fixture backstageFormFixture) postBackstageForm(
	t *testing.T,
	path string,
	values url.Values,
) (status, bodyBytes int) {
	t.Helper()

	values.Set("csrf_token", fixture.csrf)
	response := submissionForm(t, fixture.client, fixture.baseURL+path, values)
	_ = response.Body.Close()
	return response.StatusCode, len(values.Encode())
}

// TestResultsDraftFormFitsCharacterLimits proves that the Backstage Results
// Draft form accepts every text field at its character limit in four-byte
// letters. URL encoding makes that body larger than the Results RPC limit.
func TestResultsDraftFormFitsCharacterLimits(t *testing.T) {
	fixture := openBackstageFormFixture(t)
	status, bodyBytes := fixture.postBackstageForm(
		t, fmt.Sprintf("/backstage/events/%d/results", fixture.eventID), url.Values{
			"action":                 {"save-results-draft"},
			"command_id":             {"form-limit-save-results-draft"},
			"competition_session_id": {strconv.Itoa(fixture.competitionID)},
			"expected_revision":      {"0"},
			"disposition":            {"NoPublicResults"},
			"no_public_reason":       {fourByteText(10000)},
			"tally_override_reason":  {fourByteText(1000)},
			"public_explanation":     {fourByteText(10000)},
			"score_type":             {"Decimal"},
			"score_unit":             {fourByteText(100)},
			"score_precision":        {"0"},
		},
	)
	if status != http.StatusOK {
		t.Fatalf("Results Draft form of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
	}
	saved, err := fixture.installation.Results().Get(
		t.Context(), fixture.administrator, fixture.eventID, fixture.competitionID,
	)
	if err != nil {
		t.Fatalf("load saved Results Draft: %v", err)
	}
	if utf8.RuneCountInString(saved.NoPublicReason) != 10000 ||
		utf8.RuneCountInString(saved.TallyOverrideReason) != 1000 ||
		utf8.RuneCountInString(saved.PublicExplanation) != 10000 ||
		utf8.RuneCountInString(saved.Score.Unit) != 100 {
		t.Errorf("saved Results Draft text has %d, %d, %d, and %d characters, want 10000, 1000, 10000, and 100",
			utf8.RuneCountInString(saved.NoPublicReason), utf8.RuneCountInString(saved.TallyOverrideReason),
			utf8.RuneCountInString(saved.PublicExplanation), utf8.RuneCountInString(saved.Score.Unit))
	}
}

// TestCancelSessionFormFitsCharacterLimits proves that the Operations
// cancel-session form accepts its public message and Crew notes at their
// character limits in four-byte letters.
func TestCancelSessionFormFitsCharacterLimits(t *testing.T) {
	fixture := openBackstageFormFixture(t)
	preflight, err := fixture.installation.Activation().Preflight(
		t.Context(), fixture.administrator, fixture.eventID,
	)
	if err != nil || len(preflight.Blockers) != 0 {
		t.Fatalf("preflight form limit Event: %d blockers, error %v", len(preflight.Blockers), err)
	}
	if _, err = fixture.installation.Activation().Activate(
		t.Context(), fixture.administrator, activation.ActivateInput{
			EventID: fixture.eventID, CommandID: "form-limit-activate-event",
			Confirmation: preflight.Confirmation,
		},
	); err != nil {
		t.Fatalf("activate form limit Event: %v", err)
	}
	status, bodyBytes := fixture.postBackstageForm(
		t, fmt.Sprintf("/backstage/events/%d/operations", fixture.eventID), url.Values{
			"action":                       {"cancel-session"},
			"command_id":                   {"form-limit-cancel-session"},
			"session_id":                   {strconv.Itoa(fixture.presentationID)},
			"expected_live_state_revision": {"0"},
			"public_cancellation_message":  {fourByteText(10000)},
			"crew_notes":                   {fourByteText(10000)},
			"confirmed":                    {"true"},
		},
	)
	if status != http.StatusOK {
		t.Fatalf("cancel-session form of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
	}
	published, err := fixture.installation.RundownQueries().CrewRundown(
		t.Context(), fixture.administrator, fixture.eventID,
	)
	if err != nil {
		t.Fatalf("load Rundown after cancellation: %v", err)
	}
	lifecycle := rundown.SessionLifecycle("")
	for _, session := range published.Sessions {
		if session.ID == fixture.presentationID {
			lifecycle = session.Lifecycle
		}
	}
	if lifecycle != rundown.SessionCanceled {
		t.Errorf("Session lifecycle after the cancel-session form = %q, want %q", lifecycle, rundown.SessionCanceled)
	}
}
