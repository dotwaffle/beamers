package results_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/results"
)

// fourByteText returns count copies of a letter that UTF-8 encodes in four
// bytes. A limit that counts bytes refuses it at a quarter of the count.
func fourByteText(count int) string {
	return strings.Repeat("\U00020000", count)
}

// TestResultsTextCountsCharacters proves that a Results Draft and a
// Results Correction accept their Crew and public text at each character
// limit, and that one character more is refused as invalid input, an
// invalid score, or an invalid correction, not as an internal error.
func TestResultsTextCountsCharacters(t *testing.T) {
	storage, actor, eventID, _ := openPrizegivingApplicationTest(t)
	now := func() time.Time {
		return time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	}
	_, _, standaloneID := publishWorkspaceSessions(t, storage, actor, eventID, now)
	service, err := results.New(storage, now)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	draft := func(commandID string, reason, explanation, override, unit int) results.SaveInput {
		return results.SaveInput{
			EventID: eventID, SessionID: standaloneID, CommandID: commandID,
			Disposition:         results.NoPublicResults,
			NoPublicReason:      fourByteText(reason),
			PublicExplanation:   fourByteText(explanation),
			TallyOverrideReason: fourByteText(override),
			Score:               results.ScorePolicy{Type: results.Decimal, Unit: fourByteText(unit)},
		}
	}
	draftRefusals := []struct {
		name  string
		input results.SaveInput
		want  error
	}{
		{name: "no public reason", input: draft("refuse-long-no-public-reason", 10001, 1, 1, 1), want: results.ErrInvalidInput},
		{name: "public explanation", input: draft("refuse-long-public-explanation", 1, 10001, 1, 1), want: results.ErrInvalidInput},
		{name: "tally override reason", input: draft("refuse-long-tally-override-reason", 1, 1, 1001, 1), want: results.ErrInvalidInput},
		{name: "score unit", input: draft("refuse-long-score-unit", 1, 1, 1, 101), want: results.ErrInvalidScore},
	}
	for _, refusal := range draftRefusals {
		t.Run("refuse draft "+refusal.name, func(t *testing.T) {
			if _, saveErr := service.Save(t.Context(), actor, refusal.input); !errors.Is(saveErr, refusal.want) {
				t.Fatalf("Results Draft with %s one character over the limit: error = %v, want %v",
					refusal.name, saveErr, refusal.want)
			}
		})
	}
	saved, err := service.Save(t.Context(), actor, draft("save-draft-at-character-limits", 10000, 10000, 1000, 100))
	if err != nil {
		t.Fatalf("save Results Draft at every character limit: %v", err)
	}
	if utf8.RuneCountInString(saved.NoPublicReason) != 10000 ||
		utf8.RuneCountInString(saved.PublicExplanation) != 10000 ||
		utf8.RuneCountInString(saved.TallyOverrideReason) != 1000 ||
		utf8.RuneCountInString(saved.Score.Unit) != 100 {
		t.Errorf("saved Results Draft text has %d, %d, %d, and %d characters, want 10000, 10000, 1000, and 100",
			utf8.RuneCountInString(saved.NoPublicReason), utf8.RuneCountInString(saved.PublicExplanation),
			utf8.RuneCountInString(saved.TallyOverrideReason), utf8.RuneCountInString(saved.Score.Unit))
	}

	if _, err = service.ReleaseStandaloneResults(t.Context(), actor, results.ReleaseStandaloneResultsInput{
		EventID: eventID, CompetitionSessionID: standaloneID, CommandID: "release-character-limit-results",
	}); err != nil {
		t.Fatalf("release standalone Results: %v", err)
	}
	history, err := service.GetCorrectionHistory(
		t.Context(), actor, eventID, results.PublicationScopeStandalone, standaloneID,
	)
	if err != nil || len(history.Publications) != 1 {
		t.Fatalf("load standalone publication history: %d publications, error %v", len(history.Publications), err)
	}
	publication := history.Publications[0]
	var model results.PublicResultsPublication
	if err = json.Unmarshal([]byte(publication.JSON), &model); err != nil {
		t.Fatalf("decode standalone publication: %v", err)
	}
	model.Items[0].NoPublicResults.Explanation = "Corrected explanation"
	correction := func(commandID string, crewReason, publicNote int) results.SaveCorrectionInput {
		return results.SaveCorrectionInput{
			EventID: eventID, Scope: results.PublicationScopeStandalone, ScopeSessionID: standaloneID,
			CommandID: commandID, BasePublicationRevision: publication.Revision,
			PublicationOrder: publication.PublicationOrder, Items: model.Items,
			Template:   publication.Template,
			CrewReason: fourByteText(crewReason), PublicNote: fourByteText(publicNote),
		}
	}
	correctionRefusals := []struct {
		name  string
		input results.SaveCorrectionInput
	}{
		{name: "crew reason", input: correction("refuse-long-correction-reason", 10001, 1)},
		{name: "public note", input: correction("refuse-long-correction-note", 1, 10001)},
	}
	for _, refusal := range correctionRefusals {
		t.Run("refuse correction "+refusal.name, func(t *testing.T) {
			if _, saveErr := service.SaveCorrection(t.Context(), actor, refusal.input); !errors.Is(saveErr, results.ErrResultsCorrection) {
				t.Fatalf("Results Correction with %s one character over the limit: error = %v, want %v",
					refusal.name, saveErr, results.ErrResultsCorrection)
			}
		})
	}
	// The Audit Entry copies the Crew Reason and the public note, and limits
	// each to 1000 characters. That limit binds before the 10,000-character
	// limit of the Correction, so the accepted case stops at 1000.
	corrected, err := service.SaveCorrection(t.Context(), actor, correction("save-correction-at-audit-limits", 1000, 1000))
	if err != nil {
		t.Fatalf("save Results Correction at the Audit Entry character limits: %v", err)
	}
	if utf8.RuneCountInString(corrected.Proposal.CrewReason) != 1000 ||
		utf8.RuneCountInString(corrected.Proposal.PublicNote) != 1000 {
		t.Errorf("saved Results Correction text has %d and %d characters, want 1000 each",
			utf8.RuneCountInString(corrected.Proposal.CrewReason), utf8.RuneCountInString(corrected.Proposal.PublicNote))
	}
}
