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
	liveRevision := sessionLiveRevision(t, administrator, server.address, competitionID)
	forecastEnd := sessionForecastEnd(t, administrator, server.address, competitionID)
	preview := previewAdjustTargetThroughOperations(t, administrator, server.address, competitionID, "5m", false)
	reschedule := timingConfirmation(t, preview, "adjust-target", "reschedule-competition")
	reschedule.Set("confirmed", "true")
	reschedule.Set("hard_boundary_confirmed", "true")
	postFrontendCommand(t, administrator, server.address, sessionOperationsPath, "reschedule Competition", reschedule)
	// The reschedule must commit, so the Deadline and the Entry history
	// below are checked against a moved Competition.
	if revision, end := sessionLiveRevision(t, administrator, server.address, competitionID),
		sessionForecastEnd(t, administrator, server.address, competitionID); revision != liveRevision+1 ||
		!end.Equal(forecastEnd.Add(5*time.Minute)) {
		t.Fatalf("rescheduled Competition = revision %d, Forecast End %s; want %d and %s",
			revision, end, liveRevision+1, forecastEnd.Add(5*time.Minute))
	}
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
	initial := resultsDraftState(t, administrator, server.address, competitionID)
	if initial.revision != "0" || initial.ready || initial.disposition != "Pending" {
		t.Fatalf("initial Results Draft = %+v, want revision 0 Pending and not Ready", initial)
	}
	save := resultsDraftForm(t, administrator, server.address, competitionID)
	save.Set("command_id", "save-results-draft")
	save.Set("disposition", "Publish")
	save.Set("score_type", "None")
	save.Set("score_visibility", "Public")
	save.Set("score_requirement", "Optional")
	save.Set("score_interpretation", "Informational")
	save["standing_entry_id"] = []string{strconv.FormatInt(firstID, 10), strconv.FormatInt(secondID, 10)}
	save["standing"] = []string{"Placed", "Unplaced"}
	save["placement"] = []string{"1", ""}
	save["display_order"] = []string{"1", "2"}
	save["score"] = []string{"", ""}
	postFrontendCommand(t, administrator, server.address, resultsPagePath, "save Results Draft", save)
	if saved := resultsDraftState(t, administrator, server.address, competitionID); saved.revision != "1" ||
		saved.ready || saved.disposition != "Publish" {
		t.Fatalf("saved Results Draft = %+v, want revision 1 Publish and not Ready", saved)
	}
	postFrontendCommand(t, administrator, server.address, resultsPagePath, "mark Results Ready",
		resultsReadyValues(t, administrator, server.address, competitionID, "review-results-draft", "1"))
	if ready := resultsDraftState(t, administrator, server.address, competitionID); ready.revision != "1" || !ready.ready {
		t.Fatalf("Ready Results Draft = %+v, want revision 1 and Ready", ready)
	}
	rename := entriesForm(t, administrator, server.address, competitionID, firstID, operationAction("update-entry"))
	rename.Set("command_id", "update-reviewed-results-entry")
	rename.Set("entry_name", "Renamed Result")
	entriesCommand(t, administrator, server.address, competitionID, "update reviewed Results Entry", rename)
	if superseded := resultsDraftState(t, administrator, server.address, competitionID); superseded.revision != "2" ||
		superseded.ready {
		t.Fatalf("superseded Results Draft = %+v, want revision 2 and not Ready", superseded)
	}
	withhold := resultsDraftForm(t, administrator, server.address, competitionID)
	withhold.Set("command_id", "withhold-public-results")
	withhold.Set("disposition", "NoPublicResults")
	withhold.Set("no_public_reason", "Judging could not be completed")
	withhold.Set("public_explanation", "No results published.")
	withhold.Set("score_type", "None")
	withhold.Set("score_visibility", "Public")
	withhold.Set("score_requirement", "Optional")
	withhold.Set("score_interpretation", "Informational")
	for _, field := range []string{"standing_entry_id", "standing", "placement", "display_order", "score"} {
		withhold.Del(field)
	}
	postFrontendCommand(t, administrator, server.address, resultsPagePath, "save No Public Results", withhold)
	if noPublic := resultsDraftState(t, administrator, server.address, competitionID); noPublic.revision != "3" ||
		noPublic.ready || noPublic.disposition != "NoPublicResults" ||
		noPublic.noPublicReason != "Judging could not be completed" {
		t.Fatalf("No Public Results Draft = %+v, want revision 3 with the Crew Reason and not Ready", noPublic)
	}
	stale := postFrontendForm(t, withoutRedirects(administrator), server.address, resultsPagePath,
		resultsReadyValues(t, administrator, server.address, competitionID, "stale-results-review", "1"))
	if stale.status != http.StatusConflict || !strings.Contains(stale.body, "Results changed") {
		t.Fatalf("stale Results Ready = %d %q, want 409 Results changed", stale.status, stale.body)
	}
	if after := resultsDraftState(t, administrator, server.address, competitionID); after.revision != "3" || after.ready {
		t.Fatalf("Results Draft after a stale Ready = %+v, want revision 3 and not Ready", after)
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
	// The Entries page shows the policy, the seed, the revision and the
	// canonical order; the Program channel shows the order that a Take
	// accepts, with its revision and fingerprint. The service test
	// TestCompetitionCarriesTheEventEntryDefaults holds that the default
	// order is unlocked.
	read := func() (string, int64, string, []int64) {
		t.Helper()
		page := competitionEntriesPage(t, administrator, server.address, competitionID)
		stored := frontendFormFields(frontendForm(t, page.body, operationAction("configure-order")))
		seed, err := strconv.ParseInt(stored.Get("order_seed"), 10, 64)
		if err != nil {
			t.Fatalf("parse default Entry Order seed %q: %v", stored.Get("order_seed"), err)
		}
		policy, ids := entriesOrder(t, page.body)
		return policy, seed, stored.Get("expected_order_revision"), ids
	}
	policy, seed, revision, ids := read()
	_, secondSeed, _, secondIDs := read()
	if policy != "Deterministic Shuffle" || seed <= 0 || revision != "0" ||
		!sameInt64Set(ids, entryIDs) || secondSeed != seed || !slices.Equal(ids, secondIDs) {
		t.Fatalf("default deterministic Entry Order = %s seed %d revision %s %v, then seed %d %v",
			policy, seed, revision, ids, secondSeed, secondIDs)
	}
	program := newProgramJSONClient(t, administrator, server.address, competitionID)
	first, second := program.channel(), program.channel()
	if first.EntryOrder == nil || second.EntryOrder == nil || first.EntryOrder.Revision != 0 ||
		first.EntryOrder.Fingerprint == "" || first.EntryOrder.Fingerprint != second.EntryOrder.Fingerprint ||
		!slices.Equal(programEntryIDs(first), ids) || !slices.Equal(programEntryIDs(second), ids) {
		t.Fatalf("default Entry Order in the Program channel = %+v then %+v, want %v", first, second, ids)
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
	if policy, _, ids := storedOrder("restore Manual Order", 4); policy != "Manual Order" ||
		!slices.Equal(ids, manualIDs) {
		t.Fatalf("restore Manual Order = %s %v", policy, ids)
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
	// The Program channel gives the order that a Take accepts. A Live
	// Competition locks its order only at its first Entry Take, which
	// TestStaleControlRevisionsAndTheEntryOrderLock holds across a new
	// Program control service.
	restored := newProgramJSONClient(t, administrator, restarted.address, competitionID).channel()
	if restored.EntryOrder == nil || restored.EntryOrder.Revision != 4 ||
		!slices.Equal(programEntryIDs(restored), manualIDs) {
		t.Fatalf("restored Entry Order = %+v, want revision 4 %v", restored, manualIDs)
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
	startSessionThroughOperations(t, administrator, server.address, competitionID, "start-program-competition")
	programClient := newProgramJSONClient(t, administrator, server.address, competitionID)
	order := programClient.channel().EntryOrder
	if order == nil {
		t.Fatal("Program channel of the Live Competition has no Entry Order")
	}
	claimed := programClient.claim("claim-program-control")
	if claimed.ControlOwner == nil || claimed.ControlOwner.AccountID != 1 ||
		claimed.Previous != nil || claimed.Current != nil ||
		claimed.Next == nil || claimed.Next.Ref.Kind != "Upcoming" ||
		claimed.Preview == nil || claimed.Preview.Ref.Kind != "Upcoming" ||
		claimed.ProgramOutput == nil || claimed.ProgramOutput.Ref.Kind != "Standby" {
		t.Fatalf("claim Program Channel = %+v", claimed)
	}
	controlView := get(
		t, administrator, server.address,
		fmt.Sprintf("/crew/program/%d?event_id=1", competitionID),
	)
	controlViewBody, readErr := io.ReadAll(controlView.Body)
	closeErr := controlView.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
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
	var presence programJSONChannel
	for range 50 {
		presence = programClient.channel()
		if !presence.ControlOwner.Connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if presence.ControlOwner.Connected {
		t.Fatalf("closed control stream retained connected owner: %+v", presence.ControlOwner)
	}
	entryItem := programJSONRef{Kind: "Entry", EntryID: int(entryID)}
	if len(claimed.Items) != 5 {
		t.Fatalf("Competition Program Items = %+v", claimed.Items)
	}
	// Each selection names the control revision that the previous one
	// left; a command answers no channel, so the test reads it.
	previous := presence
	for index, item := range claimed.Items {
		programClient.mustApply("select-preview", programClient.body(
			fmt.Sprintf("preview-program-item-%d", index), previous, map[string]any{"item": item.Ref},
		))
		previewed := programClient.channel()
		if previewed.Preview == nil || previewed.Preview.Ref.Kind != item.Ref.Kind ||
			previewed.ProgramOutput.Ref.Kind != "Standby" {
			t.Fatalf("select %s Preview = %+v", item.Ref.Kind, previewed)
		}
		previous = previewed
	}
	selectBody := programClient.body("select-entry-program-preview", previous, map[string]any{"item": entryItem})
	programClient.mustApply("select-preview", selectBody)
	selected := programClient.channel()
	if selected.Preview == nil || selected.Preview.Ref.EntryID != entryItem.EntryID ||
		selected.ProgramOutput.Ref.Kind != "Standby" {
		t.Fatalf("select Program Preview = %+v", selected)
	}
	if offline := programClient.channel(); len(offline.ConsumingDisplays) != 1 ||
		offline.ConsumingDisplays[0].DeliveryState != "offline" {
		t.Fatalf("offline consuming Display = %+v", offline.ConsumingDisplays)
	}
	acknowledgeDisplaySnapshot(
		t, displayClient, server.address, readDisplaySnapshot(t, displayClient, server.address),
	)
	if applied := programClient.channel(); applied.ConsumingDisplays[0].DeliveryState != "applied" {
		t.Fatalf("applied consuming Display = %+v", applied.ConsumingDisplays)
	}
	operator := provisionOperatorWithScopes(t, administrator, server, []int{1}, []string{"program"})
	observer := provisionObserver(t, administrator, server)
	operatorProgram := newProgramJSONClient(t, operator, server.address, competitionID)
	observerProgram := newProgramJSONClient(t, observer, server.address, competitionID)
	// An Observer cannot read the channel, so its commands name the
	// revisions that the owner read. The service refuses each one and
	// records the refusal.
	asObserver := selected
	asObserver.ViewerAccountID = 3
	for name, body := range map[string]map[string]any{
		"control": programClient.body("reject-observer-program-control", asObserver, map[string]any{"action": "Claim"}),
		"select-preview": programClient.body("reject-observer-program-preview", asObserver,
			map[string]any{"item": entryItem}),
		"take": programClient.body("reject-observer-program-take", asObserver, map[string]any{
			"preview": entryItem, "expected_live_state_revision": 0,
			"expected_entry_order_revision": order.Revision, "entry_order_fingerprint": order.Fingerprint,
		}),
	} {
		observerProgram.recordedRefusal(observerProgram.command(name, body), http.StatusForbidden, "permission_denied", false, false)
	}
	operatorView := operatorProgram.channel()
	operatorProgram.recordedRefusal(operatorProgram.command("control", operatorProgram.body(
		"reject-second-program-owner", operatorView, map[string]any{"action": "Claim"},
	)), http.StatusConflict, "failed_precondition", false, false)
	operatorProgram.mustApply("control", operatorProgram.body(
		"request-program-handover", operatorView, map[string]any{"action": "RequestHandover"},
	))
	openAndCloseProgramStream(t, operator, server.address, competitionID)
	var requesterPresence programJSONChannel
	for range 50 {
		requesterPresence = programClient.channel()
		if requesterPresence.HandoverRequester == nil || !requesterPresence.HandoverRequester.Connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if requesterPresence.HandoverRequester == nil || requesterPresence.HandoverRequester.AccountID != 2 ||
		requesterPresence.HandoverRequester.Connected {
		t.Fatalf("closed control stream retained connected requester: %+v", requesterPresence.HandoverRequester)
	}
	programClient.recordedRefusal(programClient.command("control", programClient.body(
		"reject-stale-program-handover", selected, map[string]any{"action": "Handover"},
	)), http.StatusConflict, "aborted", false, false)
	handoverBody := programClient.body("hand-over-program-control", requesterPresence, map[string]any{"action": "Handover"})
	programClient.mustApply("control", handoverBody)
	handed := programClient.channel()
	if handed.ControlOwner == nil || handed.ControlOwner.AccountID != 2 || handed.ControlOwner.Connected {
		t.Fatalf("hand over Program Channel = %+v", handed.ControlOwner)
	}
	operatorView = operatorProgram.channel()
	takeBody := operatorProgram.body("take-aurora-program-slide", operatorView, map[string]any{
		"preview": entryItem, "expected_live_state_revision": 0,
		"expected_entry_order_revision": order.Revision, "entry_order_fingerprint": order.Fingerprint,
	})
	staleOrder := operatorProgram.body("reject-stale-entry-order-program-take", operatorView, map[string]any{
		"preview": entryItem, "expected_live_state_revision": 0,
		"expected_entry_order_revision": order.Revision + 1, "entry_order_fingerprint": order.Fingerprint,
	})
	operatorProgram.recordedRefusal(operatorProgram.command("take", staleOrder), http.StatusConflict, "aborted", false, false)
	operatorProgram.mustApply("take", takeBody)
	taken := operatorProgram.channel()
	if taken.LiveStateRevision != 1 || taken.ProgramOutput.Ref.EntryID != entryItem.EntryID ||
		taken.ConsumingDisplays[0].DeliveryState != "lagging" {
		t.Fatalf("Take Program Output = %+v", taken)
	}
	// An exact retry replays the receipt and commits nothing new.
	operatorProgram.mustApply("take", takeBody)
	if retried := operatorProgram.channel(); retried.LiveStateRevision != 1 ||
		retried.ControlStateRevision != taken.ControlStateRevision {
		t.Fatalf("retry Take Program Output = %+v, want the state of the Take", retried)
	}
	// A retry of the Preview selection names a stale control revision, so
	// only a replay of its receipt answers success, and it changes nothing.
	programClient.mustApply("select-preview", selectBody)
	if replayed := programClient.channel(); replayed.ControlStateRevision != taken.ControlStateRevision ||
		replayed.LiveStateRevision != taken.LiveStateRevision ||
		replayed.ProgramOutput.Ref.EntryID != entryItem.EntryID {
		t.Fatalf("replayed Program Preview changed the channel: %+v", replayed)
	}
	operatorProgram.recordedRefusal(operatorProgram.command("take", operatorProgram.body(
		"reject-stale-program-take", taken, map[string]any{
			"preview": claimed.Next.Ref, "expected_live_state_revision": 0,
			"expected_entry_order_revision": order.Revision,
		},
	)), http.StatusConflict, "aborted", false, false)
	displaySnapshot := readDisplaySnapshot(t, displayClient, server.address)
	if displaySnapshot.ProgramOutput.Title != "Aurora" ||
		displaySnapshot.ProgramOutputRevision != "1" {
		t.Fatalf("Display Program Output = %+v", displaySnapshot)
	}
	acknowledgeDisplaySnapshot(t, displayClient, server.address, displaySnapshot)
	if appliedOutput := operatorProgram.channel(); appliedOutput.ConsumingDisplays[0].DeliveryState != "applied" {
		t.Fatalf("applied Program Output Display = %+v", appliedOutput.ConsumingDisplays)
	}
	operatorProgram.mustApply("control", operatorProgram.body(
		"disconnect-program-owner", taken, map[string]any{"action": "Disconnect"},
	))
	disconnected := programClient.channel()
	if disconnected.ControlOwner == nil || disconnected.ControlOwner.AccountID != 2 ||
		disconnected.ControlOwner.Connected {
		t.Fatalf("disconnect Program owner = %+v", disconnected.ControlOwner)
	}
	// Exact retries of the handover and the Take replay their receipts:
	// they name stale control revisions and change nothing.
	programClient.mustApply("control", handoverBody)
	operatorProgram.mustApply("take", takeBody)
	if replayed := programClient.channel(); replayed.ControlStateRevision != disconnected.ControlStateRevision ||
		replayed.ControlOwner.AccountID != 2 || replayed.ProgramOutput.Ref.EntryID != entryItem.EntryID {
		t.Fatalf("replayed handover and Take changed the channel: %+v", replayed)
	}
	programClient.recordedRefusal(programClient.command("control", programClient.body(
		"reject-unconfirmed-program-takeover", disconnected, map[string]any{"action": "Takeover"},
	)), http.StatusConflict, "failed_precondition", false, false)
	programClient.mustApply("control", programClient.body(
		"confirm-program-takeover", disconnected, map[string]any{"action": "Takeover", "confirmed": true},
	))
	dataDir, bin := server.dataDir, server.bin
	server.stop(t)
	restarted := startBeamers(t, bin, dataDir)
	programClient.address = restarted.address
	restored := programClient.channel()
	if restored.ControlOwner != nil || restored.ProgramOutput.Ref.EntryID != entryItem.EntryID ||
		restored.Preview == nil || restored.Preview.Ref.Kind != "Upcoming" {
		t.Fatalf("restored Program Channel = %+v", restored)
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
	startSessionThroughOperations(t, administrator, server.address, competitionID, "start-defer-competition")
	programClient := newProgramJSONClient(t, administrator, server.address, competitionID)
	orderedIDs := programEntryIDs(programClient.channel())
	deferredEntryID := orderedIDs[0]
	deferredEntryRevision := entryRevision(t, administrator, server.address, competitionID, deferredEntryID)
	programClient.claim("claim-defer-control")
	programClient.takePreview("take-defer-upcoming")
	channel := programClient.takePreview("take-defer-starting")
	if channel.Next == nil || int64(channel.Next.Ref.EntryID) != orderedIDs[0] {
		t.Fatalf("canonical defer Next = %+v", channel.Next)
	}
	operator := provisionOperator(t, administrator, server)
	operatorProgram := newProgramJSONClient(t, operator, server.address, competitionID)
	deferMembers := map[string]any{
		"entry_id": deferredEntryID, "expected_entry_revision": deferredEntryRevision,
		"expected_program_revision": channel.LiveStateRevision,
	}
	// The Operator is not the Control Owner. Its command names the state
	// that the owner read.
	asOperator := channel
	asOperator.ViewerAccountID = 2
	operatorProgram.recordedRefusal(operatorProgram.command("defer-entry", operatorProgram.body(
		"defer-first-entry", asOperator, deferMembers,
	)), http.StatusForbidden, "permission_denied", false, false)
	programClient.mustApply("defer-entry", programClient.body("defer-first-entry-as-owner", channel, deferMembers))
	deferred := programClient.channel()
	if deferred.Current == nil || int64(deferred.Current.Ref.EntryID) != orderedIDs[0] ||
		deferred.Next == nil || int64(deferred.Next.Ref.EntryID) != orderedIDs[1] ||
		deferred.Preview == nil || int64(deferred.Preview.Ref.EntryID) != orderedIDs[1] ||
		deferred.ControlStateRevision != channel.ControlStateRevision+1 {
		t.Fatalf("deferred Program Channel = %+v", deferred)
	}
	var retries []programJSONRef
	for _, item := range deferred.Items {
		if item.Ref.Retry {
			retries = append(retries, item.Ref)
		}
	}
	if len(retries) != 1 || int64(retries[0].EntryID) != orderedIDs[0] {
		t.Fatalf("defer retry queue = %+v", retries)
	}
	server.stop(t)
}

// programEntryIDs returns the Entry IDs of the first presentation of each
// Entry item of the Program channel, in order.
func programEntryIDs(channel programJSONChannel) []int64 {
	var ids []int64
	for _, item := range channel.Items {
		if item.Ref.Kind == "Entry" && !item.Ref.Retry {
			ids = append(ids, int64(item.Ref.EntryID))
		}
	}
	return ids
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
