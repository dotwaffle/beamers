package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// removedProcedurePaths lists the procedure paths of the Connect services
// that ADR 0062 and ADR 0064 removed.
var removedProcedurePaths = []string{
	"/beamers.activation.v1.ActivationService/Activate",
	"/beamers.activation.v1.ActivationService/GetActiveEvent",
	"/beamers.activation.v1.ActivationService/Preflight",
	"/beamers.competition.v1.CompetitionService/ChangeEntryDisposition",
	"/beamers.competition.v1.CompetitionService/ConfigureEntryOrder",
	"/beamers.competition.v1.CompetitionService/ConfigureReadiness",
	"/beamers.competition.v1.CompetitionService/CreateEntry",
	"/beamers.competition.v1.CompetitionService/GetCompetition",
	"/beamers.competition.v1.CompetitionService/PreflightEnd",
	"/beamers.competition.v1.CompetitionService/PreflightStart",
	"/beamers.competition.v1.CompetitionService/PreviewEntryOrder",
	"/beamers.competition.v1.CompetitionService/RecordTechnicalFailure",
	"/beamers.competition.v1.CompetitionService/ResolveEntry",
	"/beamers.competition.v1.CompetitionService/ReviewEntry",
	"/beamers.competition.v1.CompetitionService/SetEntryAttachmentReadiness",
	"/beamers.competition.v1.CompetitionService/SetEntryReleaseHold",
	"/beamers.competition.v1.CompetitionService/UpdateEntry",
	"/beamers.display.v1.DisplayService/Acknowledge",
	"/beamers.display.v1.DisplayService/GetSnapshot",
	"/beamers.program.v1.ProgramControlService/ActOnResult",
	"/beamers.program.v1.ProgramControlService/ChangeControl",
	"/beamers.program.v1.ProgramControlService/DeferEntry",
	"/beamers.program.v1.ProgramControlService/GetProgramChannel",
	"/beamers.program.v1.ProgramControlService/SelectPreview",
	"/beamers.program.v1.ProgramControlService/Take",
	"/beamers.results.v1.ResultsService/DesignatePrizegiving",
	"/beamers.results.v1.ResultsService/FirePrizegivingResultsCue",
	"/beamers.results.v1.ResultsService/GetCompetitionResultsDraft",
	"/beamers.results.v1.ResultsService/GetEventAwardsDraft",
	"/beamers.results.v1.ResultsService/GetPrizegivingPlan",
	"/beamers.results.v1.ResultsService/GetResultsCorrection",
	"/beamers.results.v1.ResultsService/GetResultsCorrectionHistory",
	"/beamers.results.v1.ResultsService/MarkCompetitionResultsReady",
	"/beamers.results.v1.ResultsService/MarkEventAwardsReady",
	"/beamers.results.v1.ResultsService/PreflightStandaloneEventAwards",
	"/beamers.results.v1.ResultsService/PreviewPrizegiving",
	"/beamers.results.v1.ResultsService/PublishResultsCorrection",
	"/beamers.results.v1.ResultsService/ReleaseStandaloneEventAwards",
	"/beamers.results.v1.ResultsService/ReleaseStandaloneResults",
	"/beamers.results.v1.ResultsService/ReviewResultsCorrection",
	"/beamers.results.v1.ResultsService/RunPrizegivingPreflight",
	"/beamers.results.v1.ResultsService/SaveCompetitionAwards",
	"/beamers.results.v1.ResultsService/SaveCompetitionResultsDraft",
	"/beamers.results.v1.ResultsService/SaveEventAwardsDraft",
	"/beamers.results.v1.ResultsService/SavePrizegivingPlan",
	"/beamers.results.v1.ResultsService/SaveResultsCorrection",
	"/beamers.rundown.v1.RundownService/DeleteDraftSession",
	"/beamers.rundown.v1.RundownService/DiscardDraftChanges",
	"/beamers.rundown.v1.RundownService/EditDraft",
	"/beamers.rundown.v1.RundownService/GetCrewRundown",
	"/beamers.rundown.v1.RundownService/ImportCSV",
	"/beamers.rundown.v1.RundownService/ImportICalendar",
	"/beamers.rundown.v1.RundownService/PreviewCSVImport",
	"/beamers.rundown.v1.RundownService/PreviewICalendarImport",
	"/beamers.rundown.v1.RundownService/Publish",
	"/beamers.rundown.v1.RundownService/PublishPreview",
	"/beamers.rundown.v1.RundownService/RevertDraftChange",
	"/beamers.schedulebaseline.v1.ScheduleBaselineService/Capture",
	"/beamers.schedulebaseline.v1.ScheduleBaselineService/Preview",
	"/beamers.session.v1.SessionControlService/AdjustTarget",
	"/beamers.session.v1.SessionControlService/CancelSession",
	"/beamers.session.v1.SessionControlService/CorrectLiveDetails",
	"/beamers.session.v1.SessionControlService/EndSession",
	"/beamers.session.v1.SessionControlService/GetSessionHistory",
	"/beamers.session.v1.SessionControlService/PreviewAdjustTarget",
	"/beamers.session.v1.SessionControlService/PreviewPullForward",
	"/beamers.session.v1.SessionControlService/PreviewReinstateSession",
	"/beamers.session.v1.SessionControlService/PullForward",
	"/beamers.session.v1.SessionControlService/ReinstateSession",
	"/beamers.session.v1.SessionControlService/StartSession",
}

// TestRemovedProceduresAnswerTheHTMLNotFoundPage guards the removal of the
// Connect services. No route serves an old procedure path, and the path is
// not exempt from the HTML 404 page, so a browser gets the recovery page.
func TestRemovedProceduresAnswerTheHTMLNotFoundPage(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	handler := protectInterfaces(test.application, interfacePolicy{listenerAddress: loopbackListener()})
	for _, path := range removedProcedurePaths {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader("{}"))
		request.Header.Set("Accept", "text/html")
		request.Header.Set("Content-Type", "application/json")
		request.AddCookie(&http.Cookie{Name: displayCookieName, Value: test.credentials["left"]})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound ||
			!strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") ||
			!strings.Contains(response.Body.String(), "Page not found") {
			t.Errorf("POST %s = %d, Content-Type %q, want 404 and the HTML recovery page",
				path, response.Code, response.Header().Get("Content-Type"))
		}
	}
}

// TestDisplayEnrollmentCookieIsScopedToDisplay proves that a new Display
// gets its credential only on the /display path.
func TestDisplayEnrollmentCookieIsScopedToDisplay(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	page := test.get(t, "/display", "", nil)
	cookies := page.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("Enrollment page set no cookie")
	}
	for _, cookie := range cookies {
		if cookie.Path != "/display" {
			t.Errorf("Enrollment cookie %s has path %q, want /display", cookie.Name, cookie.Path)
		}
	}
}
