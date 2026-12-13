package acceptance_test

import (
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/publictime"
	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// sessionEditorForm returns the fields of the Planning editor form of one
// Draft Session as the page shows them.
func sessionEditorForm(t *testing.T, body string, sessionID int64) url.Values {
	t.Helper()
	return frontendFormFields(frontendForm(t, body,
		`name="action" value="draft"`, `name="session_id" value="`+strconv.FormatInt(sessionID, 10)+`"`))
}

// postViewedDraftForm posts a Draft form as it was viewed, with the
// overrides and the command ID, so a form of an older page is stale.
func postViewedDraftForm(
	t *testing.T, client *http.Client, server *runningServer, viewed url.Values, commandID string, overrides url.Values,
) frontendResponse {
	t.Helper()
	values := maps.Clone(viewed)
	maps.Copy(values, overrides)
	values.Set("command_id", commandID)
	return postFrontendForm(t, withoutRedirects(client), server.address, planningPath, values)
}

// newDraftChanges returns the Draft change IDs of the Planning page that
// are not known yet, and adds them to the known IDs.
func newDraftChanges(t *testing.T, client *http.Client, server *runningServer, known *[]int64) ([]int64, frontendResponse) {
	t.Helper()
	page := getFrontendPage(t, client, server.address, planningPath)
	var added []int64
	for _, id := range planningChangeIDs(page.body) {
		if !slices.Contains(*known, id) {
			added = append(added, id)
			*known = append(*known, id)
		}
	}
	slices.Sort(added)
	return added, page
}

// TestConcurrentDraftEditsConflictOnlyOnChangedFacts posts Session edits
// from the same viewed Planning page. A stale edit of a different fact
// applies, and a stale edit of the same fact is refused. The service test
// TestAStaleDraftEditConflictsOnlyOnTheSameFact holds the conflict detail
// (current revision, overlapping fact and its current value) and the
// Published crew notes, which no page shows.
func TestConcurrentDraftEditsConflictOnlyOnChangedFacts(t *testing.T) {
	producer, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, producer, server)
	base := getFrontendPage(t, producer, server.address, planningPath)
	baseRevision := planningDraftRevision(t, base.body)
	viewed := sessionEditorForm(t, base.body, sessionID)
	known := planningChangeIDs(base.body)

	if answer := postViewedDraftForm(t, producer, server, viewed, "concurrent-title",
		url.Values{"session_title": {"Opening Keynote Updated"}}); answer.status != http.StatusSeeOther {
		t.Fatalf("edit Session title = %d %q", answer.status, frontendAlerts(answer.body))
	}
	titleChanges, page := newDraftChanges(t, producer, server, &known)
	titleRevision := planningDraftRevision(t, page.body)
	if len(titleChanges) != 1 || titleRevision != baseRevision+1 {
		t.Fatalf("title edit changes %v at revision %d, want one at %d", titleChanges, titleRevision, baseRevision+1)
	}
	if answer := postViewedDraftForm(t, producer, server, viewed, "concurrent-notes",
		url.Values{"crew_notes": {"updated cue notes"}}); answer.status != http.StatusSeeOther {
		t.Fatalf("independent stale Session edit = %d %q", answer.status, frontendAlerts(answer.body))
	}
	notesChanges, page := newDraftChanges(t, producer, server, &known)
	if notesRevision := planningDraftRevision(t, page.body); len(notesChanges) != 1 || notesRevision != titleRevision+1 {
		t.Errorf("independent Draft edit changes %v at revision %d, want one at %d", notesChanges, notesRevision, titleRevision+1)
	}

	conflict := postViewedDraftForm(t, producer, server, viewed, "conflicting-title",
		url.Values{"session_title": {"Last write must not win"}})
	if conflict.status != http.StatusConflict || !strings.Contains(strings.Join(frontendAlerts(conflict.body), " "), "Draft changed.") {
		t.Errorf("overlapping stale edit = %d %q, want 409 Draft changed", conflict.status, frontendAlerts(conflict.body))
	}
	if added, _ := newDraftChanges(t, producer, server, &known); len(added) != 0 {
		t.Errorf("refused stale edit added changes %v", added)
	}

	planningPublish(t, producer, server.address, 1, "publish-selected-title", titleChanges)
	page = getFrontendPage(t, producer, server.address, planningPath)
	if title := planningPublishedSessions(t, page.body)[sessionID]; title != "Opening Keynote Updated" {
		t.Errorf("partially Published Session title = %q, want the selected title", title)
	}
	if entry := historyEntry(t, page.body, notesChanges[0]); !strings.Contains(entry, `data-status="Effective"`) {
		t.Errorf("unselected notes change after Publish = %q, want Effective in the Draft", entry)
	}
	staleAfterPublish := postViewedDraftForm(t, producer, server, viewed, "stale-title-after-publish",
		url.Values{"session_title": {"Stale after Publish"}})
	if staleAfterPublish.status != http.StatusConflict ||
		!strings.Contains(strings.Join(frontendAlerts(staleAfterPublish.body), " "), "Draft changed.") {
		t.Errorf("stale title after Publish = %d %q, want 409 Draft changed", staleAfterPublish.status, frontendAlerts(staleAfterPublish.body))
	}
	if section := planningPreview(t, producer, server.address, 1, notesChanges); len(frontendAlerts(section)) != 0 ||
		!strings.Contains(section, `name="action" value="publish"`) {
		t.Errorf("unselected notes Preview = %q, want a confirmation", frontendAlerts(section))
	}

	discard := frontendFormFields(discardForm(t, page.body))
	discard.Set("command_id", "discard-unselected-notes")
	discard.Set("change_id", strconv.FormatInt(notesChanges[0], 10))
	discard.Set("confirmed", "true")
	postFrontendCommand(t, producer, server.address, planningPath, "discard unselected notes", discard)
	page = getFrontendPage(t, producer, server.address, planningPath)
	if entry := historyEntry(t, page.body, notesChanges[0]); !strings.Contains(entry, `data-status="Discarded"`) {
		t.Errorf("discarded notes change = %q", entry)
	}
	if section := planningPreview(t, producer, server.address, 1, notesChanges); len(frontendAlerts(section)) == 0 ||
		strings.Contains(section, `name="action" value="publish"`) {
		t.Errorf("discarded notes Preview has no validation failure: %q", section)
	}

	revert := revertForm(t, page.body, titleChanges[0])
	revert.Set("command_id", "revert-published-title")
	postFrontendCommand(t, producer, server.address, planningPath, "revert Published title", revert)
	revertChanges, page := newDraftChanges(t, producer, server, &known)
	if len(revertChanges) != 1 {
		t.Fatalf("Revert changes = %v, want one", revertChanges)
	}
	if entry := historyEntry(t, page.body, revertChanges[0]); !strings.Contains(entry, `data-status="Effective"`) ||
		!strings.Contains(entry, "title &#34;Opening Keynote Updated&#34; → &#34;Opening Keynote&#34;") {
		t.Errorf("Revert change = %q, want the Published title restored in the Draft", entry)
	}
	planningPublish(t, producer, server.address, 1, "publish-reverted-title", revertChanges)
	page = getFrontendPage(t, producer, server.address, planningPath)
	if title := planningPublishedSessions(t, page.body)[sessionID]; title != "Opening Keynote" {
		t.Errorf("Reverted Published title = %q", title)
	}
	server.stop(t)
}

// TestConcurrentSessionMembershipEditsUsePerMemberFacts removes Lane
// memberships from the same viewed Planning page. Each membership is its
// own fact, and a Revert of a removal brings the Draft Lane creation into
// the Publish closure. TestStaleMembershipEditsConflictPerLane holds the
// conflict detail.
func TestConcurrentSessionMembershipEditsUsePerMemberFacts(t *testing.T) {
	producer, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, producer, server)
	// The form creates one Location and one Lane per edit.
	two := planningDraft(t, producer, server.address, 1, "create-membership-two", url.Values{
		"location_name": {"Membership Hall Two"}, "lane_name": {"Membership Two"},
	})
	planningDraft(t, producer, server.address, 1, "create-membership-three", url.Values{
		"location_name": {"Membership Hall Three"}, "lane_name": {"Membership Three"},
	})
	page := getFrontendPage(t, producer, server.address, planningPath)
	var laneCreationID int64
	for _, id := range two {
		if strings.Contains(historyEntry(t, page.body, id), "New Lane #") {
			laneCreationID = id
		}
	}
	laneTwo := strconv.FormatInt(planningStructureID(t, page.body, "session_lane_id", "Membership Two"), 10)
	laneThree := strconv.FormatInt(planningStructureID(t, page.body, "session_lane_id", "Membership Three"), 10)
	lanes := sessionEditorForm(t, page.body, sessionID)["session_lane_ids"]
	if laneCreationID == 0 || len(lanes) != 1 {
		t.Fatalf("Lane creation %d, Session Lanes %v", laneCreationID, lanes)
	}
	planningEditSession(t, producer, server.address, sessionID, "add-membership-lanes",
		url.Values{"session_lane_ids": {lanes[0], laneTwo, laneThree}})

	base := getFrontendPage(t, producer, server.address, planningPath)
	baseRevision := planningDraftRevision(t, base.body)
	viewed := sessionEditorForm(t, base.body, sessionID)
	known := planningChangeIDs(base.body)
	if answer := postViewedDraftForm(t, producer, server, viewed, "remove-membership-two",
		url.Values{"session_lane_ids": {lanes[0], laneThree}}); answer.status != http.StatusSeeOther {
		t.Fatalf("remove first independent membership = %d %q", answer.status, frontendAlerts(answer.body))
	}
	first, _ := newDraftChanges(t, producer, server, &known)
	if answer := postViewedDraftForm(t, producer, server, viewed, "remove-membership-three",
		url.Values{"session_lane_ids": {lanes[0], laneTwo}}); answer.status != http.StatusSeeOther {
		t.Fatalf("independent stale membership edit = %d %q", answer.status, frontendAlerts(answer.body))
	}
	second, page := newDraftChanges(t, producer, server, &known)
	if revision := planningDraftRevision(t, page.body); len(first) != 1 || len(second) != 1 || revision != baseRevision+2 {
		t.Fatalf("membership removals %v then %v at revision %d, want one each at %d", first, second, revision, baseRevision+2)
	}
	repeat := postViewedDraftForm(t, producer, server, viewed, "repeat-membership-two",
		url.Values{"session_lane_ids": {lanes[0], laneThree}})
	if repeat.status != http.StatusConflict || !strings.Contains(strings.Join(frontendAlerts(repeat.body), " "), "Draft changed.") {
		t.Errorf("same-membership stale edit = %d %q, want 409 Draft changed", repeat.status, frontendAlerts(repeat.body))
	}
	revert := revertForm(t, page.body, first[0])
	revert.Set("command_id", "revert-membership-two-removal")
	postFrontendCommand(t, producer, server.address, planningPath, "Revert membership removal", revert)
	reverted, _ := newDraftChanges(t, producer, server, &known)
	if len(reverted) != 1 {
		t.Fatalf("membership Revert changes = %v, want one", reverted)
	}
	section := planningPreview(t, producer, server.address, 1, reverted)
	confirmation := frontendFormFields(frontendForm(t, section, `name="action" value="publish"`))
	if !slices.Contains(confirmation["change_id"], strconv.FormatInt(laneCreationID, 10)) ||
		!strings.Contains(section, "Automatically included dependency") {
		t.Errorf("membership Revert Publish closure = %v, want Lane creation %d", confirmation["change_id"], laneCreationID)
	}
	server.stop(t)
}

func TestOperatorStartsPublishedSessionDurably(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	operator := provisionOperator(t, administrator, server)

	startSessionThroughOperations(t, operator, server.address, sessionID, "start-keynote")
	page := getFrontendPage(t, operator, server.address, sessionOperationsPath)
	if article := frontendSessionArticle(t, page.body, sessionID); !strings.Contains(article, `data-tone="live">Live</span>`) ||
		sessionLiveRevision(t, operator, server.address, sessionID) != 1 {
		t.Errorf("started Session row = %q", article)
	}
	history := sessionRunHistory(t, operator, server.address, sessionID)
	actualStart, started := runHistoryTime(t, history, "Actual Start")
	_, ended := runHistoryTime(t, history, "Actual End")
	if runs := runHistoryIDs(t, history); len(runs) != 1 || runs[0] <= 0 || !started || ended {
		t.Errorf("started Session Run history = %q", history)
	}
	// Actual Start comes from the wall clock, so the Event timezone offset
	// depends on the date of the test run.
	eventLocation, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatalf("load Event timezone: %v", err)
	}
	wantActualStart := actualStart.In(eventLocation).Format(time.RFC3339)
	public := get(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule")
	publicBody, readErr := io.ReadAll(public.Body)
	closeErr := public.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read Live public Schedule: %v", err)
	}
	if public.StatusCode != http.StatusOK ||
		!strings.Contains(string(publicBody), `data-lifecycle="Live">Live</span>`) ||
		!strings.Contains(string(publicBody), wantActualStart) {
		t.Errorf("Live public Schedule = %d %q", public.StatusCode, publicBody)
	}

	dataDir := server.dataDir
	bin := server.bin
	server.stop(t)
	restarted := startBeamers(t, bin, dataDir)
	deepLink := get(t, authenticatedClient(t), restarted.address, fmt.Sprintf("/events/beamconf-2099/schedule/sessions/%d", sessionID))
	deepLinkBody, readErr := io.ReadAll(deepLink.Body)
	closeErr = deepLink.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read restarted Live public Session: %v", err)
	}
	if deepLink.StatusCode != http.StatusOK || !strings.Contains(string(deepLinkBody), "Status: Live") ||
		!strings.Contains(string(deepLinkBody), wantActualStart) {
		t.Errorf("restarted Live public Session = %d %q", deepLink.StatusCode, deepLinkBody)
	}
	restarted.stop(t)
}

func TestOperatorCancelsScheduledSessionWithPublicMessage(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	crewNotes := strings.Repeat("n", 1001)
	refuse := func(commandID, message, field string, confirmed bool) {
		t.Helper()
		values := sessionOperationForm(t, operator, server.address, sessionID, operationAction("cancel-session"))
		values.Set("command_id", commandID)
		values.Set("public_cancellation_message", message)
		values.Set("crew_notes", crewNotes)
		if confirmed {
			values.Set("confirmed", "true")
		}
		// A refused command replays its refusal, so the second post
		// records nothing more.
		for range 2 {
			refused := postSessionOperation(t, operator, server.address, sessionOperationsPath, values)
			if refused.status != http.StatusUnprocessableEntity {
				t.Fatalf("Cancel Session %s = %d %q", commandID, refused.status, frontendAlerts(refused.body))
			}
			assertAccessibleFormErrors(t, refused, map[string]string{
				"cancel-session-" + strconv.FormatInt(sessionID, 10) + "-" + field: "",
			})
		}
	}
	refuse("reject-unconfirmed-cancel", "Speaker travel was disrupted.", "confirmed", false)
	refuse("reject-cancellation-text", strings.Repeat("x", 10001), "public-cancellation-message", true)
	if audits := sessionAudits(t, administrator, server.address, "CancelSession", sessionID); !maps.Equal(audits, map[string]int{
		"Rejected:cancel_confirmation_required": 1,
		"Rejected:cancellation_text_invalid":    1,
	}) {
		t.Fatalf("Cancel Session refusal Audit Entries = %v", audits)
	}
	canceled := cancelSessionThroughOperations(t, operator, server.address, sessionID, "cancel-keynote",
		"Speaker travel was disrupted.", crewNotes)
	if canceled.Get("expected_live_state_revision") != "0" {
		t.Fatalf("Cancel form of a Scheduled Session posts revision %q, want 0", canceled.Get("expected_live_state_revision"))
	}
	page := getFrontendPage(t, operator, server.address, sessionOperationsPath)
	if article := frontendSessionArticle(t, page.body, sessionID); !strings.Contains(article, `">Canceled</span>`) ||
		sessionLiveRevision(t, operator, server.address, sessionID) != 1 {
		t.Fatalf("canceled Session row = %q", article)
	}
	// An exact retry replays the Cancellation: it answers like the first
	// post and records nothing more.
	postFrontendCommand(t, operator, server.address, sessionOperationsPath, "exact Cancel Session retry", canceled)
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != 1 {
		t.Fatalf("exact Cancel Session retry moved the Session to revision %d", revision)
	}
	if audits := sessionAudits(t, administrator, server.address, "CancelSession", sessionID); audits["Succeeded"] != 1 {
		t.Fatalf("Cancel Session Audit Entries after an exact retry = %v, want one success", audits)
	}
	public := get(
		t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule",
	)
	body, readErr := io.ReadAll(public.Body)
	closeErr := public.Body.Close()
	if joinedErr := errors.Join(readErr, closeErr); joinedErr != nil {
		t.Fatalf("read canceled public Session: %v", joinedErr)
	}
	if public.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), `data-lifecycle="Canceled">Canceled</span>`) ||
		!strings.Contains(string(body), "Speaker travel was disrupted.") ||
		strings.Contains(string(body), crewNotes) {
		t.Fatalf("canceled public Session = %d %q", public.StatusCode, body)
	}
	// A Scheduled Session has no Run, so its Cancellation links to none.
	// The panel does not show the link; the Session service test of a
	// Scheduled Cancellation holds it.
	history := sessionRunHistory(t, operator, server.address, sessionID)
	if strings.Count(history, "data-cancellation-id=") != 1 || len(runHistoryIDs(t, history)) != 0 ||
		!strings.Contains(history, "<dd>Speaker travel was disrupted.</dd>") ||
		!strings.Contains(history, "<dd>"+crewNotes+"</dd>") {
		t.Fatalf("cancellation history = %q", history)
	}
	server.stop(t)
}

func TestProducerReinstatesCanceledLiveSessionFromPlacementPreview(t *testing.T) {
	producer, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, producer, server)
	locationID, laneID := addPlacementLane(t, producer, server)
	operator := provisionOperator(t, producer, server)
	startSessionThroughOperations(t, operator, server.address, sessionID, "start-before-cancel")
	cancelSessionThroughOperations(t, operator, server.address, sessionID, "cancel-live-keynote", "", "")
	history := sessionRunHistory(t, operator, server.address, sessionID)
	if actualEnd, ended := runHistoryTime(t, history, "Actual End"); !ended || actualEnd.IsZero() {
		t.Fatalf("canceled Live Session has no Actual End: %q", history)
	}
	canceledPublic := get(
		t, authenticatedClient(t), server.address,
		fmt.Sprintf("/events/beamconf-2099/schedule/sessions/%d", sessionID),
	)
	canceledBody, readErr := io.ReadAll(canceledPublic.Body)
	closeErr := canceledPublic.Body.Close()
	if joinedErr := errors.Join(readErr, closeErr); joinedErr != nil {
		t.Fatalf("read canceled Live Session: %v", joinedErr)
	}
	if canceledPublic.StatusCode != http.StatusOK ||
		!strings.Contains(string(canceledBody), "Status: Canceled") ||
		!strings.Contains(string(canceledBody), "Canceled.") {
		t.Fatalf(
			"canceled Live public Session = %d %q",
			canceledPublic.StatusCode, canceledBody,
		)
	}

	proposedStart := time.Date(2099, 8, 21, 9, 30, 0, 0, time.UTC)
	hardPreview := previewReinstateThroughOperations(t, producer, server.address, sessionID, proposedStart, []int64{1}, []int64{1})
	if hardPreview.status != http.StatusOK ||
		!strings.Contains(hardPreview.body, "Hard Boundary movement requires explicit confirmation.") ||
		len(timingEffects(t, hardPreview.body)) < 2 {
		t.Fatalf("Hard placement preview = %d %q", hardPreview.status, frontendAlerts(hardPreview.body))
	}
	missingHard := timingConfirmation(t, hardPreview, "reinstate-session", "reject-hard-reinstatement")
	missingHard.Set("confirmed", "true")
	refused := postSessionOperation(t, producer, server.address, sessionOperationsPath, missingHard)
	if refused.status != http.StatusConflict ||
		!frontendAlertsContain(refused.body, "Confirm Hard Boundary movement.") {
		t.Fatalf("Reinstate without Hard confirmation = %d %q", refused.status, frontendAlerts(refused.body))
	}
	// The page does not show the current and proposed placement or the
	// changes of the preview; the Session service test of Reinstate holds
	// them.
	preview := previewReinstateThroughOperations(t, producer, server.address, sessionID, proposedStart,
		[]int64{laneID}, []int64{locationID})
	request := timingConfirmation(t, preview, "reinstate-session", "reinstate-keynote")
	effects := timingEffects(t, preview.body)
	if request.Get("preview_fingerprint") == "" ||
		strings.Contains(preview.body, "Hard Boundary movement requires explicit confirmation.") ||
		!slices.Equal(request["lane_ids"], []string{strconv.FormatInt(laneID, 10)}) ||
		!slices.Equal(request["location_ids"], []string{strconv.FormatInt(locationID, 10)}) ||
		len(effects) != 1 || effects[0].sessionID != sessionID {
		t.Fatalf("Reinstate Session preview = %v, effects %v", request, effects)
	}
	unconfirmed := postSessionOperation(t, producer, server.address, sessionOperationsPath, request)
	if unconfirmed.status != http.StatusConflict ||
		!frontendAlertsContain(unconfirmed.body, "Confirm Reinstate.") {
		t.Fatalf("unconfirmed Reinstate Session = %d %q", unconfirmed.status, frontendAlerts(unconfirmed.body))
	}
	request.Set("confirmed", "true")
	request.Set("command_id", "reinstate-keynote-confirmed")
	databasePath := filepath.Join(server.dataDir, "beamers.db")
	if fixtureErr := storetest.FailSessionForecastUpdate(
		t.Context(), databasePath, sessionID,
	); fixtureErr != nil {
		t.Fatalf("install Reinstate Session rollback fixture: %v", fixtureErr)
	}
	rollback := postSessionOperation(t, producer, server.address, sessionOperationsPath, request)
	assertFrontendRecovery(t, rollback, http.StatusInternalServerError, "Something went wrong")
	if fixtureErr := storetest.AllowSessionForecastUpdates(
		t.Context(), databasePath,
	); fixtureErr != nil {
		t.Fatalf("remove Reinstate Session rollback fixture: %v", fixtureErr)
	}
	afterRollback := previewReinstateThroughOperations(t, producer, server.address, sessionID, proposedStart,
		[]int64{laneID}, []int64{locationID})
	if fingerprint := timingConfirmation(t, afterRollback, "reinstate-session", "").Get("preview_fingerprint"); fingerprint !=
		request.Get("preview_fingerprint") {
		t.Fatalf("Reinstate Session rollback changed placement: fingerprint %q, want %q",
			fingerprint, request.Get("preview_fingerprint"))
	}
	postFrontendCommand(t, producer, server.address, sessionOperationsPath, "Reinstate Session", request)
	// The page does not show the previous Forecast Start; the Session
	// service test of Reinstate holds it.
	page := getFrontendPage(t, producer, server.address, sessionOperationsPath)
	if article := frontendSessionArticle(t, page.body, sessionID); !strings.Contains(article, `">Scheduled</span>`) ||
		sessionLiveRevision(t, producer, server.address, sessionID) != 3 {
		t.Fatalf("reinstated Session row = %q", article)
	}
	postFrontendCommand(t, producer, server.address, sessionOperationsPath, "exact Reinstate Session retry", request)
	if revision := sessionLiveRevision(t, producer, server.address, sessionID); revision != 3 {
		t.Fatalf("exact Reinstate Session retry moved the Session to revision %d", revision)
	}
	// The panel does not link the Cancellation to the Run; the Session
	// service test of Run history holds the link.
	history = sessionRunHistory(t, producer, server.address, sessionID)
	if _, ended := runHistoryTime(t, history, "Actual End"); len(runHistoryIDs(t, history)) != 1 || !ended ||
		!strings.Contains(history, "<dd>Canceled</dd>") ||
		strings.Count(history, "data-cancellation-id=") != 1 {
		t.Fatalf("reinstated Session history = %q", history)
	}
	public := get(
		t, authenticatedClient(t), server.address,
		fmt.Sprintf("/events/beamconf-2099/schedule/sessions/%d", sessionID),
	)
	body, readErr := io.ReadAll(public.Body)
	closeErr = public.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read reinstated public Session: %v", err)
	}
	if public.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), "Status: Scheduled") ||
		!strings.Contains(string(body), "Forecast Start:") ||
		!strings.Contains(string(body), "Location: Side Hall") ||
		!strings.Contains(string(body), "Lane: Side Lane") ||
		strings.Contains(string(body), "Actual Start:") ||
		strings.Contains(string(body), "Actual End:") ||
		!strings.Contains(
			string(body),
			proposedStart.
				In(time.FixedZone("CEST", 2*60*60)).
				Format(publictime.DateTimeLayout),
		) {
		t.Fatalf("reinstated public Session = %d %q", public.StatusCode, body)
	}
	// The Operator is scoped to the old Lane. The page offers it no Start
	// form for the Session, so the test posts the Producer's form with the
	// Operator's CSRF token. The Session service refuses it and records the
	// refusal.
	operatorPage := getFrontendPage(t, operator, server.address, sessionOperationsPath)
	oldLaneScope := sessionOperationForm(t, producer, server.address, sessionID, operationAction("start-session"))
	oldLaneScope.Set("csrf_token", requireFrontendCSRF(t, operatorPage))
	oldLaneScope.Set("command_id", "reject-old-lane-scope")
	if refused := postSessionOperation(t, operator, server.address, sessionOperationsPath, oldLaneScope); refused.status != http.StatusForbidden {
		t.Fatalf("old Lane scope after reinstatement = %d %q", refused.status, refused.body)
	}
	if audits := sessionAudits(t, producer, server.address, "StartSession", sessionID); audits["Rejected:session_scope_required"] != 1 {
		t.Fatalf("old Lane scope Start Audit Entries = %v, want one session_scope_required refusal", audits)
	}
	server.stop(t)
}

func TestOperatorPreviewsAndAdjustsLiveSessionTarget(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	rippleSessionID := addSoftRippleSession(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	startSessionThroughOperations(t, operator, server.address, sessionID, "start-before-target-adjustment")
	customPreview := previewAdjustTargetThroughOperations(t, operator, server.address, sessionID, "-2m", false)
	current, proposed := targetPreviewTimes(t, customPreview)
	if customPreview.status != http.StatusOK || !strings.Contains(customPreview.body, "Custom adjustment -2m0s.") ||
		!proposed.Equal(current.Add(-2*time.Minute)) {
		t.Fatalf("custom Adjust Target preview = %d, current %v, proposed %v", customPreview.status, current, proposed)
	}
	// The page offers no button for an unconfigured preset, so the test
	// posts the form of a configured one with another duration.
	unknownPreset := sessionOperationForm(t, operator, server.address, sessionID,
		operationAction("preview-adjust-target"), `name="adjustment" value="5m0s"`, `name="preset" value="true"`)
	unknownPreset.Set("adjustment", "7m0s")
	unknown := postSessionOperation(t, operator, server.address, sessionOperationsPath, unknownPreset)
	if unknown.status != http.StatusUnprocessableEntity ||
		!frontendAlertsContain(unknown.body, "Check the Session operation details and try again.") {
		t.Fatalf("unknown Adjust Target preset = %d %q", unknown.status, frontendAlerts(unknown.body))
	}
	preview := previewAdjustTargetThroughOperations(t, operator, server.address, sessionID, "5m0s", true)
	current, proposed = targetPreviewTimes(t, preview)
	effects := timingEffects(t, preview.body)
	first := timingConfirmation(t, preview, "adjust-target", "reject-unconfirmed-target")
	// The page shows the configured presets as buttons, not as part of
	// the preview.
	if !strings.Contains(preview.body, "Configured preset +5m0s.") ||
		first.Get("preview_fingerprint") == "" || first.Get("preset") != "true" ||
		!proposed.Equal(current.Add(5*time.Minute)) ||
		strings.Count(preview.body, "Preview preset ") != 3 ||
		!strings.Contains(preview.body, "Hard Boundary movement requires explicit confirmation.") ||
		len(effects) != 1 || effects[0].sessionID != rippleSessionID ||
		effects[0].times[2] != "2099-08-21T09:05:00Z" || effects[0].times[3] != "2099-08-21T10:00:00Z" {
		t.Fatalf("Adjust Target preview = %v, effects %v, current %v, proposed %v", first, effects, current, proposed)
	}
	confirmation := func(commandID, revision string) url.Values {
		values := maps.Clone(first)
		values.Set("command_id", commandID)
		values.Set("expected_live_state_revision", revision)
		values.Set("confirmed", "true")
		values.Set("hard_boundary_confirmed", "true")
		return values
	}
	refuse := func(label string, values url.Values, field, message string) {
		t.Helper()
		refused := postSessionOperation(t, operator, server.address, sessionOperationsPath, values)
		if refused.status != http.StatusConflict {
			t.Fatalf("%s = %d %q", label, refused.status, frontendAlerts(refused.body))
		}
		assertAccessibleFormErrors(t, refused, map[string]string{
			"adjust-target-" + strconv.FormatInt(sessionID, 10) + "-" + field: message,
		})
	}
	refuse("unconfirmed Adjust Target", first, "confirmed", "Confirm Adjust Target.")
	missingHardConfirmation := confirmation("reject-unconfirmed-hard-boundary", first.Get("expected_live_state_revision"))
	missingHardConfirmation.Del("hard_boundary_confirmed")
	refuse("unconfirmed Hard Boundary", missingHardConfirmation, "hard-boundary-confirmed", "Confirm Hard Boundary movement.")
	correctLiveDetailsThroughOperations(t, operator, server.address, sessionID, "correct-before-stale-target",
		url.Values{"title": {"Target-adjusted Keynote"}})
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != 2 {
		t.Fatalf("Live correction before stale Adjust Target moved the Session to revision %d, want 2", revision)
	}
	// The page names a stale preview and a stale revision alike.
	const changed = "The timing preview changed; review and confirm Adjust Target again."
	refuse("stale Adjust Target preview", confirmation("reject-stale-target-preview", first.Get("expected_live_state_revision")),
		"confirmed", changed)
	freshPreview := previewAdjustTargetThroughOperations(t, operator, server.address, sessionID, "5m0s", true)
	_, freshProposed := targetPreviewTimes(t, freshPreview)
	fresh := timingConfirmation(t, freshPreview, "adjust-target", "")
	if fresh.Get("expected_live_state_revision") != "2" || fresh.Get("preview_fingerprint") == first.Get("preview_fingerprint") {
		t.Fatalf("refreshed Adjust Target preview = %v", fresh)
	}
	first = fresh
	refuse("Adjust Target revision conflict", confirmation("reject-target-revision-conflict", "1"), "confirmed", changed)
	databasePath := filepath.Join(server.dataDir, "beamers.db")
	if fixtureErr := storetest.FailSessionRunUpdates(t.Context(), databasePath); fixtureErr != nil {
		t.Fatalf("install Adjust Target rollback fixture: %v", fixtureErr)
	}
	rollback := postSessionOperation(t, operator, server.address, sessionOperationsPath, confirmation("force-target-rollback", "2"))
	assertFrontendRecovery(t, rollback, http.StatusInternalServerError, "Something went wrong")
	if fixtureErr := storetest.AllowSessionRunUpdates(t.Context(), databasePath); fixtureErr != nil {
		t.Fatalf("remove Adjust Target rollback fixture: %v", fixtureErr)
	}
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != 2 {
		t.Fatalf("forced Adjust Target rollback moved the Session to revision %d, want 2", revision)
	}
	request := confirmation("adjust-keynote-target", "2")
	postFrontendCommand(t, operator, server.address, sessionOperationsPath, "Adjust Target", request)
	// The page does not show the Forecast End or the changes of the
	// adjustment; the public Schedule shows the Forecast End, the row of
	// the later Session shows its change, and the Session service test of
	// Adjust Target holds both.
	page := getFrontendPage(t, operator, server.address, sessionOperationsPath)
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != 3 ||
		!strings.Contains(frontendSessionArticle(t, page.body, rippleSessionID), `datetime="2099-08-21T09:05:00Z"`) {
		t.Errorf("adjusted target = revision %d, later Session %q", revision, frontendSessionArticle(t, page.body, rippleSessionID))
	}
	postFrontendCommand(t, operator, server.address, sessionOperationsPath, "exact Adjust Target retry", request)
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != 3 {
		t.Fatalf("exact Adjust Target retry moved the Session to revision %d", revision)
	}
	listing := get(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule")
	body, readErr := io.ReadAll(listing.Body)
	closeErr := listing.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read adjusted public Schedule: %v", err)
	}
	if !strings.Contains(string(body), freshProposed.
		In(time.FixedZone("CEST", 2*60*60)).Format(time.RFC3339)) {
		t.Errorf("adjusted public Schedule missing Forecast End: %s", body)
	}
	server.stop(t)
}

func TestOperatorPullsForwardOnlyAfterExplicitEndAndPreview(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	rippleSessionID := addSoftRippleSession(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	startSessionThroughOperations(t, operator, server.address, sessionID, "start-before-pull-forward")
	endSessionThroughOperations(t, operator, server.address, sessionID, "end-before-pull-forward")
	endedRevision := sessionLiveRevision(t, operator, server.address, sessionID)
	actualEnd, ended := runHistoryTime(t, sessionRunHistory(t, operator, server.address, sessionID), "Actual End")
	if !ended {
		t.Fatal("ended Session has no Actual End")
	}
	preview := previewPullForwardThroughOperations(t, operator, server.address, sessionID)
	effects := timingEffects(t, preview.body)
	// The Run history shows the Actual End to the second, so the moved
	// start is compared to the second.
	if preview.status != http.StatusOK || strings.Count(preview.body, "data-pull-forward-session=") != 1 ||
		len(effects) != 1 || effects[0].times[0] != "2099-08-21T09:00:00Z" ||
		firstDateTime(t, pullForwardChange(t, preview.body, rippleSessionID)) != actualEnd.UTC().Format(time.RFC3339) {
		t.Fatalf("Pull Forward preview = %d, effects %v, Actual End %v", preview.status, effects, actualEnd)
	}
	unconfirmed := timingConfirmation(t, preview, "pull-forward", "reject-unconfirmed-pull-forward")
	if unconfirmed.Get("preview_fingerprint") == "" {
		t.Fatalf("Pull Forward confirmation = %v, want a preview fingerprint", unconfirmed)
	}
	if refused := postSessionOperation(t, operator, server.address, sessionOperationsPath, unconfirmed); refused.status != http.StatusConflict ||
		!frontendAlertsContain(refused.body, "Confirm Pull Forward.") {
		t.Fatalf("unconfirmed Pull Forward = %d %q", refused.status, frontendAlerts(refused.body))
	}
	databasePath := filepath.Join(server.dataDir, "beamers.db")
	if fixtureErr := storetest.FailSessionForecastUpdate(
		t.Context(), databasePath, rippleSessionID,
	); fixtureErr != nil {
		t.Fatalf("install Pull Forward rollback fixture: %v", fixtureErr)
	}
	request := maps.Clone(unconfirmed)
	request.Set("command_id", "pull-forward-after-end")
	request.Set("confirmed", "true")
	rollback := postSessionOperation(t, operator, server.address, sessionOperationsPath, request)
	assertFrontendRecovery(t, rollback, http.StatusInternalServerError, "Something went wrong")
	if fixtureErr := storetest.AllowSessionForecastUpdates(
		t.Context(), databasePath,
	); fixtureErr != nil {
		t.Fatalf("remove Pull Forward rollback fixture: %v", fixtureErr)
	}
	afterRollback := timingConfirmation(t, previewPullForwardThroughOperations(t, operator, server.address, sessionID), "pull-forward", "")
	if afterRollback.Get("preview_fingerprint") != request.Get("preview_fingerprint") {
		t.Fatalf("Pull Forward rollback changed timing: fingerprint %q, want %q",
			afterRollback.Get("preview_fingerprint"), request.Get("preview_fingerprint"))
	}
	postFrontendCommand(t, operator, server.address, sessionOperationsPath, "Pull Forward", request)
	// Pull Forward moves the later Session and keeps the live state
	// revision of the Ended Session.
	page := getFrontendPage(t, operator, server.address, sessionOperationsPath)
	if article := frontendSessionArticle(t, page.body, sessionID); !strings.Contains(article, `data-tone="ended">Ended</span>`) ||
		sessionLiveRevision(t, operator, server.address, sessionID) != endedRevision ||
		firstDateTime(t, frontendSessionArticle(t, page.body, rippleSessionID)) != actualEnd.UTC().Format(time.RFC3339) {
		t.Fatalf("Pull Forward result = %q, later Session %q", article, frontendSessionArticle(t, page.body, rippleSessionID))
	}
	postFrontendCommand(t, operator, server.address, sessionOperationsPath, "exact Pull Forward retry", request)
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != endedRevision {
		t.Fatalf("exact Pull Forward retry moved the Session to revision %d, want %d", revision, endedRevision)
	}
	if audits := sessionAudits(t, administrator, server.address, "PullForward", sessionID); audits["Succeeded"] != 1 {
		t.Fatalf("Pull Forward Audit Entries after an exact retry = %v, want one success", audits)
	}
	server.stop(t)
}

func TestOperatorCorrectsLiveDetailsWithoutRewritingRunSnapshot(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	startSessionThroughOperations(t, operator, server.address, sessionID, "start-before-detail-correction")
	pending := editDraftSession(t, administrator, server, "draft-title-before-live-correction", sessionID,
		url.Values{"session_title": {"Pending Draft Title"}})
	request := correctLiveDetailsThroughOperations(t, operator, server.address, sessionID, "correct-live-details", url.Values{
		"title": {"Corrected Keynote"}, "speaker": {"Avery Speaker"}, "public_details": {"Corrected public description"},
	})
	amendments := func() []string {
		t.Helper()
		return regexp.MustCompile(`data-amendment-id="(\d+)"`).FindAllString(sessionRunHistory(t, operator, server.address, sessionID), -1)
	}
	corrected := amendments()
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != 2 || len(corrected) != 1 {
		t.Errorf("corrected Live state = revision %d, amendments %v", revision, corrected)
	}
	// An exact retry replays the correction and adds no Amendment.
	postFrontendCommand(t, operator, server.address, sessionLiveDetailsPath, "exact Live Detail Correction retry", request)
	if retried := amendments(); !slices.Equal(retried, corrected) {
		t.Fatalf("exact Live Detail Correction retry = amendments %v, want %v", retried, corrected)
	}
	// Each refused correction is posted twice. A refusal replays, so each
	// records one Audit Entry.
	refuse := func(commandID string, fields []string, confirmed bool) {
		t.Helper()
		values := sessionOperationForm(t, operator, server.address, sessionID, operationAction("correct-live-details"))
		values.Set("command_id", commandID)
		values.Set("title", "Must Not Apply")
		values["update_fields"] = fields
		if confirmed {
			values.Set("confirmed", "true")
		}
		if values.Get("expected_live_state_revision") != "2" {
			t.Fatalf("Live Detail Correction form posts revision %q, want 2", values.Get("expected_live_state_revision"))
		}
		for range 2 {
			if refused := postSessionOperation(t, operator, server.address, sessionLiveDetailsPath, values); refused.status !=
				http.StatusUnprocessableEntity {
				t.Errorf("Live Detail Correction %s = %d %q", commandID, refused.status, frontendAlerts(refused.body))
			}
		}
	}
	refuse("unconfirmed-live-details", []string{"title"}, false)
	refuse("reject-broad-live-correction", []string{"crew_notes"}, true)
	refuse("reject-empty-live-correction", nil, true)

	public := get(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule")
	publicBody, readErr := io.ReadAll(public.Body)
	closeErr := public.Body.Close()
	if combinedErr := errors.Join(readErr, closeErr); combinedErr != nil {
		t.Fatalf("read corrected public Schedule: %v", combinedErr)
	}
	for _, expected := range []string{"Corrected Keynote", "Avery Speaker", "Corrected public description"} {
		if !strings.Contains(string(publicBody), expected) {
			t.Errorf("corrected public Schedule missing %q: %s", expected, publicBody)
		}
	}

	// The refused corrections leave the Session at revision 2.
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != 2 {
		t.Fatalf("refused Live Detail Corrections moved the Session to revision %d, want 2", revision)
	}
	endSessionThroughOperations(t, operator, server.address, sessionID, "end-after-live-detail-correction")
	if section := planningPreview(t, administrator, server.address, 1, []int64{pending}); len(frontendAlerts(section)) != 1 ||
		!strings.Contains(frontendAlerts(section)[0], "live detail correction") {
		t.Errorf("corrected fact Draft conflict = %q", frontendAlerts(section))
	}
	reviewed := editDraftSession(t, administrator, server, "review-corrected-title", sessionID,
		url.Values{"session_title": {"Reviewed Corrected Keynote"}})
	if section := planningPreview(t, administrator, server.address, 1, []int64{reviewed}); len(frontendAlerts(section)) != 0 {
		t.Fatalf("Preview reviewed correction failures = %q", frontendAlerts(section))
	}
	planningPublish(t, administrator, server.address, 1, "publish-reviewed-correction", []int64{reviewed})
	deepLink := get(t, authenticatedClient(t), server.address, fmt.Sprintf("/events/beamconf-2099/schedule/sessions/%d", sessionID))
	deepLinkBody, readErr := io.ReadAll(deepLink.Body)
	closeErr = deepLink.Body.Close()
	if combinedErr := errors.Join(readErr, closeErr); combinedErr != nil {
		t.Fatalf("read reviewed corrected Session: %v", combinedErr)
	}
	if !strings.Contains(string(deepLinkBody), "Reviewed Corrected Keynote") || strings.Contains(string(deepLinkBody), ">Corrected Keynote<") {
		t.Errorf("reviewed corrected Session = %s", deepLinkBody)
	}

	// The panel shows the title, the speaker and the planned times of the
	// Run snapshot and each Amendment. The Session service test of Run
	// history holds the other snapshot facts and the Amendment ID that the
	// command returns.
	history := sessionRunHistory(t, operator, server.address, sessionID)
	runs := runHistoryIDs(t, history)
	plannedStart, _ := runHistoryTime(t, history, "Planned Start")
	plannedEnd, _ := runHistoryTime(t, history, "Planned End")
	if len(runs) != 1 || !strings.Contains(history, fmt.Sprintf("Run #%d: Opening Keynote</h4>", runs[0])) ||
		!strings.Contains(history, "<dd>Original Speaker</dd>") ||
		!plannedStart.Equal(time.Date(2099, 8, 21, 8, 0, 0, 0, time.UTC)) ||
		!plannedEnd.Equal(time.Date(2099, 8, 21, 9, 0, 0, 0, time.UTC)) ||
		strings.Count(history, "data-amendment-id=") != 1 || !strings.Contains(history, corrected[0]) ||
		!strings.Contains(history, `<dt data-changed-field="title">Title</dt><dd>Corrected Keynote</dd>`) {
		t.Errorf("Session Run immutable history = %q", history)
	}
	audits, _ := readAuditHistory(t, administrator, server.address)
	correctionAudits := 0
	rejectedCorrectionReasons := map[string]int{
		"live_detail_confirmation_required": 1,
		"live_detail_fields_invalid":        2,
	}
	for _, entry := range audits {
		if entry.Action != "CorrectLiveDetails" ||
			entry.TargetType != "Session" ||
			entry.TargetID != strconv.FormatInt(sessionID, 10) {
			continue
		}
		switch entry.Outcome {
		case "Succeeded":
			correctionAudits++
		case "Rejected":
			rejectedCorrectionReasons[entry.Reason]--
		}
	}
	if correctionAudits != 1 {
		t.Errorf("successful Live Detail Correction Audit Entries = %d, want 1", correctionAudits)
	}
	for reason, remaining := range rejectedCorrectionReasons {
		if remaining != 0 {
			t.Errorf("Live Detail Correction rejection %q remaining = %d", reason, remaining)
		}
	}
	server.stop(t)
}

func TestOrdinaryPublishDoesNotAlterLiveSession(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	startSessionThroughOperations(t, operator, server.address, sessionID, "start-before-blocked-publish")
	title := editDraftSession(t, administrator, server, "edit-live-session-title", sessionID,
		url.Values{"session_title": {"Draft Must Not Reach Live"}})
	laneID := strconv.FormatInt(planningFirstStructureID(t, administrator, server.address, "session_lane_id"), 10)
	lane := planningSubmitDraft(t, administrator, server.address, 1, "rename-live-session-lane",
		[]string{`name="action" value="draft"`, `name="lane_id" value="` + laneID + `"`}, url.Values{"lane_name": {"Renamed Live Lane"}})
	for name, changes := range map[string][]int64{"title": {title}, "Lane": lane} {
		section := planningPreview(t, administrator, server.address, 1, changes)
		if alerts := frontendAlerts(section); len(alerts) != 1 || !strings.Contains(alerts[0], "currently Live Session") ||
			strings.Contains(section, `name="action" value="publish"`) {
			t.Errorf("Live Session %s Publish validation = %q", name, alerts)
		}
	}
	public := get(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule")
	publicBody, readErr := io.ReadAll(public.Body)
	closeErr := public.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read Schedule after blocked Live Publish: %v", err)
	}
	if !strings.Contains(string(publicBody), "Opening Keynote") || strings.Contains(string(publicBody), "Draft Must Not Reach Live") {
		t.Errorf("public Schedule after blocked Live Publish = %s", publicBody)
	}
	server.stop(t)
}

// importProposals returns the Import proposals of a Planning page, each as
// its classification and its proposed value or message.
func importProposals(body string) []string {
	var proposals []string
	expression := regexp.MustCompile(`(?s)<li>\s*((?:Addition|Update|Conflict|Unresolved):[^<]*)</li>`)
	for _, match := range expression.FindAllStringSubmatch(body, -1) {
		proposals = append(proposals, strings.Join(strings.Fields(html.UnescapeString(match[1])), " "))
	}
	return proposals
}

// TestProducerDeletesOnlyNeverPublishedDraftSession deletes a Draft-only
// Session through the Planning form. The deletion is one Draft revision, a
// retry of the same form replays it, and a Published Session is refused.
func TestProducerDeletesOnlyNeverPublishedDraftSession(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	publishedSessionID := prepareActiveSchedule(t, administrator, server)
	draftSessionID := addDraftSession(t, administrator, server, "Disposable Draft Session")
	page := getFrontendPage(t, administrator, server.address, planningPath)
	revision := planningDraftRevision(t, page.body)
	form := controlFormValues(t, draftSessionDetails(t, page.body, draftSessionID), "delete-draft-session")
	form.Set("confirmed", "true")
	for attempt := range 2 {
		postFrontendCommand(t, administrator, server.address, planningPath, fmt.Sprintf("Draft Session deletion, attempt %d", attempt), form)
		page = getFrontendPage(t, administrator, server.address, planningPath)
		if got := planningDraftRevision(t, page.body); got != revision+1 || strings.Contains(page.body, "Disposable Draft Session") {
			t.Fatalf("Draft after deletion attempt %d = revision %d, want the Session gone at %d", attempt, got, revision+1)
		}
	}
	published := maps.Clone(form)
	published.Set("session_id", strconv.FormatInt(publishedSessionID, 10))
	published.Set("command_id", "reject-published-session-deletion")
	published.Set("expected_draft_revision", strconv.Itoa(revision+1))
	if answer := postFrontendForm(t, withoutRedirects(administrator), server.address, planningPath, published); answer.status != http.StatusConflict {
		t.Errorf("Published Session deletion = %d %q, want 409", answer.status, frontendAlerts(answer.body))
	}
	server.stop(t)
}

// importSection returns the CSV or iCalendar import section of a Planning
// page, so its alerts are the import's own.
func importSection(t *testing.T, body, kind string) string {
	t.Helper()
	start := strings.Index(body, "<summary>"+kind+" import</summary>")
	if start == -1 {
		t.Fatalf("Planning page has no %s import section", kind)
	}
	section, _, _ := strings.Cut(body[start:], "</details>")
	return section
}

// postImportPreview posts an Import preview form of the Planning page.
func postImportPreview(t *testing.T, client *http.Client, server *runningServer, fields url.Values) frontendResponse {
	t.Helper()
	page := getFrontendPage(t, client, server.address, planningPath)
	values := maps.Clone(fields)
	values.Set("csrf_token", requireFrontendCSRF(t, page))
	return postFrontendForm(t, withoutRedirects(client), server.address, planningPath, values)
}

// confirmImport posts the Import confirmation form of a preview with its
// default selection, then posts it again, which must replay the import.
// It returns the Draft changes of the import.
func confirmImport(t *testing.T, client *http.Client, server *runningServer, preview frontendResponse, action, commandID string) []int64 {
	t.Helper()
	known := planningChangeIDs(getFrontendPage(t, client, server.address, planningPath).body)
	confirmation := frontendFormFields(frontendForm(t, preview.body, `name="action" value="`+action+`"`))
	confirmation.Set("command_id", commandID)
	postFrontendCommand(t, client, server.address, planningPath, "import "+commandID, confirmation)
	imported, page := newDraftChanges(t, client, server, &known)
	revision := planningDraftRevision(t, page.body)
	postFrontendCommand(t, client, server.address, planningPath, "retried import "+commandID, confirmation)
	replayed, page := newDraftChanges(t, client, server, &known)
	if len(replayed) != 0 || planningDraftRevision(t, page.body) != revision {
		t.Errorf("retried import %s added changes %v, want a replay at revision %d", commandID, replayed, revision)
	}
	return imported
}

// TestProducerImportsCSVAsReviewedDraftProposals imports CSV rows into the
// Draft through the Planning forms. The page does not show the ignored
// columns; TestCSVImportPreviewClassifiesAdditionAndIgnoredFields holds
// them.
func TestProducerImportsCSVAsReviewedDraftProposals(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	const mappings = "key=external_key\ntitle=title\nspeaker=speaker\ndetails=public_details\nstart=planned_start\nend=planned_end\nlane=lane"
	const csvData = "key,title,speaker,details,start,end,lane,vendor_only\n" +
		"fosdem-1,Imported Session,Ada Speaker,Imported public details,2099-08-21 12:00,2099-08-21 13:00,Main Lane,ignored\n"
	preview := postImportPreview(t, administrator, server, url.Values{
		"action": {"csv-preview"}, "csv_mappings": {mappings}, "csv_data": {csvData},
	})
	if proposals := importProposals(preview.body); preview.status != http.StatusOK ||
		len(frontendAlerts(importSection(t, preview.body, "CSV"))) != 0 ||
		!slices.Equal(proposals, []string{"Addition: Imported Session"}) {
		t.Fatalf("CSV preview = %d %q, proposals %q", preview.status, frontendAlerts(preview.body), proposals)
	}
	imported := confirmImport(t, administrator, server, preview, "csv-import", "import-csv-session")
	page := getFrontendPage(t, administrator, server.address, planningPath)
	if len(imported) != 1 || !strings.Contains(historyEntry(t, page.body, imported[0]), "New Session #") {
		t.Fatalf("CSV import changes = %v, want one Session creation", imported)
	}
	for id, title := range planningPublishedSessions(t, page.body) {
		if title == "Imported Session" {
			t.Errorf("CSV Import Published Session #%d", id)
		}
	}

	const repeatMappings = "key=external_key\ntitle=title\ndetails=public_details"
	const repeatData = "key,title,details\nfosdem-1,Reviewed Imported Session,Updated imported details\n"
	repeat := postImportPreview(t, administrator, server, url.Values{
		"action": {"csv-preview"}, "csv_mappings": {repeatMappings}, "csv_data": {repeatData},
	})
	if proposals := importProposals(repeat.body); repeat.status != http.StatusOK ||
		!slices.Equal(proposals, []string{"Update: Reviewed Imported Session", "Update: Updated imported details"}) {
		t.Fatalf("repeat CSV preview = %d, proposals %q", repeat.status, proposals)
	}
	titleOnly := frontendForm(t, repeat.body, `name="action" value="csv-import"`)
	confirmation := frontendFormFields(titleOnly)
	confirmation["proposal_id"] = nil
	for _, match := range regexp.MustCompile(`(?s)name="proposal_id" value="([^"]+)"[^>]*>\s*Apply ([^<]*)`).FindAllStringSubmatch(titleOnly, -1) {
		if strings.TrimSpace(html.UnescapeString(match[2])) == "Reviewed Imported Session" {
			confirmation.Add("proposal_id", html.UnescapeString(match[1]))
		}
	}
	if len(confirmation["proposal_id"]) != 1 {
		t.Fatalf("CSV import form offers no title proposal: %q", titleOnly)
	}
	confirmation.Set("command_id", "import-reviewed-csv-title")
	known := planningChangeIDs(getFrontendPage(t, administrator, server.address, planningPath).body)
	postFrontendCommand(t, administrator, server.address, planningPath, "import reviewed CSV title", confirmation)
	updated, page := newDraftChanges(t, administrator, server, &known)
	if len(updated) != 1 || !strings.Contains(historyEntry(t, page.body, updated[0]),
		"title &#34;Imported Session&#34; → &#34;Reviewed Imported Session&#34;") ||
		strings.Contains(historyEntry(t, page.body, updated[0]), "Updated imported details") {
		t.Errorf("selected CSV title import changes = %v, want the title alone", updated)
	}

	for data, want := range map[[2]string]string{
		{"key=external_key", "key\nduplicate\nduplicate\n"}:                  "duplicate Import Reference",
		{"key=external_key\nnotes=crew_notes", "key,notes\nunsafe,secret\n"}: "cannot target crew_notes",
	} {
		refused := postImportPreview(t, administrator, server, url.Values{
			"action": {"csv-preview"}, "csv_mappings": {data[0]}, "csv_data": {data[1]},
		})
		if alerts := strings.Join(frontendAlerts(importSection(t, refused.body, "CSV")), " "); !strings.Contains(alerts, want) {
			t.Errorf("CSV preview of %q = %d %q, want %q", data[1], refused.status, alerts, want)
		}
	}
	malformed := postImportPreview(t, administrator, server, url.Values{
		"action": {"csv-preview"}, "csv_mappings": {"key=external_key\ntitle=title"},
		"csv_data": {"key,title\nmalformed,\"unterminated\n"},
	})
	if malformed.status != http.StatusUnprocessableEntity ||
		!strings.Contains(importSection(t, malformed.body, "CSV"), `aria-describedby="csv-data-error"`) {
		t.Errorf("malformed CSV preview = %d %q", malformed.status, frontendAlerts(malformed.body))
	}
	server.stop(t)
}

// TestProducerImportsICalendarWithEventTimeReview imports iCalendar events
// into the Draft through the Planning forms, with review of local times
// that are repeated or missing. The page does not show the unsupported
// properties or the applied defaults;
// TestICalendarPreviewConsumesFOSDEMStyleEventExplicitly holds them.
func TestProducerImportsICalendarWithEventTimeReview(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	const calendar = "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"X-WR-TIMEZONE:Europe/Berlin\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:fosdem-style-1\r\n" +
		"DTSTART;TZID=Europe/Berlin:20990821T140000\r\n" +
		"DTEND;TZID=Europe/Berlin:20990821T150000\r\n" +
		"SUMMARY:Imported Café & λ\r\n" +
		"DESCRIPTION:Line one\\nline two\r\n" +
		"LOCATION:Main Lane\r\n" +
		"CATEGORIES:General\r\n" +
		"URL:https://fosdem.org/example\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	preview := postImportPreview(t, administrator, server, url.Values{
		"action": {"icalendar-preview"}, "icalendar_data": {calendar},
	})
	if proposals := importProposals(preview.body); preview.status != http.StatusOK ||
		len(frontendAlerts(importSection(t, preview.body, "iCalendar"))) != 0 ||
		!slices.Equal(proposals, []string{"Addition: Imported Café & λ"}) {
		t.Fatalf("iCalendar preview = %d %q, proposals %q", preview.status, frontendAlerts(preview.body), proposals)
	}
	imported := confirmImport(t, administrator, server, preview, "icalendar-import", "import-icalendar-session")
	page := getFrontendPage(t, administrator, server.address, planningPath)
	if len(imported) != 1 || !strings.Contains(historyEntry(t, page.body, imported[0]), "New Session #") {
		t.Fatalf("iCalendar import changes = %v, want one Session creation", imported)
	}
	for id, title := range planningPublishedSessions(t, page.body) {
		if title == "Imported Café & λ" {
			t.Errorf("iCalendar Import Published Session #%d", id)
		}
	}

	const ambiguous = "BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:ambiguous\n" +
		"DTSTART;TZID=Europe/Berlin:20261025T023000\nDTEND;TZID=Europe/Berlin:20261025T034500\n" +
		"SUMMARY:Repeated hour\nLOCATION:Main Lane\nEND:VEVENT\nEND:VCALENDAR\n"
	unresolved := postImportPreview(t, administrator, server, url.Values{
		"action": {"icalendar-preview"}, "icalendar_data": {ambiguous},
	})
	if proposals := importProposals(unresolved.body); len(proposals) != 1 ||
		!strings.HasPrefix(proposals[0], "Unresolved:") || !strings.Contains(proposals[0], "choose Earlier or Later") {
		t.Errorf("ambiguous iCalendar proposals = %q", proposals)
	}
	resolved := postImportPreview(t, administrator, server, url.Values{
		"action": {"icalendar-preview"}, "icalendar_data": {ambiguous}, "icalendar_choices": {"ambiguous,DTSTART,Later"},
	})
	if proposals := importProposals(resolved.body); !slices.Equal(proposals, []string{"Addition: Repeated hour"}) {
		t.Errorf("resolved iCalendar proposals = %q", proposals)
	}

	const nonexistent = "BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:nonexistent\n" +
		"DTSTART;TZID=Europe/Berlin:20260329T023000\nDTEND;TZID=Europe/Berlin:20260329T034500\n" +
		"SUMMARY:Missing hour\nLOCATION:Main Lane\nEND:VEVENT\nEND:VCALENDAR\n"
	blocked := postImportPreview(t, administrator, server, url.Values{
		"action": {"icalendar-preview"}, "icalendar_data": {nonexistent},
	})
	if proposals := importProposals(blocked.body); len(proposals) != 1 ||
		!strings.HasPrefix(proposals[0], "Unresolved:") || !strings.Contains(proposals[0], "does not exist") {
		t.Errorf("nonexistent iCalendar proposals = %q", proposals)
	}
	server.stop(t)
}

func TestOperatorEndsLiveSessionWithoutMovingLaterSessions(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	startSessionThroughOperations(t, operator, server.address, sessionID, "start-keynote-before-end")
	startedRuns := runHistoryIDs(t, sessionRunHistory(t, operator, server.address, sessionID))
	endSessionThroughOperations(t, operator, server.address, sessionID, "end-keynote")
	page := getFrontendPage(t, operator, server.address, sessionOperationsPath)
	history := sessionRunHistory(t, operator, server.address, sessionID)
	actualStart, _ := runHistoryTime(t, history, "Actual Start")
	actualEnd, ended := runHistoryTime(t, history, "Actual End")
	if article := frontendSessionArticle(t, page.body, sessionID); !strings.Contains(article, `data-tone="ended">Ended</span>`) ||
		sessionLiveRevision(t, operator, server.address, sessionID) != 2 ||
		!slices.Equal(runHistoryIDs(t, history), startedRuns) || len(startedRuns) != 1 ||
		!ended || actualEnd.Before(actualStart) {
		t.Errorf("ended Session = %q, history %q", article, history)
	}

	listing := get(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule")
	listingBody, readErr := io.ReadAll(listing.Body)
	closeErr := listing.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read Schedule after End: %v", err)
	}
	if listing.StatusCode != http.StatusOK || strings.Contains(string(listingBody), "Opening Keynote") ||
		!strings.Contains(string(listingBody), "Closing Session") ||
		!strings.Contains(string(listingBody), "2099-08-21T12:00:00+02:00") {
		t.Errorf("Schedule after End = %d %q", listing.StatusCode, listingBody)
	}
	deepLink := get(t, authenticatedClient(t), server.address, fmt.Sprintf("/events/beamconf-2099/schedule/sessions/%d", sessionID))
	deepLinkBody, readErr := io.ReadAll(deepLink.Body)
	closeErr = deepLink.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read ended Session deep link: %v", err)
	}
	if deepLink.StatusCode != http.StatusOK || !strings.Contains(string(deepLinkBody), "Status: Ended") ||
		!strings.Contains(string(deepLinkBody), "Actual End:") {
		t.Errorf("ended Session deep link = %d %q", deepLink.StatusCode, deepLinkBody)
	}
	server.stop(t)
}

func TestSessionCommandsRejectStaleAndConflictingRetries(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	missingRevision := sessionOperationForm(t, operator, server.address, sessionID, operationAction("start-session"))
	missingRevision.Set("command_id", "missing-live-state-revision")
	missingRevision.Del("expected_live_state_revision")
	if refused := postSessionOperation(t, operator, server.address, sessionOperationsPath, missingRevision); refused.status != http.StatusBadRequest ||
		!frontendAlertsContain(refused.body, "Check the operation details and try again.") {
		t.Fatalf("missing expected Live State Revision = %d %q, want 400", refused.status, frontendAlerts(refused.body))
	}
	request := startSessionThroughOperations(t, operator, server.address, sessionID, "idempotent-start")
	history := sessionRunHistory(t, operator, server.address, sessionID)
	started := runHistoryIDs(t, history)
	actualStart, _ := runHistoryTime(t, history, "Actual Start")
	postFrontendCommand(t, operator, server.address, sessionOperationsPath, "exact Start Session retry", request)
	history = sessionRunHistory(t, operator, server.address, sessionID)
	retriedStart, _ := runHistoryTime(t, history, "Actual Start")
	if retried := runHistoryIDs(t, history); len(started) != 1 || !slices.Equal(retried, started) ||
		sessionLiveRevision(t, operator, server.address, sessionID) != 1 || !retriedStart.Equal(actualStart) {
		t.Errorf("exact retry = Runs %v starting %v, want original Runs %v starting %v", retried, retriedStart, started, actualStart)
	}
	if audits := sessionAudits(t, administrator, server.address, "StartSession", sessionID); audits["Succeeded"] != 1 {
		t.Errorf("Start Session Audit Entries after an exact retry = %v, want one success", audits)
	}

	// A stale Start is refused, and its retry replays the refusal. The page
	// does not carry the current Session state of the refusal; the Session
	// service test of a stale command holds it.
	stale := maps.Clone(request)
	stale.Set("command_id", "stale-start")
	stale.Set("expected_live_state_revision", "0")
	for range 2 {
		refused := postSessionOperation(t, operator, server.address, sessionOperationsPath, stale)
		if refused.status != http.StatusConflict || !frontendAlertsContain(refused.body, "Session changed; reload and try again.") {
			t.Fatalf("stale Start = %d %q, want 409", refused.status, frontendAlerts(refused.body))
		}
	}
	if audits := sessionAudits(t, administrator, server.address, "StartSession", sessionID); audits["Rejected:live_state_revision_conflict"] != 1 {
		t.Errorf("stale Start Audit Entries = %v, want one live_state_revision_conflict refusal", audits)
	}

	conflict := maps.Clone(request)
	conflict.Set("expected_live_state_revision", "1")
	if refused := postSessionOperation(t, operator, server.address, sessionOperationsPath, conflict); refused.status != http.StatusConflict ||
		!frontendAlertsContain(refused.body, "command_id was already used with a different payload") {
		t.Errorf("conflicting Command ID = %d %q, want 409", refused.status, frontendAlerts(refused.body))
	}
	// End at revision 1 succeeds only if the refused commands changed
	// nothing.
	if revision := sessionLiveRevision(t, operator, server.address, sessionID); revision != 1 {
		t.Fatalf("state mutated by rejected commands: revision %d, want 1", revision)
	}
	endSessionThroughOperations(t, operator, server.address, sessionID, "end-after-rejections")
	if revision, runs := sessionLiveRevision(t, operator, server.address, sessionID),
		runHistoryIDs(t, sessionRunHistory(t, operator, server.address, sessionID)); revision != 2 || !slices.Equal(runs, started) {
		t.Errorf("ended Session = revision %d, Runs %v, want 2 and %v", revision, runs, started)
	}
	server.stop(t)
}
