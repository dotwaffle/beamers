package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/rundown"

	competitionv1 "github.com/dotwaffle/beamers/gen/beamers/competition/v1"
	resultsv1 "github.com/dotwaffle/beamers/gen/beamers/results/v1"
	sessionv1 "github.com/dotwaffle/beamers/gen/beamers/session/v1"
)

// postEscapedRPC sends message as a Connect JSON request in which every
// four-byte letter is escaped as a surrogate pair. That is the largest
// form a JSON client can send: 12 bytes for each character. It returns
// the status and the request body length.
func (fixture backstageFormFixture) postEscapedRPC(
	t *testing.T,
	procedure string,
	message proto.Message,
) (status, bodyBytes int) {
	t.Helper()

	encoded, err := protojson.Marshal(message)
	if err != nil {
		t.Fatalf("encode %s request: %v", procedure, err)
	}
	encoded = bytes.ReplaceAll(encoded, []byte("\U00020000"), []byte(`\ud840\udc00`))
	request, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost, fixture.baseURL+procedure, bytes.NewReader(encoded),
	)
	if err != nil {
		t.Fatalf("create %s request: %v", procedure, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Connect-Protocol-Version", "1")
	response, err := fixture.client.Do(request)
	if err != nil {
		t.Fatalf("send %s request: %v", procedure, err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response.StatusCode, len(encoded)
}

// TestCancelSessionRPCFitsCharacterLimits proves that the Session Control
// route admits a CancelSession request with both text fields at 10,000
// four-byte characters, escaped as JSON surrogate pairs.
func TestCancelSessionRPCFitsCharacterLimits(t *testing.T) {
	fixture := openBackstageFormFixture(t)
	preflight, err := fixture.installation.Activation().Preflight(
		t.Context(), fixture.administrator, fixture.eventID,
	)
	if err != nil || len(preflight.Blockers) != 0 {
		t.Fatalf("preflight RPC limit Event: %d blockers, error %v", len(preflight.Blockers), err)
	}
	if _, err = fixture.installation.Activation().Activate(
		t.Context(), fixture.administrator, activation.ActivateInput{
			EventID: fixture.eventID, CommandID: "rpc-limit-activate-event",
			Confirmation: preflight.Confirmation,
		},
	); err != nil {
		t.Fatalf("activate RPC limit Event: %v", err)
	}
	status, bodyBytes := fixture.postEscapedRPC(
		t, "/beamers.session.v1.SessionControlService/CancelSession",
		&sessionv1.CancelSessionRequest{
			EventId: int64(fixture.eventID), SessionId: int64(fixture.presentationID),
			CommandId: "rpc-limit-cancel-session", Confirmed: true, ExpectedLiveStateRevision: proto.Int64(0),
			PublicCancellationMessage: fourByteText(10000), CrewNotes: fourByteText(10000),
		},
	)
	if status != http.StatusOK {
		t.Fatalf("CancelSession RPC of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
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
		t.Errorf("Session lifecycle after the CancelSession RPC = %q, want %q", lifecycle, rundown.SessionCanceled)
	}
}

// TestResultsCorrectionRPCFitsCharacterLimits proves that the Results route
// admits a SaveResultsCorrection request whose corrected explanation, Crew
// Reason, and public note have 10,000 four-byte characters each, escaped as
// JSON surrogate pairs.
func TestResultsCorrectionRPCFitsCharacterLimits(t *testing.T) {
	fixture := openBackstageFormFixture(t)
	service := fixture.installation.Results()
	if _, err := service.Save(t.Context(), fixture.administrator, results.SaveInput{
		EventID: fixture.eventID, SessionID: fixture.competitionID,
		CommandID: "rpc-limit-save-draft", Disposition: results.NoPublicResults,
		NoPublicReason: "Not public", PublicExplanation: "Released explanation",
		Score: results.ScorePolicy{Type: results.Decimal, Unit: "points"},
	}); err != nil {
		t.Fatalf("save Results Draft: %v", err)
	}
	if _, err := service.ReleaseStandaloneResults(t.Context(), fixture.administrator, results.ReleaseStandaloneResultsInput{
		EventID: fixture.eventID, CompetitionSessionID: fixture.competitionID, CommandID: "rpc-limit-release",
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
	if len(model.Items) != 1 || model.Items[0].NoPublicResults == nil || len(publication.PublicationOrder) != 1 {
		t.Fatalf("standalone publication has %d items, want one No Public Results item", len(model.Items))
	}
	released := model.Items[0].NoPublicResults
	order := publication.PublicationOrder[0]
	status, bodyBytes := fixture.postEscapedRPC(
		t, "/beamers.results.v1.ResultsService/SaveResultsCorrection",
		&resultsv1.SaveResultsCorrectionRequest{
			EventId: int64(fixture.eventID), Scope: resultsv1.ResultsPublicationScope_RESULTS_PUBLICATION_SCOPE_STANDALONE,
			ScopeSessionId: int64(fixture.competitionID), CommandId: "rpc-limit-save-correction",
			BasePublicationRevision: int64(publication.Revision),
			Proposal: &resultsv1.ResultsCorrectionProposal{
				PublicationOrder: []*resultsv1.ResultItemRef{{
					Kind:                 resultsv1.ResultItemKind_RESULT_ITEM_KIND_NO_PUBLIC_RESULTS,
					CompetitionSessionId: int64(order.CompetitionSessionID),
					DisplayOrder:         int32(order.DisplayOrder),
				}},
				Items: []*resultsv1.PublicResultsItem{{
					Kind: resultsv1.ResultItemKind_RESULT_ITEM_KIND_NO_PUBLIC_RESULTS,
					Item: &resultsv1.PublicResultsItem_NoPublicResults{NoPublicResults: &resultsv1.PublicNoResults{
						SessionId: int64(released.SessionID), Title: released.Title,
						Explanation: fourByteText(10000),
					}},
				}},
				ResultsTextTemplate: &resultsv1.ResultsTextTemplate{
					Revision: int64(publication.Template.Revision), Source: publication.Template.Source,
				},
				CrewReason: fourByteText(10000), PublicNote: fourByteText(10000),
			},
		},
	)
	if status != http.StatusOK {
		t.Fatalf("SaveResultsCorrection RPC of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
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
}

// TestEntryRPCsFitCharacterLimits proves that the Competition route admits
// CreateEntry and UpdateEntry requests with every text field at its
// character limit in four-byte letters, escaped as JSON surrogate pairs.
func TestEntryRPCsFitCharacterLimits(t *testing.T) {
	fixture := openBackstageFormFixture(t)
	status, bodyBytes := fixture.postEscapedRPC(
		t, "/beamers.competition.v1.CompetitionService/CreateEntry",
		&competitionv1.CreateEntryRequest{
			EventId: int64(fixture.eventID), SessionId: int64(fixture.competitionID),
			CommandId: "rpc-limit-create-entry",
			Name:      fourByteText(200), PublicDetails: fourByteText(10000), CrewNotes: fourByteText(10000),
		},
	)
	if status != http.StatusOK {
		t.Fatalf("CreateEntry RPC of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
	}
	entry, err := fixture.installation.Competition().CreateEntry(
		t.Context(), fixture.administrator, competition.CreateEntryInput{
			EventID: fixture.eventID, SessionID: fixture.competitionID,
			CommandID: "rpc-limit-create-short-entry", Name: "Short Entry",
		},
	)
	if err != nil {
		t.Fatalf("create the Entry to update: %v", err)
	}
	status, bodyBytes = fixture.postEscapedRPC(
		t, "/beamers.competition.v1.CompetitionService/UpdateEntry",
		&competitionv1.UpdateEntryRequest{
			EventId: int64(fixture.eventID), SessionId: int64(fixture.competitionID),
			EntryId: int64(entry.ID), CommandId: "rpc-limit-update-entry",
			ExpectedRevision: int64(entry.Revision),
			Name:             fourByteText(200), PublicDetails: fourByteText(10000), CrewNotes: fourByteText(10000),
		},
	)
	if status != http.StatusOK {
		t.Fatalf("UpdateEntry RPC of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusOK)
	}
}
