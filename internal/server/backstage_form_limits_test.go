package server

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/results"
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
	administrator, err := installation.Authentication().Sessions().Authenticate(t.Context(), administratorToken)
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
	administrator, err = installation.Authentication().Sessions().Authenticate(t.Context(), administratorToken)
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
// letters. URL encoding makes that body larger than the earlier Results
// request limit of 128 KiB.
func TestResultsDraftFormFitsCharacterLimits(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

// TestEntryFormsFitCharacterLimits proves that the Entries create-entry and
// update-entry forms accept the Entry name, public details and Crew notes
// at their character limits in four-byte letters.
func TestEntryFormsFitCharacterLimits(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	path := fmt.Sprintf("/backstage/events/%d/competitions/%d/entries", fixture.eventID, fixture.competitionID)
	full := func(name string) (string, string, string) {
		return name + fourByteText(200-utf8.RuneCountInString(name)), fourByteText(10000), fourByteText(10000)
	}
	requireEntry := func(step string, entryID int, name string) competition.Entry {
		t.Helper()
		state, err := fixture.installation.Competition().Get(
			t.Context(), fixture.administrator, fixture.eventID, fixture.competitionID,
		)
		if err != nil {
			t.Fatalf("%s: read the Competition: %v", step, err)
		}
		for _, entry := range state.Entries {
			if (entryID == 0 || entry.ID == entryID) && entry.Name == name {
				if utf8.RuneCountInString(entry.PublicDetails) != 10000 || utf8.RuneCountInString(entry.CrewNotes) != 10000 {
					t.Errorf("%s: Entry text has %d and %d characters, want 10000 and 10000", step,
						utf8.RuneCountInString(entry.PublicDetails), utf8.RuneCountInString(entry.CrewNotes))
				}
				return entry
			}
		}
		t.Fatalf("%s: no Entry with the full name in %d Entries", step, len(state.Entries))
		return competition.Entry{}
	}

	name, details, notes := full("A")
	status, bodyBytes := fixture.postBackstageForm(t, path, url.Values{
		"action": {"create-entry"}, "command_id": {"form-limit-create-entry"},
		"entry_name": {name}, "public_details": {details}, "crew_notes": {notes},
	})
	if status != http.StatusOK {
		t.Fatalf("create-entry form of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
	}
	created := requireEntry("create-entry", 0, name)

	name, details, notes = full("B")
	status, bodyBytes = fixture.postBackstageForm(t, path, url.Values{
		"action": {"update-entry"}, "command_id": {"form-limit-update-entry"},
		"entry_id": {strconv.Itoa(created.ID)}, "expected_revision": {strconv.Itoa(created.Revision)},
		"entry_name": {name}, "public_details": {details}, "crew_notes": {notes},
	})
	if status != http.StatusOK {
		t.Fatalf("update-entry form of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
	}
	requireEntry("update-entry", created.ID, name)
}

// releaseStandaloneResults releases No Public Results for the fixture
// Competition and returns the first standalone publication.
func (fixture backstageFormFixture) releaseStandaloneResults(
	t *testing.T,
) (results.PublicationHistoryRevision, results.PublicResultsPublication) {
	t.Helper()
	service := fixture.installation.Results()
	if _, err := service.Save(t.Context(), fixture.administrator, results.SaveInput{
		EventID: fixture.eventID, SessionID: fixture.competitionID,
		CommandID: "form-limit-save-draft", Disposition: results.NoPublicResults,
		NoPublicReason: "Not public", PublicExplanation: "Released explanation",
		Score: results.ScorePolicy{Type: results.Decimal, Unit: "points"},
	}); err != nil {
		t.Fatalf("save Results Draft: %v", err)
	}
	if _, err := service.ReleaseStandaloneResults(t.Context(), fixture.administrator, results.ReleaseStandaloneResultsInput{
		EventID: fixture.eventID, CompetitionSessionID: fixture.competitionID, CommandID: "form-limit-release",
	}); err != nil {
		t.Fatalf("release standalone Results: %v", err)
	}
	history, err := service.GetCorrectionHistory(
		t.Context(), fixture.administrator, fixture.eventID,
		results.PublicationScopeStandalone, fixture.competitionID,
	)
	if err != nil || len(history.Publications) != 1 {
		t.Fatalf("load standalone publication history: %d publications, error %v", len(history.Publications), err)
	}
	publication := history.Publications[0]
	var model results.PublicResultsPublication
	if err = json.Unmarshal([]byte(publication.JSON), &model); err != nil {
		t.Fatalf("decode standalone publication: %v", err)
	}
	if len(model.Items) != 1 || model.Items[0].NoPublicResults == nil {
		t.Fatalf("standalone publication has %d items, want one No Public Results item", len(model.Items))
	}
	return publication, model
}

// TestResultsCorrectionFormFitsCharacterLimits proves that the Results
// save-results-correction form accepts a corrected explanation, a Crew
// Reason and a public note of 10,000 four-byte letters each.
func TestResultsCorrectionFormFitsCharacterLimits(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	service := fixture.installation.Results()
	publication, model := fixture.releaseStandaloneResults(t)
	model.Items[0].NoPublicResults.Explanation = fourByteText(10000)
	corrected, err := json.Marshal(model)
	if err != nil {
		t.Fatalf("encode the corrected Results: %v", err)
	}
	status, bodyBytes := fixture.postBackstageForm(
		t, fmt.Sprintf("/backstage/events/%d/results", fixture.eventID), url.Values{
			"action":                       {"save-results-correction"},
			"command_id":                   {"form-limit-save-correction"},
			"correction_scope":             {string(results.PublicationScopeStandalone)},
			"correction_scope_session_id":  {strconv.Itoa(fixture.competitionID)},
			"expected_correction_revision": {"0"},
			"base_publication_revision":    {strconv.Itoa(publication.Revision)},
			"corrected_results_json":       {string(corrected)},
			"crew_reason":                  {fourByteText(10000)},
			"public_note":                  {fourByteText(10000)},
		},
	)
	if status != http.StatusOK {
		t.Fatalf("save-results-correction form of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
	}
	correction, err := service.GetCorrection(
		t.Context(), fixture.administrator, fixture.eventID,
		results.PublicationScopeStandalone, fixture.competitionID,
	)
	if err != nil {
		t.Fatalf("load saved Results Correction: %v", err)
	}
	if utf8.RuneCountInString(correction.Proposal.CrewReason) != 10000 ||
		utf8.RuneCountInString(correction.Proposal.PublicNote) != 10000 ||
		len(correction.Proposal.Items) != 1 || correction.Proposal.Items[0].NoPublicResults == nil ||
		utf8.RuneCountInString(correction.Proposal.Items[0].NoPublicResults.Explanation) != 10000 {
		t.Errorf("saved Results Correction has a Crew Reason of %d characters, a public note of %d characters, and %d items, want 10000, 10000, and 1 with a 10000-character explanation",
			utf8.RuneCountInString(correction.Proposal.CrewReason), utf8.RuneCountInString(correction.Proposal.PublicNote),
			len(correction.Proposal.Items))
	}
	fixture.publishSecondFullSizeCorrection(t)
}

// TestResultsCorrectionBodyFitsTheMaximumBudget proves that the Results
// route reads a Results Correction with every fixed text at its limit: a
// Crew Reason and a public note of 10,000 four-byte letters, and two
// public explanations of 10,000 letters. That body is larger than the
// limit of a Results Draft with its allowance, so the route must derive its
// limit from the Correction. The two items do not match the publication, so
// the Correction is refused as a validation error after the form is read.
func TestResultsCorrectionBodyFitsTheMaximumBudget(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	publication, model := fixture.releaseStandaloneResults(t)
	model.Items[0].NoPublicResults.Explanation = fourByteText(10000)
	model.Items = append(model.Items, model.Items[0])
	corrected, err := json.Marshal(model)
	if err != nil {
		t.Fatalf("encode the corrected Results: %v", err)
	}
	values := url.Values{
		"csrf_token":                   {fixture.csrf},
		"action":                       {"save-results-correction"},
		"command_id":                   {"form-limit-save-budget-correction"},
		"correction_scope":             {string(results.PublicationScopeStandalone)},
		"correction_scope_session_id":  {strconv.Itoa(fixture.competitionID)},
		"expected_correction_revision": {"0"},
		"base_publication_revision":    {strconv.Itoa(publication.Revision)},
		"corrected_results_json":       {string(corrected)},
		"crew_reason":                  {fourByteText(10000)},
		"public_note":                  {fourByteText(10000)},
	}
	response := submissionForm(
		t, fixture.client,
		fmt.Sprintf("%s/backstage/events/%d/results", fixture.baseURL, fixture.eventID), values,
	)
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		t.Fatalf("read the Results response: %v", readErr)
	}
	bodyBytes := len(values.Encode())
	if bodyBytes <= maxEncodedCharacterBytes*(10_000+10_000+1_000+100)+resultsBodyAllowanceBytes {
		t.Fatalf("Results Correction form of %d bytes does not exceed the limit of a Results Draft", bodyBytes)
	}
	if strings.Contains(string(body), "invalid form submission") {
		t.Fatalf("Results Correction form of %d bytes: status = %d, body %q, want a form that the route reads",
			bodyBytes, response.StatusCode, body)
	}
}

// publishSecondFullSizeCorrection publishes the saved Results Correction.
// Then it saves a second Correction from the Results page with every text
// field at its limit. The page gives the corrected Results JSON of the
// published Correction, so that JSON must not hold the earlier public note.
func (fixture backstageFormFixture) publishSecondFullSizeCorrection(t *testing.T) {
	t.Helper()
	path := fmt.Sprintf("/backstage/events/%d/results", fixture.eventID)
	target := url.Values{
		"correction_scope":            {string(results.PublicationScopeStandalone)},
		"correction_scope_session_id": {strconv.Itoa(fixture.competitionID)},
	}
	for _, step := range []struct{ action, revision string }{
		{"review-results-correction", "1"},
		{"publish-results-correction", "2"},
	} {
		values := url.Values{
			"action": {step.action}, "command_id": {"form-limit-" + step.action},
			"expected_correction_revision": {step.revision},
		}
		maps.Copy(values, target)
		if status, _ := fixture.postBackstageForm(t, path, values); status != http.StatusOK {
			t.Fatalf("%s: status = %d, want %d", step.action, status, http.StatusOK)
		}
	}
	page := fixture.getBackstagePage(t, path)
	form := func(pattern string) string {
		t.Helper()
		match := regexp.MustCompile(pattern).FindStringSubmatch(page)
		if match == nil {
			t.Fatalf("Results page has no match for %s: %q", pattern, page)
		}
		return html.UnescapeString(match[1])
	}
	var corrected results.PublicResultsPublication
	if err := json.Unmarshal(
		[]byte(form(`(?s)name="corrected_results_json"[^>]*>([^<]*)</textarea>`)), &corrected,
	); err != nil || len(corrected.Items) != 1 || corrected.Items[0].NoPublicResults == nil {
		t.Fatalf("Results page gives no corrected Results item, error %v", err)
	}
	values := url.Values{
		"action":                       {"save-results-correction"},
		"command_id":                   {"form-limit-save-second-correction"},
		"expected_correction_revision": {form(`name="expected_correction_revision" value="(\d+)"`)},
		"base_publication_revision":    {form(`name="base_publication_revision" value="(\d+)"`)},
		"corrected_results_json":       {form(`(?s)name="corrected_results_json"[^>]*>([^<]*)</textarea>`)},
		"crew_reason":                  {fourByteText(10000)},
		"public_note":                  {fourByteText(10000)},
	}
	maps.Copy(values, target)
	status, bodyBytes := fixture.postBackstageForm(t, path, values)
	if status != http.StatusOK {
		t.Fatalf("second save-results-correction form of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
	}
	second, err := fixture.installation.Results().GetCorrection(
		t.Context(), fixture.administrator, fixture.eventID,
		results.PublicationScopeStandalone, fixture.competitionID,
	)
	if err != nil || second.Status != results.CorrectionDraft ||
		len(second.Proposal.Items) != 1 || second.Proposal.Items[0].NoPublicResults == nil ||
		utf8.RuneCountInString(second.Proposal.Items[0].NoPublicResults.Explanation) != 10000 {
		t.Fatalf("second Results Correction = %+v, error %v, want a Draft with the 10000-character explanation", second.Status, err)
	}
}

// TestEntryFormsStoreLFLineBreaks proves that the Entries forms store a
// browser's CRLF line breaks as LF, so each line break counts as one
// character against the limit.
func TestEntryFormsStoreLFLineBreaks(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	path := fmt.Sprintf("/backstage/events/%d/competitions/%d/entries", fixture.eventID, fixture.competitionID)
	// 5,000 lines of one letter are 10,000 characters with LF and 15,000
	// with CRLF.
	sent := strings.Repeat("a\r\n", 5000)
	want := strings.Repeat("a\n", 5000)
	stored := func(step string) competition.Entry {
		t.Helper()
		state, err := fixture.installation.Competition().Get(
			t.Context(), fixture.administrator, fixture.eventID, fixture.competitionID,
		)
		if err != nil || len(state.Entries) != 1 {
			t.Fatalf("%s: read the Competition: %d Entries, error %v", step, len(state.Entries), err)
		}
		entry := state.Entries[0]
		if entry.PublicDetails != want || entry.CrewNotes != want {
			t.Errorf("%s: stored text has %d and %d characters with CR %t, want LF line breaks only", step,
				utf8.RuneCountInString(entry.PublicDetails), utf8.RuneCountInString(entry.CrewNotes),
				strings.Contains(entry.PublicDetails+entry.CrewNotes, "\r"))
		}
		return entry
	}
	status, _ := fixture.postBackstageForm(t, path, url.Values{
		"action": {"create-entry"}, "command_id": {"form-crlf-create-entry"},
		"entry_name": {"Aurora"}, "public_details": {sent}, "crew_notes": {sent},
	})
	if status != http.StatusOK {
		t.Fatalf("create-entry form with CRLF text: status = %d, want %d", status, http.StatusOK)
	}
	created := stored("create-entry")
	status, _ = fixture.postBackstageForm(t, path, url.Values{
		"action": {"update-entry"}, "command_id": {"form-crlf-update-entry"},
		"entry_id": {strconv.Itoa(created.ID)}, "expected_revision": {strconv.Itoa(created.Revision)},
		"entry_name": {"Aurora Borealis"}, "public_details": {sent}, "crew_notes": {sent},
	})
	if status != http.StatusOK {
		t.Fatalf("update-entry form with CRLF text: status = %d, want %d", status, http.StatusOK)
	}
	if updated := stored("update-entry"); updated.Name != "Aurora Borealis" {
		t.Errorf("updated Entry name = %q, want %q", updated.Name, "Aurora Borealis")
	}
}
