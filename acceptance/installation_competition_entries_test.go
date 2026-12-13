package acceptance_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	competitionv1 "github.com/dotwaffle/beamers/gen/beamers/competition/v1"
	"github.com/dotwaffle/beamers/gen/beamers/competition/v1/competitionv1connect"
	programv1 "github.com/dotwaffle/beamers/gen/beamers/program/v1"
	"github.com/dotwaffle/beamers/gen/beamers/program/v1/programv1connect"
	resultsv1 "github.com/dotwaffle/beamers/gen/beamers/results/v1"
	"github.com/dotwaffle/beamers/gen/beamers/results/v1/resultsv1connect"
)

func TestProducerCreatesIncludedCompetitionEntry(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, deadline := addCompetitionSession(t, administrator, server)

	// The page shows the stored Deadline in its datetime. The effective
	// default disposition reaches a new Entry, below; the service test of
	// the Competition defaults holds the value itself.
	deadlineText := `<strong>Submission Deadline:</strong><time data-event-time datetime="` +
		deadline.UTC().Format(time.RFC3339) + `"`
	if page := competitionEntriesPage(t, administrator, server.address, competitionID); !strings.Contains(page.body, deadlineText) {
		t.Fatalf("Competition configuration lacks the Deadline %s: %q", deadline, page.body)
	}
	schedulePage := get(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule")
	schedulePageBody, readErr := io.ReadAll(schedulePage.Body)
	closeErr := schedulePage.Body.Close()
	if joinedErr := errors.Join(readErr, closeErr); joinedErr != nil {
		t.Fatalf("read Schedule before Entry invalidation: %v", joinedErr)
	}
	entryStream, entryStreamReader := openPublicScheduleEvents(
		t,
		authenticatedClient(t),
		server.address,
		publicScheduleEventsPath(t, schedulePageBody),
	)
	create := entriesForm(t, administrator, server.address, competitionID, 0, operationAction("create-entry"))
	create.Set("command_id", "create-included-entry")
	create.Set("entry_name", "Project Aurora")
	create.Set("public_details", "An attendee-visible demo")
	create.Set("crew_notes", "Needs the HDMI adapter")
	entriesCommand(t, administrator, server.address, competitionID, "Create Entry", create)
	readPublicScheduleInvalidation(t, entryStreamReader)
	if closeErr = entryStream.Body.Close(); closeErr != nil {
		t.Fatalf("close Entry Schedule stream: %v", closeErr)
	}
	page := competitionEntriesPage(t, administrator, server.address, competitionID)
	entryID := entryIDByName(t, page.body, "Project Aurora")
	if revision := frontendEntryRevision(t, page.body, int(entryID)); entryID <= 0 || revision != "1" ||
		entryDisposition(t, page.body, entryID) != "Included" {
		t.Fatalf("created Competition Entry #%d = revision %s, disposition %s",
			entryID, revision, entryDisposition(t, page.body, entryID))
	}
	update := entriesForm(t, administrator, server.address, competitionID, entryID, operationAction("update-entry"))
	stale := maps.Clone(update)
	update.Set("command_id", "update-included-entry")
	update.Set("entry_name", "Project Aurora Revised")
	update.Set("public_details", "An attendee-visible revised demo")
	entriesCommand(t, administrator, server.address, competitionID, "update Entry", update)
	page = competitionEntriesPage(t, administrator, server.address, competitionID)
	if revision := frontendEntryRevision(t, page.body, int(entryID)); revision != "2" ||
		entryIDByName(t, page.body, "Project Aurora Revised") != entryID {
		t.Fatalf("updated Competition Entry = revision %s: %q", revision, frontendEntryArticle(t, page.body, int(entryID)))
	}
	stale.Set("command_id", "stale-entry-update")
	stale.Set("entry_name", "Stale Project")
	if refused := postEntries(t, administrator, server.address, competitionID, stale); refused.status != http.StatusConflict ||
		!frontendAlertsContain(refused.body, "Competition state changed. Reload and try again.") {
		t.Fatalf("stale Entry update = %d %q, want 409", refused.status, frontendAlerts(refused.body))
	}
	scheduleBody := func() string {
		t.Helper()
		response := get(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule/sessions/"+strconv.FormatInt(competitionID, 10))
		body, bodyReadErr := io.ReadAll(response.Body)
		bodyCloseErr := response.Body.Close()
		if joinedErr := errors.Join(bodyReadErr, bodyCloseErr); joinedErr != nil {
			t.Fatalf("read public Competition: %v", joinedErr)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("public Competition status = %d: %s", response.StatusCode, body)
		}
		return string(body)
	}
	if body := scheduleBody(); !strings.Contains(body, "Project Aurora Revised") ||
		strings.Contains(body, "Needs the HDMI adapter") {
		t.Fatalf("Included Entry public projection = %q", body)
	}
	changeDisposition := func(commandID, disposition string, confirmed bool) frontendResponse {
		t.Helper()
		values := entriesForm(t, administrator, server.address, competitionID, entryID, operationAction("change-disposition"))
		values.Set("command_id", commandID)
		values.Set("disposition", disposition)
		if confirmed {
			values.Set("confirmed_live_override", "true")
		}
		return postEntries(t, administrator, server.address, competitionID, values)
	}
	requireDisposition := func(step, want string) {
		t.Helper()
		page := competitionEntriesPage(t, administrator, server.address, competitionID)
		if got := entryDisposition(t, page.body, entryID); got != want {
			t.Fatalf("%s: Entry disposition = %s, want %s", step, got, want)
		}
	}
	if answer := changeDisposition("make-entry-pending", "Pending", false); answer.status != http.StatusSeeOther {
		t.Fatalf("make Entry Pending = %d %q", answer.status, frontendAlerts(answer.body))
	}
	requireDisposition("make Entry Pending", "Pending")
	if body := scheduleBody(); strings.Contains(body, "Project Aurora Revised") ||
		strings.Contains(body, "Needs the HDMI adapter") {
		t.Fatalf("Pending Entry leaked publicly = %q", body)
	}
	if answer := changeDisposition("include-entry", "Included", false); answer.status != http.StatusSeeOther {
		t.Fatalf("include Entry = %d %q", answer.status, frontendAlerts(answer.body))
	}
	requireDisposition("include Entry", "Included")
	configureReadinessThroughEntries(t, administrator, server.address, competitionID,
		"disable-delivery-for-disposition-test", false, false)
	startSessionThroughOperations(t, administrator, server.address, competitionID, "start-competition")
	included := entryRevision(t, administrator, server.address, competitionID, entryID)
	unconfirmed := changeDisposition("reject-live-entry-without-confirmation", "Rejected", false)
	if unconfirmed.status != http.StatusUnprocessableEntity {
		t.Fatalf("unconfirmed live disposition = %d %q, want 422", unconfirmed.status, frontendAlerts(unconfirmed.body))
	}
	assertAccessibleFormErrors(t, unconfirmed, map[string]string{
		"change-disposition-" + strconv.FormatInt(entryID, 10) + "-confirmed-live-override": "The Entry cannot take that transition.",
	})
	if revision := entryRevision(t, administrator, server.address, competitionID, entryID); revision != included {
		t.Fatalf("refused live disposition moved the Entry to revision %d, want %d", revision, included)
	}
	requireDisposition("refused live disposition", "Included")
	if answer := changeDisposition("reject-live-entry", "Rejected", true); answer.status != http.StatusSeeOther {
		t.Fatalf("reject live Entry = %d %q", answer.status, frontendAlerts(answer.body))
	}
	requireDisposition("reject live Entry", "Rejected")
	if body := scheduleBody(); strings.Contains(body, "Project Aurora Revised") {
		t.Fatalf("Rejected Entry remained public = %q", body)
	}
	rejected := entryRevision(t, administrator, server.address, competitionID, entryID)
	preview := previewAdjustTargetThroughOperations(t, administrator, server.address, competitionID, "5m", false)
	reschedule := timingConfirmation(t, preview, "adjust-target", "reschedule-competition")
	reschedule.Set("confirmed", "true")
	reschedule.Set("hard_boundary_confirmed", "true")
	postFrontendCommand(t, administrator, server.address, sessionOperationsPath, "reschedule Competition", reschedule)
	retained := competitionEntriesPage(t, administrator, server.address, competitionID)
	if !strings.Contains(retained.body, deadlineText) {
		t.Fatalf("Competition Deadline moved during reschedule: %q", retained.body)
	}
	article := frontendEntryArticle(t, retained.body, int(entryID))
	if strings.Count(retained.body, `<article id="entry-`) != 1 ||
		frontendEntryRevision(t, retained.body, int(entryID)) != strconv.FormatInt(rejected, 10) ||
		!strings.Contains(article, "Needs the HDMI adapter") {
		t.Fatalf("closed Competition changed Entry history: %q", article)
	}
	auditResponse := get(t, administrator, server.address, "/admin/audit")
	auditBody, readErr := io.ReadAll(auditResponse.Body)
	closeErr = auditResponse.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read Competition Audit history: %v", err)
	}
	if !strings.Contains(string(auditBody), "ChangeCompetitionEntryDisposition") {
		t.Fatalf("Competition disposition change missing from Audit history: %s", auditBody)
	}
	server.stop(t)
}

func TestProducerStagesAndReviewsCompetitionResults(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	firstID := createEntryThroughEntries(t, administrator, server.address, competitionID, "create-results-entry-first", "First Result")
	secondID := createEntryThroughEntries(t, administrator, server.address, competitionID, "create-results-entry-second", "Second Result")
	resultsClient := connectClient(resultsv1connect.NewResultsServiceClient, administrator, server.address)
	initial, err := resultsClient.GetCompetitionResultsDraft(
		t.Context(),
		connect.NewRequest(&resultsv1.GetCompetitionResultsDraftRequest{
			EventId: 1, SessionId: competitionID,
		}),
	)
	if err != nil || initial.Msg.GetDraft().GetRevision() != 0 ||
		initial.Msg.GetDraft().GetDisposition() !=
			resultsv1.ResultsDisposition_RESULTS_DISPOSITION_PENDING {
		t.Fatalf("initial Results Draft = %+v, %v", initial, err)
	}
	saved, err := resultsClient.SaveCompetitionResultsDraft(
		t.Context(),
		connect.NewRequest(&resultsv1.SaveCompetitionResultsDraftRequest{
			EventId: 1, SessionId: competitionID, CommandId: "save-results-draft",
			ExpectedRevision: 0,
			Disposition:      resultsv1.ResultsDisposition_RESULTS_DISPOSITION_PUBLISH,
			Score: &resultsv1.ScorePolicy{
				Type:           resultsv1.ScoreType_SCORE_TYPE_NONE,
				Visibility:     resultsv1.ScoreVisibility_SCORE_VISIBILITY_PUBLIC,
				Requirement:    resultsv1.ScoreRequirement_SCORE_REQUIREMENT_OPTIONAL,
				Interpretation: resultsv1.ScoreInterpretation_SCORE_INTERPRETATION_INFORMATIONAL,
			},
			Standings: []*resultsv1.CompetitionResultStanding{
				{
					EntryId:   firstID,
					Standing:  resultsv1.ResultStanding_RESULT_STANDING_PLACED,
					Placement: proto.Int64(1), DisplayOrder: 1,
				},
				{
					EntryId:      secondID,
					Standing:     resultsv1.ResultStanding_RESULT_STANDING_UNPLACED,
					DisplayOrder: 2,
				},
			},
		}),
	)
	if err != nil || saved.Msg.GetDraft().GetRevision() != 1 ||
		saved.Msg.GetDraft().GetReady() {
		t.Fatalf("save Results Draft = %+v, %v", saved, err)
	}
	ready, err := resultsClient.MarkCompetitionResultsReady(
		t.Context(),
		connect.NewRequest(&resultsv1.MarkCompetitionResultsReadyRequest{
			EventId: 1, SessionId: competitionID, CommandId: "review-results-draft",
			ExpectedRevision: 1,
		}),
	)
	if err != nil || !ready.Msg.GetDraft().GetReady() ||
		ready.Msg.GetDraft().GetRevision() != 1 {
		t.Fatalf("mark Results Ready = %+v, %v", ready, err)
	}
	rename := entriesForm(t, administrator, server.address, competitionID, firstID, operationAction("update-entry"))
	rename.Set("command_id", "update-reviewed-results-entry")
	rename.Set("entry_name", "Renamed Result")
	entriesCommand(t, administrator, server.address, competitionID, "update reviewed Results Entry", rename)
	superseded, err := resultsClient.GetCompetitionResultsDraft(
		t.Context(),
		connect.NewRequest(&resultsv1.GetCompetitionResultsDraftRequest{
			EventId: 1, SessionId: competitionID,
		}),
	)
	if err != nil || superseded.Msg.GetDraft().GetRevision() != 2 ||
		superseded.Msg.GetDraft().GetReady() {
		t.Fatalf("superseded Results Draft = %+v, %v", superseded, err)
	}
	noPublic, err := resultsClient.SaveCompetitionResultsDraft(
		t.Context(),
		connect.NewRequest(&resultsv1.SaveCompetitionResultsDraftRequest{
			EventId: 1, SessionId: competitionID, CommandId: "withhold-public-results",
			ExpectedRevision:   2,
			Disposition:        resultsv1.ResultsDisposition_RESULTS_DISPOSITION_NO_PUBLIC_RESULTS,
			NoPublicCrewReason: "Judging could not be completed",
			PublicExplanation:  "No results published.",
			Score: &resultsv1.ScorePolicy{
				Type:           resultsv1.ScoreType_SCORE_TYPE_NONE,
				Visibility:     resultsv1.ScoreVisibility_SCORE_VISIBILITY_PUBLIC,
				Requirement:    resultsv1.ScoreRequirement_SCORE_REQUIREMENT_OPTIONAL,
				Interpretation: resultsv1.ScoreInterpretation_SCORE_INTERPRETATION_INFORMATIONAL,
			},
		}),
	)
	if err != nil || noPublic.Msg.GetDraft().GetRevision() != 3 ||
		noPublic.Msg.GetDraft().GetReady() ||
		noPublic.Msg.GetDraft().GetNoPublicCrewReason() == "" {
		t.Fatalf("save No Public Results revision = %+v, %v", noPublic, err)
	}
	_, staleReadyErr := resultsClient.MarkCompetitionResultsReady(
		t.Context(),
		connect.NewRequest(&resultsv1.MarkCompetitionResultsReadyRequest{
			EventId: 1, SessionId: competitionID, CommandId: "stale-results-review",
			ExpectedRevision: 1,
		}),
	)
	if connect.CodeOf(staleReadyErr) != connect.CodeAborted {
		t.Fatalf("stale Results Ready error = %v, want Aborted", staleReadyErr)
	}
	server.stop(t)
}

func TestCompetitionStartPreflightRequiresFinalPrimaryDelivery(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	entryID := createEntryThroughEntries(t, administrator, server.address, competitionID, "create-preflight-entry", "Ready Project")
	page := competitionEntriesPage(t, administrator, server.address, competitionID)
	readiness := frontendFormFields(frontendForm(t, page.body, operationAction("configure-readiness")))
	if readiness.Has("require_entry_review") || readiness.Get("file_delivery_required") != "true" ||
		readiness.Get("expected_readiness_revision") != "0" {
		t.Fatalf("default Competition readiness = %v, want review off and delivery on at revision 0", readiness)
	}
	if ready, blockers := entriesPreflight(t, page.body); ready || !slices.Equal(blockers, []entriesBlocker{
		{EntryID: entryID, Code: "missing_file_delivery"},
	}) {
		t.Fatalf("default Competition Preflight = ready %t, blockers %+v", ready, blockers)
	}
	// The form names no blocker code; the Session service test of an
	// unready Competition Start holds it.
	unready := sessionOperationForm(t, administrator, server.address, competitionID, operationAction("start-session"))
	unready.Set("command_id", "start-unready-competition")
	refused := postSessionOperation(t, administrator, server.address, sessionOperationsPath, unready)
	if refused.status != http.StatusConflict ||
		!frontendAlertsContain(refused.body, "Competition readiness blocks Session start.") {
		t.Fatalf("unready Competition Start = %d %q", refused.status, frontendAlerts(refused.body))
	}
	if revision := sessionLiveRevision(t, administrator, server.address, competitionID); revision != 0 {
		t.Fatalf("refused Competition Start moved the Session to revision %d", revision)
	}
	uploaded := decodeAttachmentVersion(t, requestMultipart(
		t.Context(), administrator, server.address, "/crew/events/1/attachments",
		map[string]string{
			"target_type": "Entry",
			"target_id":   strconv.FormatInt(entryID, 10),
			"name":        "entry",
			"command_id":  "upload-preflight-entry",
		},
		"entry.zip", "application/zip", []byte("one complete entry"),
	))
	if !uploaded.Primary || uploaded.Final {
		t.Fatalf("sole Attachment Version readiness = %+v", uploaded)
	}
	// The Preflight projects the sole upload as Final and Primary at the
	// next readiness revision without storing it. The page shows only the
	// result; the store test of the Preflight snapshot holds the
	// projected Attachment.
	if ready, blockers := entriesPreflight(t, competitionEntriesPage(t, administrator, server.address, competitionID).body); !ready || len(blockers) != 0 {
		t.Fatalf("ready Competition Preflight = ready %t, blockers %+v", ready, blockers)
	}
	stored := attachmentReadinessForm(t, administrator, server.address, competitionID, entryID, int64(uploaded.ID))
	if stored.Get("primary") != "true" || stored.Has("final") ||
		stored.Get("expected_revision") != strconv.Itoa(uploaded.ReadinessRevision) {
		t.Fatalf("Preflight stored its projection: %v", stored)
	}
	stored.Set("final", "true")
	projected := maps.Clone(stored)
	projected.Set("command_id", "reject-preview-revision")
	projected.Set("expected_revision", strconv.Itoa(uploaded.ReadinessRevision+1))
	if answer := postEntries(t, administrator, server.address, competitionID, projected); answer.status != http.StatusConflict {
		t.Fatalf("persisted Competition Preflight revision = %d %q, want 409", answer.status, frontendAlerts(answer.body))
	}
	startSessionThroughOperations(t, administrator, server.address, competitionID, "start-ready-competition")
	stored.Set("command_id", "reject-pre-start-revision")
	if answer := postEntries(t, administrator, server.address, competitionID, stored); answer.status != http.StatusConflict {
		t.Fatalf("unpersisted Start automation = %d %q, want 409", answer.status, frontendAlerts(answer.body))
	}
	if started := attachmentReadinessForm(t, administrator, server.address, competitionID, entryID, int64(uploaded.ID)); started.Get("final") != "true" ||
		started.Get("primary") != "true" || started.Get("expected_revision") != strconv.Itoa(uploaded.ReadinessRevision+1) {
		t.Fatalf("Start did not store the readiness automation: %v", started)
	}
	server.stop(t)
}

func TestEntryReviewFinalizesSoleUploadAndContentChangeInvalidatesIt(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	requireReadiness := func(step string, review bool, revision int) {
		t.Helper()
		page := competitionEntriesPage(t, administrator, server.address, competitionID)
		form := frontendFormFields(frontendForm(t, page.body, operationAction("configure-readiness")))
		if form.Has("require_entry_review") != review || form.Get("file_delivery_required") != "true" ||
			form.Get("expected_readiness_revision") != strconv.Itoa(revision) {
			t.Fatalf("%s: Competition readiness = %v, want review %t, delivery, revision %d", step, form, review, revision)
		}
	}
	requireBlockers := func(step string, want ...string) {
		t.Helper()
		if got := entriesBlockerCodes(t, administrator, server.address, competitionID); !slices.Equal(got, want) {
			t.Fatalf("%s: Preflight blockers = %v, want %v", step, got, want)
		}
	}
	configureReadinessThroughEntries(t, administrator, server.address, competitionID, "require-entry-review", true, true)
	requireReadiness("configure Competition readiness", true, 1)
	entryID := createEntryThroughEntries(t, administrator, server.address, competitionID, "create-reviewed-entry", "Reviewed Project")
	created := entriesForm(t, administrator, server.address, competitionID, entryID, operationAction("review-entry"))
	uploaded := decodeAttachmentVersion(t, requestMultipart(
		t.Context(), administrator, server.address, "/crew/events/1/attachments",
		map[string]string{
			"target_type": "Entry",
			"target_id":   strconv.FormatInt(entryID, 10),
			"name":        "entry",
			"command_id":  "upload-reviewed-entry",
		},
		"entry.zip", "application/zip", []byte("review me"),
	))
	if !uploaded.Primary || uploaded.Final {
		t.Fatalf("review-gated sole upload = %+v", uploaded)
	}
	configureReadinessThroughEntries(t, administrator, server.address, competitionID, "disable-entry-review", false, true)
	requireReadiness("disable Entry Review", false, 2)
	// With review off, the Preflight projects the sole upload as Final,
	// so no Final Primary blocker remains.
	requireBlockers("review-disabled Preflight automation")
	configureReadinessThroughEntries(t, administrator, server.address, competitionID, "restore-entry-review", true, true)
	requireReadiness("restore Entry Review", true, 3)
	requireBlockers("review-gated Preflight", "unresolved_entry_review", "non_final_primary_attachment")
	created.Set("command_id", "stale-review-after-upload")
	if answer := postEntries(t, administrator, server.address, competitionID, created); answer.status != http.StatusConflict {
		t.Fatalf("stale review after upload = %d %q, want 409", answer.status, frontendAlerts(answer.body))
	}
	review := entriesForm(t, administrator, server.address, competitionID, entryID, operationAction("review-entry"))
	if review.Get("expected_revision") == created.Get("expected_revision") {
		t.Fatalf("upload left the Entry at revision %s", review.Get("expected_revision"))
	}
	review.Set("command_id", "review-entry")
	entriesCommand(t, administrator, server.address, competitionID, "review Entry", review)
	page := competitionEntriesPage(t, administrator, server.address, competitionID)
	if strings.Contains(frontendEntryArticle(t, page.body, int(entryID)), "Review Outdated") {
		t.Fatalf("reviewed Entry is outdated: %q", frontendEntryArticle(t, page.body, int(entryID)))
	}
	requireBlockers("reviewed Entry Preflight")
	change := entriesForm(t, administrator, server.address, competitionID, entryID, operationAction("update-entry"))
	change.Set("command_id", "change-reviewed-entry")
	change.Set("entry_name", "Reviewed Project Revised")
	entriesCommand(t, administrator, server.address, competitionID, "change reviewed Entry", change)
	page = competitionEntriesPage(t, administrator, server.address, competitionID)
	if !strings.Contains(frontendEntryArticle(t, page.body, int(entryID)), "Review Outdated") {
		t.Fatalf("changed Entry kept its review: %q", frontendEntryArticle(t, page.body, int(entryID)))
	}
	requireBlockers("invalidated Entry review Preflight", "unresolved_entry_review", "non_final_primary_attachment")
	server.stop(t)
}

func TestCompetitionPreflightRequiresDispositionAndUnambiguousPrimary(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	entryID := createEntryThroughEntries(t, administrator, server.address, competitionID, "create-primary-entry", "Primary Project")
	requireBlockers := func(step string, want ...string) {
		t.Helper()
		if got := entriesBlockerCodes(t, administrator, server.address, competitionID); !slices.Equal(got, want) {
			t.Fatalf("%s: Preflight blockers = %v, want %v", step, got, want)
		}
	}
	changeDisposition := func(commandID, disposition string) {
		t.Helper()
		values := entriesForm(t, administrator, server.address, competitionID, entryID, operationAction("change-disposition"))
		values.Set("command_id", commandID)
		values.Set("disposition", disposition)
		entriesCommand(t, administrator, server.address, competitionID, "change disposition "+commandID, values)
	}
	changeDisposition("make-primary-entry-pending", "Pending")
	requireBlockers("Pending Entry Preflight", "pending_entry")
	changeDisposition("include-primary-entry", "Included")
	first := decodeAttachmentVersion(t, requestMultipart(
		t.Context(), administrator, server.address, "/crew/events/1/attachments",
		map[string]string{
			"target_type": "Entry",
			"target_id":   strconv.FormatInt(entryID, 10),
			"name":        "entry",
			"command_id":  "upload-primary-v1",
		},
		"entry-v1.zip", "application/zip", []byte("first"),
	))
	second := decodeAttachmentVersion(t, requestMultipart(
		t.Context(), administrator, server.address, "/crew/events/1/attachments",
		map[string]string{
			"target_type": "Entry",
			"target_id":   strconv.FormatInt(entryID, 10),
			"name":        "entry",
			"command_id":  "upload-primary-v2",
		},
		"entry-v2.zip", "application/zip", []byte("second"),
	))
	if !first.Primary || first.Final || second.Primary || second.Final {
		t.Fatalf("two uploaded versions = %+v then %+v", first, second)
	}
	readiness := func(version attachmentVersionResponse) (final, primary bool) {
		t.Helper()
		form := attachmentReadinessForm(t, administrator, server.address, competitionID, entryID, int64(version.ID))
		return form.Get("final") == "true", form.Get("primary") == "true"
	}
	setAttachmentReadiness(t, administrator, server.address, competitionID, entryID, int64(first.ID), "clear-primary-v1", true, false)
	cleared := attachmentReadinessForm(t, administrator, server.address, competitionID, entryID, int64(first.ID))
	// The sole Final Version is projected as Primary, so nothing blocks;
	// the store test of the Preflight snapshot holds the projection. The
	// Preflight does not store it.
	requireBlockers("sole Final candidate Preflight")
	if after := attachmentReadinessForm(t, administrator, server.address, competitionID, entryID, int64(first.ID)); after.Has("primary") ||
		after.Get("expected_revision") != cleared.Get("expected_revision") {
		t.Fatalf("Preflight stored its Primary projection: %v, then %v", cleared, after)
	}
	setAttachmentReadiness(t, administrator, server.address, competitionID, entryID, int64(first.ID), "clear-primary-v1-again", true, false)
	setAttachmentReadiness(t, administrator, server.address, competitionID, entryID, int64(second.ID), "finalize-v2", true, false)
	if final, _ := readiness(second); !final {
		t.Fatal("finalize second version left it non-Final")
	}
	requireBlockers("ambiguous Primary Preflight", "ambiguous_primary_attachment")
	setAttachmentReadiness(t, administrator, server.address, competitionID, entryID, int64(second.ID), "select-v2-primary", true, true)
	if _, primary := readiness(second); !primary {
		t.Fatal("select second Primary left it not Primary")
	}
	requireBlockers("multiple Final Versions with one Primary")
	setAttachmentReadiness(t, administrator, server.address, competitionID, entryID, int64(second.ID), "make-primary-non-final", false, true)
	if final, _ := readiness(second); final {
		t.Fatal("make Primary non-Final left it Final")
	}
	requireBlockers("non-Final Primary Preflight", "non_final_primary_attachment")
	if _, primary := readiness(first); primary {
		t.Fatal("first Attachment remained Primary after explicit clear")
	}
	server.stop(t)
}

func TestCompetitionEntryOrderPreviewIsDeterministicByDefault(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	var entryIDs []int64
	for index, name := range []string{"Alpha", "Bravo", "Charlie"} {
		entryIDs = append(entryIDs, createEntryThroughEntries(
			t, administrator, server.address, competitionID, fmt.Sprintf("create-ordered-entry-%d", index), name,
		))
	}
	client := connectClient(competitionv1connect.NewCompetitionServiceClient, administrator, server.address)
	first, err := client.PreviewEntryOrder(t.Context(), connect.NewRequest(
		&competitionv1.PreviewEntryOrderRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil {
		t.Fatalf("preview default Entry Order: %v", err)
	}
	second, err := client.PreviewEntryOrder(t.Context(), connect.NewRequest(
		&competitionv1.PreviewEntryOrderRequest{EventId: 1, SessionId: competitionID},
	))
	order := first.Msg.GetEntryOrder()
	if err != nil ||
		order.GetPolicy() != competitionv1.EntryOrderPolicy_ENTRY_ORDER_POLICY_DETERMINISTIC_SHUFFLE ||
		order.GetSeed() <= 0 || order.GetRevision() != 0 || order.GetLocked() ||
		!sameInt64Set(order.GetEntryIds(), entryIDs) ||
		!slices.Equal(order.GetEntryIds(), second.Msg.GetEntryOrder().GetEntryIds()) ||
		first.Msg.GetFingerprint() == "" ||
		first.Msg.GetFingerprint() != second.Msg.GetFingerprint() {
		t.Fatalf("default deterministic Entry Order = %+v then %+v, %v", first, second, err)
	}
	page := competitionEntriesPage(t, administrator, server.address, competitionID)
	stored := frontendFormFields(frontendForm(t, page.body, operationAction("configure-order")))
	if policy, ids := entriesOrder(t, page.body); policy != "Deterministic Shuffle" ||
		stored.Get("order_seed") != strconv.FormatInt(order.GetSeed(), 10) ||
		stored.Get("expected_order_revision") != "0" || !slices.Equal(ids, order.GetEntryIds()) {
		t.Fatalf("stored default Entry Order = %s %v, form %v", policy, ids, stored)
	}
	server.stop(t)
}

func TestCrewConfiguresCompetitionEntryOrder(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	var submissionIDs []int64
	for index, name := range []string{"Alpha", "Bravo", "Charlie"} {
		submissionIDs = append(submissionIDs, createEntryThroughEntries(
			t, administrator, server.address, competitionID, fmt.Sprintf("create-configured-order-entry-%d", index), name,
		))
	}
	orderForm := func(commandID, policy string, seed int64, manual []int64) url.Values {
		t.Helper()
		values := entriesForm(t, administrator, server.address, competitionID, 0, operationAction("configure-order"))
		values.Set("command_id", commandID)
		values.Set("order_policy", policy)
		values.Set("order_seed", strconv.FormatInt(seed, 10))
		values.Del("manual_entry_ids")
		for _, id := range manual {
			values.Add("manual_entry_ids", strconv.FormatInt(id, 10))
		}
		return values
	}
	configureOrder := func(commandID, policy string, seed int64, manual []int64) {
		t.Helper()
		entriesCommand(t, administrator, server.address, competitionID, "configure Entry order "+commandID,
			orderForm(commandID, policy, seed, manual))
	}
	storedOrder := func(step string, revision int) (string, int64, []int64) {
		t.Helper()
		page := competitionEntriesPage(t, administrator, server.address, competitionID)
		form := frontendFormFields(frontendForm(t, page.body, operationAction("configure-order")))
		if form.Get("expected_order_revision") != strconv.Itoa(revision) {
			t.Fatalf("%s: Entry Order revision = %s, want %d", step, form.Get("expected_order_revision"), revision)
		}
		seed, err := strconv.ParseInt(form.Get("order_seed"), 10, 64)
		if err != nil {
			t.Fatalf("%s: parse Entry Order seed %q: %v", step, form.Get("order_seed"), err)
		}
		policy, ids := entriesOrder(t, page.body)
		return policy, seed, ids
	}
	configureOrder("use-submission-order", "SubmissionOrder", 0, nil)
	if policy, _, ids := storedOrder("configure Submission Order", 1); policy != "Submission Order" ||
		!slices.Equal(ids, submissionIDs) {
		t.Fatalf("configure Submission Order = %s %v", policy, ids)
	}
	manualIDs := []int64{submissionIDs[2], submissionIDs[0], submissionIDs[1]}
	configureOrder("use-manual-order", "ManualOrder", 0, manualIDs)
	if policy, _, ids := storedOrder("configure Manual Order", 2); policy != "Manual Order" ||
		!slices.Equal(ids, manualIDs) {
		t.Fatalf("configure Manual Order = %s %v", policy, ids)
	}
	configureOrder("use-seeded-order", "DeterministicShuffle", 4242, nil)
	if policy, seed, ids := storedOrder("configure Deterministic Shuffle", 3); policy != "Deterministic Shuffle" ||
		seed != 4242 || !sameInt64Set(ids, submissionIDs) {
		t.Fatalf("configure Deterministic Shuffle = %s seed %d %v", policy, seed, ids)
	}
	configureOrder("restore-manual-order", "ManualOrder", 4242, manualIDs)
	client := connectClient(competitionv1connect.NewCompetitionServiceClient, administrator, server.address)
	preview, err := client.PreviewEntryOrder(t.Context(), connect.NewRequest(
		&competitionv1.PreviewEntryOrderRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil || !slices.Equal(preview.Msg.GetEntryOrder().GetEntryIds(), manualIDs) {
		t.Fatalf("preview Manual Order = %+v, %v", preview, err)
	}
	configureReadinessThroughEntries(t, administrator, server.address, competitionID, "disable-order-test-delivery", false, false)
	startSessionThroughOperations(t, administrator, server.address, competitionID, "start-ordered-competition")
	liveConfigure := postEntries(t, administrator, server.address, competitionID,
		orderForm("rewrite-live-order", "SubmissionOrder", 0, nil))
	if liveConfigure.status != http.StatusUnprocessableEntity ||
		!frontendAlertsContain(liveConfigure.body, "The Entry cannot take that transition.") {
		t.Fatalf("live Entry Order configuration = %d %q, want 422", liveConfigure.status, frontendAlerts(liveConfigure.body))
	}
	if policy, _, ids := storedOrder("refused live Entry Order", 4); policy != "Manual Order" || !slices.Equal(ids, manualIDs) {
		t.Fatalf("refused live Entry Order changed it to %s %v", policy, ids)
	}
	dataDir, bin := server.dataDir, server.bin
	server.stop(t)
	restarted := startBeamers(t, bin, dataDir)
	client = connectClient(competitionv1connect.NewCompetitionServiceClient, administrator, restarted.address)
	restored, err := client.PreviewEntryOrder(t.Context(), connect.NewRequest(
		&competitionv1.PreviewEntryOrderRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil || restored.Msg.GetEntryOrder().GetLocked() ||
		!slices.Equal(restored.Msg.GetEntryOrder().GetEntryIds(), manualIDs) {
		t.Fatalf("restored Entry Order = %+v, %v", restored, err)
	}
	audit := get(t, administrator, restarted.address, "/admin/audit")
	auditBody, readErr := io.ReadAll(audit.Body)
	closeErr := audit.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read Entry Order Audit history: %v", err)
	}
	if !bytes.Contains(auditBody, []byte("ConfigureCompetitionEntryOrder")) {
		t.Fatalf("Entry Order commands missing from Audit history: %s", auditBody)
	}
	restarted.stop(t)
}

func TestControlOwnerTakesCompetitionEntryToDurableProgramOutput(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	displayClient := enrollAndAssignGroupedDisplay(
		t, administrator, server, "Competition Display", "competition-output",
		[]string{"program"},
	)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	entryID := createEntryThroughEntries(t, administrator, server.address, competitionID, "create-program-entry", "Aurora")
	configureReadinessThroughEntries(t, administrator, server.address, competitionID, "disable-program-file-delivery", false, false)
	competitionClient := connectClient(competitionv1connect.NewCompetitionServiceClient, administrator, server.address)
	startSessionThroughOperations(t, administrator, server.address, competitionID, "start-program-competition")
	order, err := competitionClient.PreviewEntryOrder(t.Context(), connect.NewRequest(
		&competitionv1.PreviewEntryOrderRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil {
		t.Fatalf("preview Program Entry Order: %v", err)
	}
	programClient := connectClient(programv1connect.NewProgramControlServiceClient, administrator, server.address)
	claimed, err := programClient.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:    programv1.ControlAction_CONTROL_ACTION_CLAIM,
			CommandId: "claim-program-control",
		},
	))
	if err != nil || claimed.Msg.GetChannel().GetControlOwner().GetAccountId() != 1 ||
		claimed.Msg.GetChannel().GetPrevious() != nil ||
		claimed.Msg.GetChannel().GetCurrent() != nil ||
		claimed.Msg.GetChannel().GetNext().GetKind() !=
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_UPCOMING ||
		claimed.Msg.GetChannel().GetPreview().GetKind() !=
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_UPCOMING ||
		claimed.Msg.GetChannel().GetProgramOutput().GetKind() !=
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_STANDBY {
		t.Fatalf("claim Program Channel = %+v, %v", claimed, err)
	}
	controlView := get(
		t, administrator, server.address,
		fmt.Sprintf("/crew/program/%d?event_id=1", competitionID),
	)
	controlViewBody, readErr := io.ReadAll(controlView.Body)
	closeErr := controlView.Body.Close()
	if err = errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read Program control View: %v", err)
	}
	for _, want := range []string{
		"Previous", "Current", "Next", "Preview", "Program Output",
		"Consuming Displays", "Take Preview", "Defer current Entry",
		"Back to Program Output and Overrides",
	} {
		if !bytes.Contains(controlViewBody, []byte(want)) {
			t.Fatalf("Program control View missing %q: %s", want, controlViewBody)
		}
	}
	openAndCloseProgramStream(t, administrator, server.address, competitionID)
	var presence *programv1.ProgramChannel
	for range 50 {
		current, currentErr := programClient.GetProgramChannel(t.Context(), connect.NewRequest(
			&programv1.GetProgramChannelRequest{EventId: 1, SessionId: competitionID},
		))
		if currentErr != nil {
			t.Fatalf("read disconnected Program owner: %v", currentErr)
		}
		presence = current.Msg.GetChannel()
		if !presence.GetControlOwner().GetConnected() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if presence.GetControlOwner().GetConnected() {
		t.Fatalf("closed control stream retained connected owner: %+v", presence)
	}
	entryItem := &programv1.ProgramItem{
		Kind:    programv1.ProgramItemKind_PROGRAM_ITEM_KIND_ENTRY,
		EntryId: entryID,
	}
	if len(claimed.Msg.GetChannel().GetItems()) != 5 {
		t.Fatalf("Competition Program Items = %+v", claimed.Msg.GetChannel().GetItems())
	}
	controlRevision := presence.GetControlStateRevision()
	for index, item := range claimed.Msg.GetChannel().GetItems() {
		previewed, previewErr := programClient.SelectPreview(t.Context(), connect.NewRequest(
			&programv1.SelectPreviewRequest{
				EventId: 1, SessionId: competitionID, Item: item,
				CommandId:                    fmt.Sprintf("preview-program-item-%d", index),
				ExpectedControlStateRevision: controlRevision,
			},
		))
		if previewErr != nil ||
			previewed.Msg.GetChannel().GetPreview().GetKind() != item.GetKind() ||
			previewed.Msg.GetChannel().GetProgramOutput().GetKind() !=
				programv1.ProgramItemKind_PROGRAM_ITEM_KIND_STANDBY {
			t.Fatalf("select %s Preview = %+v, %v", item.GetKind(), previewed, previewErr)
		}
		controlRevision = previewed.Msg.GetChannel().GetControlStateRevision()
	}
	selected, err := programClient.SelectPreview(t.Context(), connect.NewRequest(
		&programv1.SelectPreviewRequest{
			EventId: 1, SessionId: competitionID, Item: entryItem,
			CommandId:                    "select-entry-program-preview",
			ExpectedControlStateRevision: controlRevision,
		},
	))
	if err != nil ||
		selected.Msg.GetChannel().GetPreview().GetEntryId() != entryItem.GetEntryId() ||
		selected.Msg.GetChannel().GetProgramOutput().GetKind() !=
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_STANDBY {
		t.Fatalf("select Program Preview = %+v, %v", selected, err)
	}
	offline, err := programClient.GetProgramChannel(t.Context(), connect.NewRequest(
		&programv1.GetProgramChannelRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil || len(offline.Msg.GetChannel().GetConsumingDisplays()) != 1 ||
		offline.Msg.GetChannel().GetConsumingDisplays()[0].GetDeliveryState() != "offline" {
		t.Fatalf("offline consuming Display = %+v, %v", offline, err)
	}
	acknowledgeDisplaySnapshot(
		t, displayClient, server.address, readDisplaySnapshot(t, displayClient, server.address),
	)
	applied, err := programClient.GetProgramChannel(t.Context(), connect.NewRequest(
		&programv1.GetProgramChannelRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil ||
		applied.Msg.GetChannel().GetConsumingDisplays()[0].GetDeliveryState() != "applied" {
		t.Fatalf("applied consuming Display = %+v, %v", applied, err)
	}
	operator := provisionOperatorWithScopes(t, administrator, server, []int{1}, []string{"program"})
	observer := provisionObserver(t, administrator, server)
	operatorProgram := connectClient(programv1connect.NewProgramControlServiceClient, operator, server.address)
	observerProgram := connectClient(programv1connect.NewProgramControlServiceClient, observer, server.address)
	unauthorizedCommands := []func() error{
		func() error {
			_, commandErr := observerProgram.ChangeControl(t.Context(), connect.NewRequest(
				&programv1.ChangeControlRequest{
					EventId: 1, SessionId: competitionID,
					Action:                       programv1.ControlAction_CONTROL_ACTION_CLAIM,
					CommandId:                    "reject-observer-program-control",
					ExpectedControlStateRevision: selected.Msg.GetChannel().GetControlStateRevision(),
				},
			))
			return commandErr
		},
		func() error {
			_, commandErr := observerProgram.SelectPreview(t.Context(), connect.NewRequest(
				&programv1.SelectPreviewRequest{
					EventId: 1, SessionId: competitionID, Item: entryItem,
					CommandId:                    "reject-observer-program-preview",
					ExpectedControlStateRevision: selected.Msg.GetChannel().GetControlStateRevision(),
				},
			))
			return commandErr
		},
		func() error {
			_, commandErr := observerProgram.Take(t.Context(), connect.NewRequest(
				&programv1.TakeRequest{
					EventId: 1, SessionId: competitionID,
					CommandId:                 "reject-observer-program-take",
					ExpectedLiveStateRevision: 0, Preview: entryItem,
					ExpectedControlStateRevision: selected.Msg.GetChannel().GetControlStateRevision(),
				},
			))
			return commandErr
		},
	}
	for _, unauthorizedCommand := range unauthorizedCommands {
		if commandErr := unauthorizedCommand(); connect.CodeOf(commandErr) != connect.CodePermissionDenied {
			t.Fatalf("unauthorized Program command = %v, want PermissionDenied", commandErr)
		}
	}
	_, ownedErr := operatorProgram.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:                       programv1.ControlAction_CONTROL_ACTION_CLAIM,
			CommandId:                    "reject-second-program-owner",
			ExpectedControlStateRevision: selected.Msg.GetChannel().GetControlStateRevision(),
		},
	))
	if connect.CodeOf(ownedErr) != connect.CodeFailedPrecondition {
		t.Fatalf("second Program owner claim = %v", ownedErr)
	}
	requested, err := operatorProgram.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:                       programv1.ControlAction_CONTROL_ACTION_REQUEST_HANDOVER,
			CommandId:                    "request-program-handover",
			ExpectedControlStateRevision: selected.Msg.GetChannel().GetControlStateRevision(),
		},
	))
	if err != nil {
		t.Fatalf("request Program handover: %v", err)
	}
	openAndCloseProgramStream(t, operator, server.address, competitionID)
	requesterPresence := requested.Msg.GetChannel()
	for range 50 {
		current, currentErr := programClient.GetProgramChannel(t.Context(), connect.NewRequest(
			&programv1.GetProgramChannelRequest{EventId: 1, SessionId: competitionID},
		))
		if currentErr != nil {
			t.Fatalf("read disconnected Program requester: %v", currentErr)
		}
		requesterPresence = current.Msg.GetChannel()
		if !requesterPresence.GetHandoverRequester().GetConnected() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if requesterPresence.GetHandoverRequester().GetConnected() {
		t.Fatalf("closed control stream retained connected requester: %+v", requesterPresence)
	}
	_, staleHandoverErr := programClient.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:                       programv1.ControlAction_CONTROL_ACTION_HANDOVER,
			CommandId:                    "reject-stale-program-handover",
			ExpectedControlStateRevision: selected.Msg.GetChannel().GetControlStateRevision(),
		},
	))
	if connect.CodeOf(staleHandoverErr) != connect.CodeAborted {
		t.Fatalf("stale Program handover = %v, want Aborted", staleHandoverErr)
	}
	handed, err := programClient.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:                       programv1.ControlAction_CONTROL_ACTION_HANDOVER,
			CommandId:                    "hand-over-program-control",
			ExpectedControlStateRevision: requesterPresence.GetControlStateRevision(),
		},
	))
	if err != nil || handed.Msg.GetChannel().GetControlOwner().GetAccountId() != 2 ||
		handed.Msg.GetChannel().GetControlOwner().GetConnected() {
		t.Fatalf("hand over Program Channel = %+v, %v", handed, err)
	}
	takeRequest := &programv1.TakeRequest{
		EventId: 1, SessionId: competitionID, CommandId: "take-aurora-program-slide",
		ExpectedLiveStateRevision: 0, Preview: entryItem,
		ExpectedEntryOrderRevision:   order.Msg.GetEntryOrder().GetRevision(),
		EntryOrderFingerprint:        order.Msg.GetFingerprint(),
		ExpectedControlStateRevision: handed.Msg.GetChannel().GetControlStateRevision(),
	}
	staleOrderRequest := &programv1.TakeRequest{
		EventId: 1, SessionId: competitionID,
		CommandId:                    "reject-stale-entry-order-program-take",
		ExpectedLiveStateRevision:    takeRequest.GetExpectedLiveStateRevision(),
		Preview:                      entryItem,
		ExpectedEntryOrderRevision:   takeRequest.GetExpectedEntryOrderRevision() + 1,
		EntryOrderFingerprint:        takeRequest.GetEntryOrderFingerprint(),
		ExpectedControlStateRevision: takeRequest.GetExpectedControlStateRevision(),
	}
	_, staleOrderErr := operatorProgram.Take(t.Context(), connect.NewRequest(staleOrderRequest))
	if connect.CodeOf(staleOrderErr) != connect.CodeAborted {
		t.Fatalf("stale Entry Order Program Take = %v, want Aborted", staleOrderErr)
	}
	taken, err := operatorProgram.Take(t.Context(), connect.NewRequest(takeRequest))
	if err != nil || taken.Msg.GetChannel().GetLiveStateRevision() != 1 ||
		taken.Msg.GetChannel().GetProgramOutput().GetEntryId() != entryItem.GetEntryId() ||
		taken.Msg.GetChannel().GetConsumingDisplays()[0].GetDeliveryState() != "lagging" {
		t.Fatalf("Take Program Output = %+v, %v", taken, err)
	}
	retried, err := operatorProgram.Take(t.Context(), connect.NewRequest(takeRequest))
	if err != nil || retried.Msg.GetChannel().GetLiveStateRevision() != 1 {
		t.Fatalf("retry Take Program Output = %+v, %v", retried, err)
	}
	replayedPreview, err := programClient.SelectPreview(t.Context(), connect.NewRequest(
		&programv1.SelectPreviewRequest{
			EventId: 1, SessionId: competitionID, Item: entryItem,
			CommandId:                    "select-entry-program-preview",
			ExpectedControlStateRevision: controlRevision,
		},
	))
	if err != nil ||
		replayedPreview.Msg.GetChannel().GetControlStateRevision() !=
			selected.Msg.GetChannel().GetControlStateRevision() ||
		replayedPreview.Msg.GetChannel().GetPreview().GetEntryId() != entryItem.GetEntryId() {
		t.Fatalf("replay original Program Preview outcome = %+v, %v", replayedPreview, err)
	}
	_, staleTakeErr := operatorProgram.Take(t.Context(), connect.NewRequest(
		&programv1.TakeRequest{
			EventId: 1, SessionId: competitionID, CommandId: "reject-stale-program-take",
			ExpectedLiveStateRevision: 0, Preview: claimed.Msg.GetChannel().GetNext(),
			ExpectedControlStateRevision: taken.Msg.GetChannel().GetControlStateRevision(),
		},
	))
	if connect.CodeOf(staleTakeErr) != connect.CodeAborted {
		t.Fatalf("stale Program Take = %v, want Aborted", staleTakeErr)
	}
	displaySnapshot := readDisplaySnapshot(t, displayClient, server.address)
	if displaySnapshot.ProgramOutput.Title != "Aurora" ||
		displaySnapshot.ProgramOutputRevision != "1" {
		t.Fatalf("Display Program Output = %+v", displaySnapshot)
	}
	acknowledgeDisplaySnapshot(t, displayClient, server.address, displaySnapshot)
	appliedOutput, err := operatorProgram.GetProgramChannel(t.Context(), connect.NewRequest(
		&programv1.GetProgramChannelRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil ||
		appliedOutput.Msg.GetChannel().GetConsumingDisplays()[0].GetDeliveryState() != "applied" {
		t.Fatalf("applied Program Output Display = %+v, %v", appliedOutput, err)
	}
	disconnected, err := operatorProgram.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:                       programv1.ControlAction_CONTROL_ACTION_DISCONNECT,
			CommandId:                    "disconnect-program-owner",
			ExpectedControlStateRevision: taken.Msg.GetChannel().GetControlStateRevision(),
		},
	))
	if err != nil || disconnected.Msg.GetChannel().GetControlOwner().GetConnected() {
		t.Fatalf("disconnect Program owner = %+v, %v", disconnected, err)
	}
	replayedHandover, err := programClient.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:                       programv1.ControlAction_CONTROL_ACTION_HANDOVER,
			CommandId:                    "hand-over-program-control",
			ExpectedControlStateRevision: requesterPresence.GetControlStateRevision(),
		},
	))
	if err != nil ||
		replayedHandover.Msg.GetChannel().GetControlStateRevision() !=
			handed.Msg.GetChannel().GetControlStateRevision() ||
		replayedHandover.Msg.GetChannel().GetControlOwner().GetAccountId() != 2 {
		t.Fatalf("replay original Program handover outcome = %+v, %v", replayedHandover, err)
	}
	replayedTake, err := operatorProgram.Take(t.Context(), connect.NewRequest(takeRequest))
	if err != nil ||
		replayedTake.Msg.GetChannel().GetControlStateRevision() !=
			taken.Msg.GetChannel().GetControlStateRevision() ||
		replayedTake.Msg.GetChannel().GetProgramOutput().GetEntryId() != entryItem.GetEntryId() {
		t.Fatalf("replay original Program Take outcome = %+v, %v", replayedTake, err)
	}
	_, unconfirmedErr := programClient.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:                       programv1.ControlAction_CONTROL_ACTION_TAKEOVER,
			CommandId:                    "reject-unconfirmed-program-takeover",
			ExpectedControlStateRevision: disconnected.Msg.GetChannel().GetControlStateRevision(),
		},
	))
	if connect.CodeOf(unconfirmedErr) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfirmed Program takeover = %v", unconfirmedErr)
	}
	if _, err = programClient.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action: programv1.ControlAction_CONTROL_ACTION_TAKEOVER, Confirmed: true,
			CommandId:                    "confirm-program-takeover",
			ExpectedControlStateRevision: disconnected.Msg.GetChannel().GetControlStateRevision(),
		},
	)); err != nil {
		t.Fatalf("confirmed Program takeover: %v", err)
	}
	dataDir, bin := server.dataDir, server.bin
	server.stop(t)
	restarted := startBeamers(t, bin, dataDir)
	programClient = connectClient(programv1connect.NewProgramControlServiceClient, administrator, restarted.address)
	restored, err := programClient.GetProgramChannel(t.Context(), connect.NewRequest(
		&programv1.GetProgramChannelRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil || restored.Msg.GetChannel().GetControlOwner() != nil ||
		restored.Msg.GetChannel().GetProgramOutput().GetEntryId() != entryItem.GetEntryId() ||
		restored.Msg.GetChannel().GetPreview().GetKind() !=
			programv1.ProgramItemKind_PROGRAM_ITEM_KIND_UPCOMING {
		t.Fatalf("restored Program Channel = %+v, %v", restored, err)
	}
	restoredDisplay := readDisplaySnapshot(t, displayClient, restarted.address)
	if restoredDisplay.ProgramOutput.Title != "Aurora" ||
		restoredDisplay.ProgramOutputRevision != "1" {
		t.Fatalf("restored Display Program Output = %+v", restoredDisplay)
	}
	audit := get(t, administrator, restarted.address, "/admin/audit")
	auditBody, readErr := io.ReadAll(audit.Body)
	closeErr = audit.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read Program Output Audit: %v", err)
	}
	if bytes.Count(auditBody, []byte(`"action":"TakeProgramOutput"`)) != 4 {
		t.Fatalf("Program Output Audit entries = %s", auditBody)
	}
	if !bytes.Contains(auditBody, []byte("ChangeProgramControlTakeover")) ||
		!bytes.Contains(auditBody, []byte("program_takeover_confirmation_required")) ||
		!bytes.Contains(auditBody, []byte("program_revision_conflict")) ||
		!bytes.Contains(auditBody, []byte("program_control_revision_conflict")) ||
		!bytes.Contains(auditBody, []byte("competition_entry_order_revision_conflict")) ||
		bytes.Count(auditBody, []byte("program_operator_required")) != 3 {
		t.Fatalf("Program takeover Audit evidence missing: %s", auditBody)
	}
	restarted.stop(t)
}

func TestControlOwnerDefersCompetitionEntry(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	prepareActiveSchedule(t, administrator, server)
	competitionID, _ := addCompetitionSession(t, administrator, server)
	for index, name := range []string{"Aurora", "Beacon"} {
		createEntryThroughEntries(t, administrator, server.address, competitionID, fmt.Sprintf("create-defer-entry-%d", index), name)
	}
	configureReadinessThroughEntries(t, administrator, server.address, competitionID, "disable-defer-file-delivery", false, false)
	competitionClient := connectClient(competitionv1connect.NewCompetitionServiceClient, administrator, server.address)
	startSessionThroughOperations(t, administrator, server.address, competitionID, "start-defer-competition")
	order, err := competitionClient.PreviewEntryOrder(t.Context(), connect.NewRequest(
		&competitionv1.PreviewEntryOrderRequest{EventId: 1, SessionId: competitionID},
	))
	if err != nil {
		t.Fatalf("preview defer Entry Order: %v", err)
	}
	orderedIDs := order.Msg.GetEntryOrder().GetEntryIds()
	deferredEntryID := orderedIDs[0]
	deferredEntryRevision := entryRevision(t, administrator, server.address, competitionID, deferredEntryID)
	programClient := connectClient(programv1connect.NewProgramControlServiceClient, administrator, server.address)
	claimed, err := programClient.ChangeControl(t.Context(), connect.NewRequest(
		&programv1.ChangeControlRequest{
			EventId: 1, SessionId: competitionID,
			Action:    programv1.ControlAction_CONTROL_ACTION_CLAIM,
			CommandId: "claim-defer-control",
		},
	))
	if err != nil {
		t.Fatalf("claim defer control: %v", err)
	}
	channel := claimed.Msg.GetChannel()
	for _, commandID := range []string{"take-defer-upcoming", "take-defer-starting"} {
		taken, takeErr := programClient.Take(t.Context(), connect.NewRequest(
			&programv1.TakeRequest{
				EventId: 1, SessionId: competitionID, CommandId: commandID,
				ExpectedLiveStateRevision:    channel.GetLiveStateRevision(),
				ExpectedControlStateRevision: channel.GetControlStateRevision(),
				Preview:                      channel.GetPreview(),
			},
		))
		if takeErr != nil {
			t.Fatalf("advance to first defer Entry: %v", takeErr)
		}
		channel = taken.Msg.GetChannel()
	}
	if channel.GetNext().GetEntryId() != orderedIDs[0] {
		t.Fatalf("canonical defer Next = %+v", channel.GetNext())
	}
	operator := provisionOperator(t, administrator, server)
	operatorProgram := connectClient(programv1connect.NewProgramControlServiceClient, operator, server.address)
	deferRequest := &programv1.DeferEntryRequest{
		EventId: 1, SessionId: competitionID, EntryId: deferredEntryID,
		CommandId: "defer-first-entry", ExpectedEntryRevision: deferredEntryRevision,
		ExpectedProgramRevision:      channel.GetLiveStateRevision(),
		ExpectedControlStateRevision: channel.GetControlStateRevision(),
	}
	if _, err = operatorProgram.DeferEntry(
		t.Context(), connect.NewRequest(deferRequest),
	); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("non-owner Defer = %v, want PermissionDenied", err)
	}
	deferRequest.CommandId = "defer-first-entry-as-owner"
	deferred, err := programClient.DeferEntry(t.Context(), connect.NewRequest(deferRequest))
	if err != nil {
		t.Fatalf("owner Defer Entry: %v", err)
	}
	channel = deferred.Msg.GetChannel()
	if channel.GetCurrent().GetEntryId() != orderedIDs[0] ||
		channel.GetNext().GetEntryId() != orderedIDs[1] ||
		channel.GetPreview().GetEntryId() != orderedIDs[1] ||
		channel.GetControlStateRevision() != deferRequest.GetExpectedControlStateRevision()+1 {
		t.Fatalf("deferred Program Channel = %+v", channel)
	}
	var retries []*programv1.ProgramItem
	for _, item := range channel.GetItems() {
		if item.GetRetry() {
			retries = append(retries, item)
		}
	}
	if len(retries) != 1 || retries[0].GetEntryId() != orderedIDs[0] {
		t.Fatalf("defer retry queue = %+v", retries)
	}
	server.stop(t)
}

func sameInt64Set(left, right []int64) bool {
	if len(left) != len(right) {
		return false
	}
	left = slices.Clone(left)
	right = slices.Clone(right)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}
