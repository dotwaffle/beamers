package resultsconnect

import (
	"fmt"
	"testing"

	resultsv1 "github.com/dotwaffle/beamers/gen/beamers/results/v1"
)

const (
	scopePrizegiving = resultsv1.ResultsPublicationScope_RESULTS_PUBLICATION_SCOPE_PRIZEGIVING
	scopeStandalone  = resultsv1.ResultsPublicationScope_RESULTS_PUBLICATION_SCOPE_STANDALONE
)

type validateRequestTest struct {
	name        string
	request     any
	expectedErr string
}

func TestValidateRequest(t *testing.T) {
	t.Parallel()
	tests := []validateRequestTest{
		{
			name:    "draft read accepts a Competition Session",
			request: &resultsv1.GetCompetitionResultsDraftRequest{EventId: 1, SessionId: 2},
		},
		{
			name:        "draft read rejects a missing Session",
			request:     &resultsv1.GetCompetitionResultsDraftRequest{EventId: 1},
			expectedErr: "session_id must be a positive supported integer",
		},
		{
			name: "draft save accepts an initial revision",
			request: &resultsv1.SaveCompetitionResultsDraftRequest{
				EventId: 1, SessionId: 2, CommandId: "save-1",
			},
		},
		{
			name: "draft save rejects a missing identity",
			request: &resultsv1.SaveCompetitionResultsDraftRequest{
				EventId: 1, SessionId: 2,
			},
			expectedErr: "command_id must be 1 to 200 visible characters",
		},
		{
			name:    "Event awards read needs only an Event",
			request: &resultsv1.GetEventAwardsDraftRequest{EventId: 1},
		},
		{
			name: "prizegiving plan accepts Competition Sessions",
			request: &resultsv1.SavePrizegivingPlanRequest{
				EventId: 1, CeremonySessionId: 2, CommandId: "plan-1",
				CompetitionSessionIds: []int64{3, 4},
			},
		},
		{
			name: "prizegiving plan rejects an unusable Competition Session",
			request: &resultsv1.SavePrizegivingPlanRequest{
				EventId: 1, CeremonySessionId: 2, CommandId: "plan-1",
				CompetitionSessionIds: []int64{3, -4},
			},
			expectedErr: "competition_session_ids must be a positive supported integer",
		},
		{
			name:        "correction rejects an absent scope Session",
			request:     &resultsv1.GetResultsCorrectionRequest{EventId: 1, Scope: scopePrizegiving},
			expectedErr: "scope_session_id must be a positive supported integer",
		},
		{
			name:        "correction rejects a negative scope Session",
			request:     &resultsv1.GetResultsCorrectionRequest{EventId: 1, Scope: scopeStandalone, ScopeSessionId: -1},
			expectedErr: "scope_session_id must be a positive supported integer",
		},
		{
			name:        "unknown message is refused",
			request:     &resultsv1.GetEventAwardsDraftResponse{},
			expectedErr: "unsupported Results request",
		},
	}
	tests = append(tests, correctionScopeTests()...)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := validateRequest(test.request)
			if test.expectedErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Error() != test.expectedErr {
				t.Fatalf("expected %q, got %v", test.expectedErr, err)
			}
		})
	}
}

// correctionScopeTests gives each Results Correction request the two scopes
// that the service corrects, and the scopes that it does not.
func correctionScopeTests() []validateRequestTest {
	requests := map[string]func(resultsv1.ResultsPublicationScope) any{
		"read": func(scope resultsv1.ResultsPublicationScope) any {
			return &resultsv1.GetResultsCorrectionRequest{EventId: 1, Scope: scope, ScopeSessionId: 2}
		},
		"history": func(scope resultsv1.ResultsPublicationScope) any {
			return &resultsv1.GetResultsCorrectionHistoryRequest{EventId: 1, Scope: scope, ScopeSessionId: 2}
		},
		"save": func(scope resultsv1.ResultsPublicationScope) any {
			return &resultsv1.SaveResultsCorrectionRequest{
				EventId: 1, Scope: scope, ScopeSessionId: 2, CommandId: "save-1",
			}
		},
		"review": func(scope resultsv1.ResultsPublicationScope) any {
			return &resultsv1.ReviewResultsCorrectionRequest{
				EventId: 1, Scope: scope, ScopeSessionId: 2, CommandId: "review-1",
			}
		},
		"publish": func(scope resultsv1.ResultsPublicationScope) any {
			return &resultsv1.PublishResultsCorrectionRequest{
				EventId: 1, Scope: scope, ScopeSessionId: 2, CommandId: "publish-1",
			}
		},
	}
	scopes := map[resultsv1.ResultsPublicationScope]string{
		scopePrizegiving: "",
		scopeStandalone:  "",
		resultsv1.ResultsPublicationScope_RESULTS_PUBLICATION_SCOPE_EVENT_AWARDS: "scope must be Prizegiving or Standalone",
		resultsv1.ResultsPublicationScope_RESULTS_PUBLICATION_SCOPE_UNSPECIFIED:  "scope must be Prizegiving or Standalone",
		resultsv1.ResultsPublicationScope(99):                                    "scope must be Prizegiving or Standalone",
	}
	var tests []validateRequestTest
	for kind, request := range requests {
		for scope, expectedErr := range scopes {
			tests = append(tests, validateRequestTest{
				name:        fmt.Sprintf("correction %s with scope %v", kind, scope),
				request:     request(scope),
				expectedErr: expectedErr,
			})
		}
	}
	return tests
}
