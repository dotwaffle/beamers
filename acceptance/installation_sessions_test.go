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

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	rundownv1 "github.com/dotwaffle/beamers/gen/beamers/rundown/v1"
	sessionv1 "github.com/dotwaffle/beamers/gen/beamers/session/v1"
	"github.com/dotwaffle/beamers/gen/beamers/session/v1/sessionv1connect"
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
	client := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)

	started, err := client.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "start-keynote",
		ExpectedLiveStateRevision: proto.Int64(0),
	}))
	if err != nil {
		t.Fatalf("Start Session RPC: %v", err)
	}
	state := started.Msg.GetState()
	if state.GetSessionId() != sessionID || state.GetSessionRunId() <= 0 ||
		state.GetLifecycle() != sessionv1.SessionLifecycle_SESSION_LIFECYCLE_LIVE ||
		state.GetLiveStateRevision() != 1 || state.GetActualStart() == nil || state.GetActualEnd() != nil {
		t.Errorf("started Session state = %+v", state)
	}
	// Actual Start comes from the wall clock, so the Event timezone offset
	// depends on the date of the test run.
	eventLocation, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatalf("load Event timezone: %v", err)
	}
	wantActualStart := state.GetActualStart().AsTime().In(eventLocation).Format(time.RFC3339)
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
	client := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)
	crewNotes := strings.Repeat("n", 1001)
	request := &sessionv1.CancelSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "cancel-keynote",
		ExpectedLiveStateRevision: proto.Int64(0),
		Confirmed:                 true,
		PublicCancellationMessage: "Speaker travel was disrupted.",
		CrewNotes:                 crewNotes,
	}

	unconfirmedMessage := proto.Clone(request)
	unconfirmed, ok := unconfirmedMessage.(*sessionv1.CancelSessionRequest)
	if !ok {
		t.Fatalf("cloned Cancel Session request type = %T", unconfirmedMessage)
	}
	unconfirmed.CommandId = "reject-unconfirmed-cancel"
	unconfirmed.Confirmed = false
	for range 2 {
		_, unconfirmedErr := client.CancelSession(
			t.Context(), connect.NewRequest(unconfirmed),
		)
		if connect.CodeOf(unconfirmedErr) != connect.CodeFailedPrecondition {
			t.Fatalf("unconfirmed Cancel Session = %v", unconfirmedErr)
		}
	}
	invalidTextMessage := proto.Clone(request)
	invalidText, ok := invalidTextMessage.(*sessionv1.CancelSessionRequest)
	if !ok {
		t.Fatalf("cloned Cancel Session text request type = %T", invalidTextMessage)
	}
	invalidText.CommandId = "reject-cancellation-text"
	invalidText.PublicCancellationMessage = strings.Repeat("x", 10001)
	for range 2 {
		_, invalidTextErr := client.CancelSession(
			t.Context(), connect.NewRequest(invalidText),
		)
		if connect.CodeOf(invalidTextErr) != connect.CodeInvalidArgument {
			t.Fatalf("invalid Cancel Session text = %v", invalidTextErr)
		}
	}
	audits, _ := readAuditHistory(t, administrator, server.address)
	rejections := map[string]int{
		"cancel_confirmation_required": 1,
		"cancellation_text_invalid":    1,
	}
	for _, entry := range audits {
		if entry.Action == "CancelSession" &&
			entry.TargetType == "Session" &&
			entry.TargetID == strconv.FormatInt(sessionID, 10) &&
			entry.Outcome == "Rejected" {
			rejections[entry.Reason]--
		}
	}
	for reason, remaining := range rejections {
		if remaining != 0 {
			t.Fatalf("Cancel Session rejection %q remaining = %d", reason, remaining)
		}
	}
	canceled, err := client.CancelSession(t.Context(), connect.NewRequest(request))
	if err != nil {
		t.Fatalf("Cancel Session RPC: %v", err)
	}
	if canceled.Msg.GetState().GetLifecycle() !=
		sessionv1.SessionLifecycle_SESSION_LIFECYCLE_CANCELED ||
		canceled.Msg.GetState().GetLiveStateRevision() != 1 ||
		canceled.Msg.GetState().GetSessionRunId() != 0 {
		t.Fatalf("canceled Session state = %+v", canceled.Msg.GetState())
	}
	retried, err := client.CancelSession(t.Context(), connect.NewRequest(request))
	if err != nil || !proto.Equal(retried.Msg, canceled.Msg) {
		t.Fatalf("exact Cancel Session retry = %+v, %v", retried, err)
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
	history, err := client.GetSessionHistory(t.Context(), connect.NewRequest(
		&sessionv1.GetSessionHistoryRequest{EventId: 1, SessionId: sessionID},
	))
	if err != nil || len(history.Msg.GetCancellations()) != 1 ||
		history.Msg.GetCancellations()[0].SessionRunId != nil ||
		history.Msg.GetCancellations()[0].GetPublicCancellationMessage() !=
			"Speaker travel was disrupted." ||
		history.Msg.GetCancellations()[0].GetCrewNotes() != crewNotes {
		t.Fatalf("cancellation history = %+v, %v", history, err)
	}
	server.stop(t)
}

func TestProducerReinstatesCanceledLiveSessionFromPlacementPreview(t *testing.T) {
	producer, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, producer, server)
	locationID, laneID := addPlacementLane(t, producer, server)
	operator := provisionOperator(t, producer, server)
	operatorClient := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)
	started, err := operatorClient.StartSession(t.Context(), connect.NewRequest(
		&sessionv1.StartSessionRequest{
			EventId: 1, SessionId: sessionID, CommandId: "start-before-cancel",
			ExpectedLiveStateRevision: proto.Int64(0),
		},
	))
	if err != nil {
		t.Fatalf("Start Session before cancellation: %v", err)
	}
	canceled, err := operatorClient.CancelSession(t.Context(), connect.NewRequest(
		&sessionv1.CancelSessionRequest{
			EventId: 1, SessionId: sessionID, CommandId: "cancel-live-keynote",
			ExpectedLiveStateRevision: new(started.Msg.GetState().GetLiveStateRevision()),
			Confirmed:                 true,
		},
	))
	if err != nil {
		t.Fatalf("Cancel Live Session: %v", err)
	}
	if canceled.Msg.GetState().GetActualEnd() == nil {
		t.Fatalf("canceled Live Session has no Actual End: %+v", canceled.Msg.GetState())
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

	producerClient := connectClient(sessionv1connect.NewSessionControlServiceClient, producer, server.address)
	proposedStart := time.Date(2099, 8, 21, 9, 30, 0, 0, time.UTC)
	hardPreview, err := producerClient.PreviewReinstateSession(
		t.Context(), connect.NewRequest(&sessionv1.PreviewReinstateSessionRequest{
			EventId: 1, SessionId: sessionID, ForecastStart: timestamppb.New(proposedStart),
			LaneIds: []int64{1}, LocationIds: []int64{1},
		}),
	)
	if err != nil || !hardPreview.Msg.GetRequiresHardBoundaryConfirmation() ||
		len(hardPreview.Msg.GetEffects()) < 2 {
		t.Fatalf("Hard placement preview = %+v, %v", hardPreview, err)
	}
	_, missingHardErr := producerClient.ReinstateSession(
		t.Context(), connect.NewRequest(&sessionv1.ReinstateSessionRequest{
			EventId: 1, SessionId: sessionID, CommandId: "reject-hard-reinstatement",
			ExpectedLiveStateRevision: new(canceled.Msg.GetState().GetLiveStateRevision()),
			ForecastStart:             timestamppb.New(proposedStart),
			LaneIds:                   []int64{1},
			LocationIds:               []int64{1},
			PreviewFingerprint:        hardPreview.Msg.GetPreviewFingerprint(),
			Confirmed:                 true,
		}),
	)
	if connect.CodeOf(missingHardErr) != connect.CodeFailedPrecondition {
		t.Fatalf("Reinstate without Hard confirmation = %v", missingHardErr)
	}
	previewRequest := &sessionv1.PreviewReinstateSessionRequest{
		EventId: 1, SessionId: sessionID, ForecastStart: timestamppb.New(proposedStart),
		LaneIds: []int64{laneID}, LocationIds: []int64{locationID},
	}
	preview, err := producerClient.PreviewReinstateSession(
		t.Context(), connect.NewRequest(previewRequest),
	)
	if err != nil {
		t.Fatalf("Preview Reinstate Session: %v", err)
	}
	if preview.Msg.GetPreviewFingerprint() == "" ||
		preview.Msg.GetRequiresHardBoundaryConfirmation() ||
		!slices.Equal(preview.Msg.GetCurrentLaneIds(), []int64{1}) ||
		!slices.Equal(preview.Msg.GetProposedLaneIds(), []int64{laneID}) ||
		!slices.Equal(preview.Msg.GetCurrentLocationIds(), []int64{1}) ||
		!slices.Equal(preview.Msg.GetProposedLocationIds(), []int64{locationID}) ||
		len(preview.Msg.GetEffects()) != 1 ||
		len(preview.Msg.GetChanges()) != 1 ||
		preview.Msg.GetChanges()[0].GetSessionId() != sessionID {
		t.Fatalf("Reinstate Session preview = %+v", preview.Msg)
	}
	request := &sessionv1.ReinstateSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "reinstate-keynote",
		ExpectedLiveStateRevision: new(canceled.Msg.GetState().GetLiveStateRevision()),
		ForecastStart:             timestamppb.New(proposedStart),
		LaneIds:                   []int64{laneID},
		LocationIds:               []int64{locationID},
		PreviewFingerprint:        preview.Msg.GetPreviewFingerprint(),
	}
	_, unconfirmedErr := producerClient.ReinstateSession(
		t.Context(), connect.NewRequest(request),
	)
	if connect.CodeOf(unconfirmedErr) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfirmed Reinstate Session = %v", unconfirmedErr)
	}
	request.Confirmed = true
	request.CommandId = "reinstate-keynote-confirmed"
	databasePath := filepath.Join(server.dataDir, "beamers.db")
	if fixtureErr := storetest.FailSessionForecastUpdate(
		t.Context(), databasePath, sessionID,
	); fixtureErr != nil {
		t.Fatalf("install Reinstate Session rollback fixture: %v", fixtureErr)
	}
	_, rollbackErr := producerClient.ReinstateSession(
		t.Context(), connect.NewRequest(request),
	)
	if connect.CodeOf(rollbackErr) != connect.CodeInternal {
		t.Fatalf("forced Reinstate Session rollback = %v", rollbackErr)
	}
	if fixtureErr := storetest.AllowSessionForecastUpdates(
		t.Context(), databasePath,
	); fixtureErr != nil {
		t.Fatalf("remove Reinstate Session rollback fixture: %v", fixtureErr)
	}
	afterRollback, err := producerClient.PreviewReinstateSession(
		t.Context(), connect.NewRequest(previewRequest),
	)
	if err != nil ||
		afterRollback.Msg.GetPreviewFingerprint() != preview.Msg.GetPreviewFingerprint() {
		t.Fatalf("Reinstate Session rollback changed placement = %+v, %v", afterRollback, err)
	}
	reinstated, err := producerClient.ReinstateSession(
		t.Context(), connect.NewRequest(request),
	)
	if err != nil {
		t.Fatalf("Reinstate Session: %v", err)
	}
	if reinstated.Msg.GetState().GetLifecycle() !=
		sessionv1.SessionLifecycle_SESSION_LIFECYCLE_SCHEDULED ||
		reinstated.Msg.GetState().GetLiveStateRevision() != 3 ||
		!reinstated.Msg.GetPreviousForecastStart().AsTime().Equal(
			started.Msg.GetState().GetActualStart().AsTime(),
		) {
		t.Fatalf("reinstated Session = %+v", reinstated.Msg)
	}
	retried, err := producerClient.ReinstateSession(
		t.Context(), connect.NewRequest(request),
	)
	if err != nil || !proto.Equal(retried.Msg, reinstated.Msg) {
		t.Fatalf("exact Reinstate Session retry = %+v, %v", retried, err)
	}
	history, err := producerClient.GetSessionHistory(t.Context(), connect.NewRequest(
		&sessionv1.GetSessionHistoryRequest{EventId: 1, SessionId: sessionID},
	))
	if err != nil || len(history.Msg.GetRuns()) != 1 ||
		history.Msg.GetRuns()[0].GetActualEnd() == nil ||
		history.Msg.GetRuns()[0].GetOutcome() !=
			sessionv1.SessionRunOutcome_SESSION_RUN_OUTCOME_CANCELED ||
		len(history.Msg.GetCancellations()) != 1 ||
		history.Msg.GetCancellations()[0].GetSessionRunId() !=
			history.Msg.GetRuns()[0].GetId() {
		t.Fatalf("reinstated Session history = %+v, %v", history, err)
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
	_, oldLaneScopeErr := operatorClient.StartSession(
		t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
			EventId: 1, SessionId: sessionID, CommandId: "reject-old-lane-scope",
			ExpectedLiveStateRevision: new(reinstated.Msg.GetState().GetLiveStateRevision()),
		}),
	)
	if connect.CodeOf(oldLaneScopeErr) != connect.CodePermissionDenied {
		t.Fatalf("old Lane scope after reinstatement = %v", oldLaneScopeErr)
	}
	server.stop(t)
}

func TestOperatorPreviewsAndAdjustsLiveSessionTarget(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	rippleSessionID := addSoftRippleSession(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	client := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)
	started, err := client.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "start-before-target-adjustment",
		ExpectedLiveStateRevision: proto.Int64(0),
	}))
	if err != nil {
		t.Fatalf("Start Session before Adjust Target: %v", err)
	}
	customPreview, err := client.PreviewAdjustTarget(t.Context(), connect.NewRequest(
		&sessionv1.PreviewAdjustTargetRequest{
			EventId: 1, SessionId: sessionID,
			Adjustment: &sessionv1.PreviewAdjustTargetRequest_Custom{
				Custom: durationpb.New(-2 * time.Minute),
			},
		},
	))
	if err != nil || !customPreview.Msg.GetProposedTarget().AsTime().Equal(
		customPreview.Msg.GetCurrentTarget().AsTime().Add(-2*time.Minute),
	) {
		t.Fatalf("custom Adjust Target preview = %+v, %v", customPreview, err)
	}
	_, unknownPresetErr := client.PreviewAdjustTarget(t.Context(), connect.NewRequest(
		&sessionv1.PreviewAdjustTargetRequest{
			EventId: 1, SessionId: sessionID,
			Adjustment: &sessionv1.PreviewAdjustTargetRequest_Preset{
				Preset: durationpb.New(7 * time.Minute),
			},
		},
	))
	if connect.CodeOf(unknownPresetErr) != connect.CodeInvalidArgument {
		t.Fatalf("unknown Adjust Target preset error = %v, want InvalidArgument", unknownPresetErr)
	}
	previewRequest := &sessionv1.PreviewAdjustTargetRequest{
		EventId: 1, SessionId: sessionID,
		Adjustment: &sessionv1.PreviewAdjustTargetRequest_Preset{
			Preset: durationpb.New(5 * time.Minute),
		},
	}
	preview, err := client.PreviewAdjustTarget(t.Context(), connect.NewRequest(previewRequest))
	if err != nil {
		t.Fatalf("Preview Adjust Target: %v", err)
	}
	if preview.Msg.GetPreviewFingerprint() == "" ||
		!preview.Msg.GetProposedTarget().AsTime().Equal(preview.Msg.GetCurrentTarget().AsTime().Add(5*time.Minute)) ||
		len(preview.Msg.GetConfiguredPresets()) != 3 ||
		!preview.Msg.GetRequiresHardBoundaryConfirmation() ||
		len(preview.Msg.GetEffects()) != 1 ||
		preview.Msg.GetEffects()[0].GetSessionId() != rippleSessionID ||
		!preview.Msg.GetEffects()[0].GetProposedForecastStart().AsTime().Equal(
			time.Date(2099, 8, 21, 9, 5, 0, 0, time.UTC),
		) ||
		!preview.Msg.GetEffects()[0].GetProposedForecastEnd().AsTime().Equal(
			time.Date(2099, 8, 21, 10, 0, 0, 0, time.UTC),
		) {
		t.Fatalf("Adjust Target preview = %+v", preview.Msg)
	}
	targetRequest := func(
		commandID string,
		expectedRevision int64,
		fingerprint string,
		confirmed bool,
		hardBoundaryConfirmed bool,
	) *sessionv1.AdjustTargetRequest {
		return &sessionv1.AdjustTargetRequest{
			EventId: 1, SessionId: sessionID, CommandId: commandID,
			ExpectedLiveStateRevision: new(expectedRevision),
			Adjustment: &sessionv1.AdjustTargetRequest_Preset{
				Preset: durationpb.New(5 * time.Minute),
			},
			PreviewFingerprint: fingerprint, Confirmed: confirmed,
			HardBoundaryConfirmed: hardBoundaryConfirmed,
		}
	}
	unconfirmed := targetRequest(
		"reject-unconfirmed-target", started.Msg.GetState().GetLiveStateRevision(),
		preview.Msg.GetPreviewFingerprint(), false, false,
	)
	_, unconfirmedErr := client.AdjustTarget(t.Context(), connect.NewRequest(unconfirmed))
	if connect.CodeOf(unconfirmedErr) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfirmed Adjust Target error = %v, want FailedPrecondition", unconfirmedErr)
	}
	missingHardConfirmation := targetRequest(
		"reject-unconfirmed-hard-boundary", started.Msg.GetState().GetLiveStateRevision(),
		preview.Msg.GetPreviewFingerprint(), true, false,
	)
	_, missingHardErr := client.AdjustTarget(t.Context(), connect.NewRequest(missingHardConfirmation))
	if connect.CodeOf(missingHardErr) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfirmed Hard Boundary error = %v, want FailedPrecondition", missingHardErr)
	}
	corrected, err := client.CorrectLiveDetails(t.Context(), connect.NewRequest(
		&sessionv1.CorrectLiveDetailsRequest{
			EventId: 1, SessionId: sessionID, CommandId: "correct-before-stale-target",
			ExpectedLiveStateRevision: new(started.Msg.GetState().GetLiveStateRevision()),
			Confirmed:                 true, Title: "Target-adjusted Keynote",
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
		},
	))
	if err != nil || corrected.Msg.GetState().GetLiveStateRevision() != 2 {
		t.Fatalf("Live correction before stale Adjust Target = %+v, %v", corrected, err)
	}
	staleRequest := targetRequest(
		"reject-stale-target-preview", started.Msg.GetState().GetLiveStateRevision(),
		preview.Msg.GetPreviewFingerprint(), true, true,
	)
	_, staleErr := client.AdjustTarget(t.Context(), connect.NewRequest(staleRequest))
	if connect.CodeOf(staleErr) != connect.CodeAborted {
		t.Fatalf("stale Adjust Target preview error = %v, want Aborted", staleErr)
	}
	freshPreview, err := client.PreviewAdjustTarget(t.Context(), connect.NewRequest(previewRequest))
	if err != nil {
		t.Fatalf("refresh Adjust Target preview: %v", err)
	}
	revisionConflict := targetRequest(
		"reject-target-revision-conflict", started.Msg.GetState().GetLiveStateRevision(),
		freshPreview.Msg.GetPreviewFingerprint(), true, true,
	)
	_, revisionErr := client.AdjustTarget(t.Context(), connect.NewRequest(revisionConflict))
	if connect.CodeOf(revisionErr) != connect.CodeAborted {
		t.Fatalf("Adjust Target revision error = %v, want Aborted", revisionErr)
	}
	databasePath := filepath.Join(server.dataDir, "beamers.db")
	if fixtureErr := storetest.FailSessionRunUpdates(t.Context(), databasePath); fixtureErr != nil {
		t.Fatalf("install Adjust Target rollback fixture: %v", fixtureErr)
	}
	rollbackRequest := targetRequest(
		"force-target-rollback", corrected.Msg.GetState().GetLiveStateRevision(),
		freshPreview.Msg.GetPreviewFingerprint(), true, true,
	)
	_, rollbackErr := client.AdjustTarget(t.Context(), connect.NewRequest(rollbackRequest))
	if connect.CodeOf(rollbackErr) != connect.CodeInternal {
		t.Fatalf("forced Adjust Target rollback error = %v, want Internal", rollbackErr)
	}
	if fixtureErr := storetest.AllowSessionRunUpdates(t.Context(), databasePath); fixtureErr != nil {
		t.Fatalf("remove Adjust Target rollback fixture: %v", fixtureErr)
	}
	request := targetRequest(
		"adjust-keynote-target", corrected.Msg.GetState().GetLiveStateRevision(),
		freshPreview.Msg.GetPreviewFingerprint(), true, true,
	)
	adjusted, err := client.AdjustTarget(t.Context(), connect.NewRequest(request))
	if err != nil {
		t.Fatalf("Adjust Target: %v", err)
	}
	if adjusted.Msg.GetState().GetLiveStateRevision() != 3 ||
		!adjusted.Msg.GetForecastEnd().AsTime().Equal(freshPreview.Msg.GetProposedTarget().AsTime()) ||
		len(adjusted.Msg.GetChanges()) != 2 {
		t.Errorf("adjusted target = %+v", adjusted.Msg)
	}
	retried, err := client.AdjustTarget(t.Context(), connect.NewRequest(request))
	if err != nil || !retried.Msg.GetForecastEnd().AsTime().Equal(adjusted.Msg.GetForecastEnd().AsTime()) {
		t.Fatalf("exact Adjust Target retry = %+v, %v", retried, err)
	}
	listing := get(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule")
	body, readErr := io.ReadAll(listing.Body)
	closeErr := listing.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read adjusted public Schedule: %v", err)
	}
	if !strings.Contains(string(body), freshPreview.Msg.GetProposedTarget().AsTime().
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
	client := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)
	started, err := client.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "start-before-pull-forward",
		ExpectedLiveStateRevision: proto.Int64(0),
	}))
	if err != nil {
		t.Fatalf("Start Session before Pull Forward: %v", err)
	}
	ended, err := client.EndSession(t.Context(), connect.NewRequest(&sessionv1.EndSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "end-before-pull-forward",
		ExpectedLiveStateRevision: new(started.Msg.GetState().GetLiveStateRevision()),
	}))
	if err != nil {
		t.Fatalf("End Session before Pull Forward: %v", err)
	}
	preview, err := client.PreviewPullForward(t.Context(), connect.NewRequest(
		&sessionv1.PreviewPullForwardRequest{EventId: 1, SessionId: sessionID},
	))
	if err != nil {
		t.Fatalf("Preview Pull Forward: %v", err)
	}
	if preview.Msg.GetPreviewFingerprint() == "" || len(preview.Msg.GetChanges()) != 1 ||
		len(preview.Msg.GetEffects()) != 1 ||
		preview.Msg.GetChanges()[0].GetSessionId() != rippleSessionID ||
		!preview.Msg.GetEffects()[0].GetCurrentForecastStart().AsTime().Equal(
			time.Date(2099, 8, 21, 9, 0, 0, 0, time.UTC),
		) ||
		!preview.Msg.GetChanges()[0].GetForecastStart().AsTime().Equal(
			ended.Msg.GetState().GetActualEnd().AsTime(),
		) {
		t.Fatalf("Pull Forward preview = %+v", preview.Msg)
	}
	unconfirmed := &sessionv1.PullForwardRequest{
		EventId: 1, SessionId: sessionID, CommandId: "reject-unconfirmed-pull-forward",
		ExpectedLiveStateRevision: new(ended.Msg.GetState().GetLiveStateRevision()),
		PreviewFingerprint:        preview.Msg.GetPreviewFingerprint(),
	}
	_, unconfirmedErr := client.PullForward(t.Context(), connect.NewRequest(unconfirmed))
	if connect.CodeOf(unconfirmedErr) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfirmed Pull Forward error = %v, want FailedPrecondition", unconfirmedErr)
	}
	databasePath := filepath.Join(server.dataDir, "beamers.db")
	if fixtureErr := storetest.FailSessionForecastUpdate(
		t.Context(), databasePath, rippleSessionID,
	); fixtureErr != nil {
		t.Fatalf("install Pull Forward rollback fixture: %v", fixtureErr)
	}
	request := &sessionv1.PullForwardRequest{
		EventId: 1, SessionId: sessionID, CommandId: "pull-forward-after-end",
		ExpectedLiveStateRevision: new(ended.Msg.GetState().GetLiveStateRevision()),
		PreviewFingerprint:        preview.Msg.GetPreviewFingerprint(), Confirmed: true,
	}
	_, rollbackErr := client.PullForward(t.Context(), connect.NewRequest(request))
	if connect.CodeOf(rollbackErr) != connect.CodeInternal {
		t.Fatalf("forced Pull Forward rollback error = %v, want Internal", rollbackErr)
	}
	if fixtureErr := storetest.AllowSessionForecastUpdates(
		t.Context(), databasePath,
	); fixtureErr != nil {
		t.Fatalf("remove Pull Forward rollback fixture: %v", fixtureErr)
	}
	afterRollback, err := client.PreviewPullForward(t.Context(), connect.NewRequest(
		&sessionv1.PreviewPullForwardRequest{EventId: 1, SessionId: sessionID},
	))
	if err != nil ||
		afterRollback.Msg.GetPreviewFingerprint() != preview.Msg.GetPreviewFingerprint() {
		t.Fatalf("Pull Forward rollback changed timing = %+v, %v", afterRollback, err)
	}
	pulled, err := client.PullForward(t.Context(), connect.NewRequest(request))
	if err != nil {
		t.Fatalf(
			"Pull Forward with expected revision %d: %v",
			request.GetExpectedLiveStateRevision(), err,
		)
	}
	if pulled.Msg.GetState().GetLifecycle() !=
		sessionv1.SessionLifecycle_SESSION_LIFECYCLE_ENDED ||
		pulled.Msg.GetState().GetLiveStateRevision() !=
			ended.Msg.GetState().GetLiveStateRevision() ||
		len(pulled.Msg.GetChanges()) != 1 ||
		pulled.Msg.GetChanges()[0].GetSessionId() != rippleSessionID {
		t.Fatalf("Pull Forward result = %+v", pulled.Msg)
	}
	retried, err := client.PullForward(t.Context(), connect.NewRequest(request))
	if err != nil || !proto.Equal(retried.Msg, pulled.Msg) {
		t.Fatalf("exact Pull Forward retry = %+v, %v", retried, err)
	}
	server.stop(t)
}

func TestOperatorCorrectsLiveDetailsWithoutRewritingRunSnapshot(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	operator := provisionOperator(t, administrator, server)
	client := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)
	started, err := client.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "start-before-detail-correction",
		ExpectedLiveStateRevision: proto.Int64(0),
	}))
	if err != nil {
		t.Fatalf("Start Session before Live Detail Correction: %v", err)
	}
	pending := editDraftSession(t, administrator, server, "draft-title-before-live-correction", sessionID,
		url.Values{"session_title": {"Pending Draft Title"}})
	request := &sessionv1.CorrectLiveDetailsRequest{
		EventId: 1, SessionId: sessionID, CommandId: "correct-live-details",
		ExpectedLiveStateRevision: new(started.Msg.GetState().GetLiveStateRevision()),
		Confirmed:                 true, Title: "Corrected Keynote", Speaker: "Avery Speaker",
		PublicDetails: "Corrected public description",
		UpdateMask:    &fieldmaskpb.FieldMask{Paths: []string{"title", "speaker", "public_details"}},
	}
	corrected, err := client.CorrectLiveDetails(t.Context(), connect.NewRequest(request))
	if err != nil {
		t.Fatalf("Correct Live Details RPC: %v", err)
	}
	if corrected.Msg.GetState().GetLiveStateRevision() != 2 || corrected.Msg.GetAmendmentId() <= 0 {
		t.Errorf("corrected Live state = %+v, amendment %d", corrected.Msg.GetState(), corrected.Msg.GetAmendmentId())
	}
	retried, err := client.CorrectLiveDetails(t.Context(), connect.NewRequest(request))
	if err != nil || retried.Msg.GetAmendmentId() != corrected.Msg.GetAmendmentId() {
		t.Fatalf("exact Live Detail Correction retry = %+v, %v", retried, err)
	}
	unconfirmedRequest := &sessionv1.CorrectLiveDetailsRequest{
		EventId: 1, SessionId: sessionID, CommandId: "unconfirmed-live-details",
		ExpectedLiveStateRevision: proto.Int64(2), Title: "Must Not Apply",
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}
	for range 2 {
		_, unconfirmedErr := client.CorrectLiveDetails(
			t.Context(), connect.NewRequest(unconfirmedRequest),
		)
		if connect.CodeOf(unconfirmedErr) != connect.CodeFailedPrecondition {
			t.Errorf("unconfirmed Live Detail Correction error = %v, want FailedPrecondition", unconfirmedErr)
		}
	}
	broadCorrectionRequest := &sessionv1.CorrectLiveDetailsRequest{
		EventId: 1, SessionId: sessionID, CommandId: "reject-broad-live-correction",
		ExpectedLiveStateRevision: proto.Int64(2), Confirmed: true,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"crew_notes"}},
	}
	for range 2 {
		_, broadCorrectionErr := client.CorrectLiveDetails(
			t.Context(), connect.NewRequest(broadCorrectionRequest),
		)
		if connect.CodeOf(broadCorrectionErr) != connect.CodeInvalidArgument {
			t.Errorf("broad Live Detail Correction error = %v, want InvalidArgument", broadCorrectionErr)
		}
	}
	emptyCorrectionRequest := &sessionv1.CorrectLiveDetailsRequest{
		EventId: 1, SessionId: sessionID, CommandId: "reject-empty-live-correction",
		ExpectedLiveStateRevision: proto.Int64(2), Confirmed: true,
	}
	for range 2 {
		_, emptyCorrectionErr := client.CorrectLiveDetails(
			t.Context(), connect.NewRequest(emptyCorrectionRequest),
		)
		if connect.CodeOf(emptyCorrectionErr) != connect.CodeInvalidArgument {
			t.Errorf(
				"empty Live Detail Correction error = %v, want InvalidArgument",
				emptyCorrectionErr,
			)
		}
	}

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

	if _, endErr := client.EndSession(t.Context(), connect.NewRequest(&sessionv1.EndSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "end-after-live-detail-correction",
		ExpectedLiveStateRevision: proto.Int64(2),
	})); endErr != nil {
		t.Fatalf("End Session after Live Detail Correction: %v", endErr)
	}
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

	history, err := client.GetSessionHistory(t.Context(), connect.NewRequest(&sessionv1.GetSessionHistoryRequest{
		EventId: 1, SessionId: sessionID,
	}))
	if err != nil {
		t.Fatalf("Get Session history RPC: %v", err)
	}
	if len(history.Msg.GetRuns()) != 1 {
		t.Fatalf("Session Run history = %+v, want one Run", history.Msg.GetRuns())
	}
	run := history.Msg.GetRuns()[0]
	if run.GetSnapshot().GetTitle() != "Opening Keynote" || run.GetSnapshot().GetSpeaker() != "Original Speaker" ||
		run.GetSnapshot().GetPublishedRevision() != 1 ||
		run.GetSnapshot().GetType() != rundownv1.SessionType_SESSION_TYPE_PRESENTATION ||
		run.GetSnapshot().GetTimingPolicy() != rundownv1.TimingPolicy_TIMING_POLICY_FIXED_END ||
		run.GetSnapshot().GetStartBoundary() != rundownv1.Boundary_BOUNDARY_HARD ||
		run.GetSnapshot().GetEndBoundary() != rundownv1.Boundary_BOUNDARY_HARD ||
		run.GetSnapshot().GetMinimumDuration().AsDuration() != 30*time.Minute ||
		len(run.GetSnapshot().GetLaneIds()) != 1 || len(run.GetSnapshot().GetLocationIds()) != 1 ||
		len(run.GetAmendments()) != 1 || run.GetAmendments()[0].GetId() != corrected.Msg.GetAmendmentId() ||
		run.GetAmendments()[0].GetDetails().GetTitle() != "Corrected Keynote" {
		t.Errorf("Session Run immutable history = %+v", run)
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
	sessionClient := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)
	if _, err := sessionClient.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "start-before-blocked-publish",
		ExpectedLiveStateRevision: proto.Int64(0),
	})); err != nil {
		t.Fatalf("Start Session before blocked Publish: %v", err)
	}
	title := editDraftSession(t, administrator, server, "edit-live-session-title", sessionID,
		url.Values{"session_title": {"Draft Must Not Reach Live"}})
	laneID := strconv.FormatInt(planningFirstStructureID(t, administrator, server.address, "session_lane_id"), 10)
	lane := planningSubmitDraft(t, administrator, server.address, 1, "rename-live-session-lane",
		`name="lane_id" value="`+laneID+`"`, url.Values{"lane_name": {"Renamed Live Lane"}})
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
	if len(updated) != 1 || !strings.Contains(historyEntry(t, page.body, updated[0]), "Reviewed Imported Session") ||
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
	client := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)
	started, err := client.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "start-keynote-before-end",
		ExpectedLiveStateRevision: proto.Int64(0),
	}))
	if err != nil {
		t.Fatalf("Start Session before End: %v", err)
	}
	ended, err := client.EndSession(t.Context(), connect.NewRequest(&sessionv1.EndSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "end-keynote",
		ExpectedLiveStateRevision: proto.Int64(1),
	}))
	if err != nil {
		t.Fatalf("End Session RPC: %v", err)
	}
	state := ended.Msg.GetState()
	if state.GetSessionId() != sessionID || state.GetSessionRunId() != started.Msg.GetState().GetSessionRunId() ||
		state.GetLifecycle() != sessionv1.SessionLifecycle_SESSION_LIFECYCLE_ENDED ||
		state.GetLiveStateRevision() != 2 || state.GetActualEnd() == nil ||
		state.GetActualEnd().AsTime().Before(state.GetActualStart().AsTime()) {
		t.Errorf("ended Session state = %+v", state)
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
	client := connectClient(sessionv1connect.NewSessionControlServiceClient, operator, server.address)
	_, missingRevisionErr := client.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "missing-live-state-revision",
	}))
	if connect.CodeOf(missingRevisionErr) != connect.CodeInvalidArgument {
		t.Fatalf("missing expected Live State Revision error = %v, want InvalidArgument", missingRevisionErr)
	}
	request := connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "idempotent-start",
		ExpectedLiveStateRevision: proto.Int64(0),
	})
	started, err := client.StartSession(t.Context(), request)
	if err != nil {
		t.Fatalf("first Start Session: %v", err)
	}
	retried, err := client.StartSession(t.Context(), connect.NewRequest(request.Msg))
	if err != nil {
		t.Fatalf("exact Start Session retry: %v", err)
	}
	if retried.Msg.GetState().GetSessionRunId() != started.Msg.GetState().GetSessionRunId() ||
		retried.Msg.GetState().GetLiveStateRevision() != 1 ||
		!retried.Msg.GetState().GetActualStart().AsTime().Equal(started.Msg.GetState().GetActualStart().AsTime()) {
		t.Errorf("exact retry = %+v, want original %+v", retried.Msg.GetState(), started.Msg.GetState())
	}

	staleRequest := &sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "stale-start",
		ExpectedLiveStateRevision: proto.Int64(0),
	}
	_, staleErr := client.StartSession(t.Context(), connect.NewRequest(staleRequest))
	if connect.CodeOf(staleErr) != connect.CodeAborted {
		t.Fatalf("stale Start error = %v, want Aborted", staleErr)
	}
	var staleConnectErr *connect.Error
	if !errors.As(staleErr, &staleConnectErr) {
		t.Fatalf("stale Start error type = %T", staleErr)
	}
	var current *sessionv1.SessionState
	for _, detail := range staleConnectErr.Details() {
		value, detailErr := detail.Value()
		if detailErr != nil {
			t.Fatalf("decode stale Start detail: %v", detailErr)
		}
		if state, ok := value.(*sessionv1.SessionState); ok {
			current = state
		}
	}
	if current == nil || current.GetSessionRunId() != started.Msg.GetState().GetSessionRunId() ||
		current.GetLifecycle() != sessionv1.SessionLifecycle_SESSION_LIFECYCLE_LIVE ||
		current.GetLiveStateRevision() != 1 {
		t.Errorf("stale Start current state = %+v", current)
	}
	_, staleRetryErr := client.StartSession(t.Context(), connect.NewRequest(staleRequest))
	var staleRetryConnectErr *connect.Error
	if connect.CodeOf(staleRetryErr) != connect.CodeAborted ||
		!errors.As(staleRetryErr, &staleRetryConnectErr) || len(staleRetryConnectErr.Details()) != 1 {
		t.Fatalf("stale Start retry error = %v, want original Aborted detail", staleRetryErr)
	}
	retriedDetail, detailErr := staleRetryConnectErr.Details()[0].Value()
	if detailErr != nil {
		t.Fatalf("decode stale Start retry detail: %v", detailErr)
	}
	retriedCurrent, ok := retriedDetail.(*sessionv1.SessionState)
	if !ok || retriedCurrent.GetSessionRunId() != current.GetSessionRunId() ||
		retriedCurrent.GetLiveStateRevision() != current.GetLiveStateRevision() {
		t.Errorf("stale Start retry detail = %+v, want original %+v", retriedCurrent, current)
	}

	_, conflictErr := client.StartSession(t.Context(), connect.NewRequest(&sessionv1.StartSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "idempotent-start",
		ExpectedLiveStateRevision: proto.Int64(1),
	}))
	if connect.CodeOf(conflictErr) != connect.CodeAlreadyExists {
		t.Errorf("conflicting Command ID error = %v, want AlreadyExists", conflictErr)
	}
	ended, err := client.EndSession(t.Context(), connect.NewRequest(&sessionv1.EndSessionRequest{
		EventId: 1, SessionId: sessionID, CommandId: "end-after-rejections",
		ExpectedLiveStateRevision: proto.Int64(1),
	}))
	if err != nil {
		t.Fatalf("End Session after rejected commands: %v", err)
	}
	if ended.Msg.GetState().GetSessionRunId() != started.Msg.GetState().GetSessionRunId() ||
		ended.Msg.GetState().GetLiveStateRevision() != 2 {
		t.Errorf("state mutated by rejected commands: %+v", ended.Msg.GetState())
	}
	server.stop(t)
}
