package results_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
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
	t.Parallel()
	// Each case builds its own storage, so cases share no state.
	for _, refusal := range []struct {
		name                                string
		reason, explanation, override, unit int
		want                                error
	}{
		{name: "no public reason", reason: 10001, explanation: 1, override: 1, unit: 1, want: results.ErrInvalidInput},
		{name: "public explanation", reason: 1, explanation: 10001, override: 1, unit: 1, want: results.ErrInvalidInput},
		{name: "tally override reason", reason: 1, explanation: 1, override: 1001, unit: 1, want: results.ErrInvalidInput},
		{name: "score unit", reason: 1, explanation: 1, override: 1, unit: 101, want: results.ErrInvalidScore},
	} {
		t.Run("refuse draft "+refusal.name, func(t *testing.T) {
			t.Parallel()
			f := newTextLimitFixture(t)
			input := f.draft("refuse-long-"+strings.ReplaceAll(refusal.name, " ", "-"),
				refusal.reason, refusal.explanation, refusal.override, refusal.unit)
			if _, saveErr := f.service.Save(t.Context(), f.actor, input); !errors.Is(saveErr, refusal.want) {
				t.Fatalf("Results Draft with %s one character over the limit: error = %v, want %v",
					refusal.name, saveErr, refusal.want)
			}
		})
	}
	for _, refusal := range []struct {
		name                   string
		crewReason, publicNote int
	}{
		{name: "crew reason", crewReason: 10001, publicNote: 1},
		{name: "public note", crewReason: 1, publicNote: 10001},
	} {
		t.Run("refuse correction "+refusal.name, func(t *testing.T) {
			t.Parallel()
			f := newTextLimitFixture(t)
			if _, err := f.service.Save(t.Context(), f.actor, f.draft("save-draft-to-release", 1, 1, 1, 1)); err != nil {
				t.Fatalf("save Results Draft to release: %v", err)
			}
			f.release(t)
			input := f.correction("refuse-long-correction", refusal.crewReason, refusal.publicNote)
			if _, saveErr := f.service.SaveCorrection(t.Context(), f.actor, input); !errors.Is(saveErr, results.ErrResultsCorrection) {
				t.Fatalf("Results Correction with %s one character over the limit: error = %v, want %v",
					refusal.name, saveErr, results.ErrResultsCorrection)
			}
		})
	}
	f := newTextLimitFixture(t)
	saved, err := f.service.Save(t.Context(), f.actor, f.draft("save-draft-at-character-limits", 10000, 10000, 1000, 100))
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
	f.release(t)
	// The Audit Entry copies the Crew Reason and the public note, so it must
	// hold each at the 10,000-character limit of the Correction.
	corrected, err := f.service.SaveCorrection(t.Context(), f.actor, f.correction("save-correction-at-character-limits", 10000, 10000))
	if err != nil {
		t.Fatalf("save Results Correction at every character limit: %v", err)
	}
	if utf8.RuneCountInString(corrected.Proposal.CrewReason) != 10000 ||
		utf8.RuneCountInString(corrected.Proposal.PublicNote) != 10000 {
		t.Errorf("saved Results Correction text has %d and %d characters, want 10000 each",
			utf8.RuneCountInString(corrected.Proposal.CrewReason), utf8.RuneCountInString(corrected.Proposal.PublicNote))
	}
}

// textLimitFixture is one Event with a standalone Competition Session and a
// Results service, built for one case.
type textLimitFixture struct {
	service      *results.Service
	actor        auth.Account
	eventID      int
	standaloneID int
	publication  results.PublicationHistoryRevision
	model        results.PublicResultsPublication
}

func newTextLimitFixture(t *testing.T) *textLimitFixture {
	t.Helper()
	storage, actor, eventID, _ := openPrizegivingApplicationTest(t)
	now := func() time.Time {
		return time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	}
	_, _, standaloneID := publishWorkspaceSessions(t, storage, actor, eventID, now)
	service, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	return &textLimitFixture{service: service, actor: actor, eventID: eventID, standaloneID: standaloneID}
}

func (f *textLimitFixture) draft(commandID string, reason, explanation, override, unit int) results.SaveInput {
	return results.SaveInput{
		EventID: f.eventID, SessionID: f.standaloneID, CommandID: commandID,
		Disposition:         results.NoPublicResults,
		NoPublicReason:      fourByteText(reason),
		PublicExplanation:   fourByteText(explanation),
		TallyOverrideReason: fourByteText(override),
		Score:               results.ScorePolicy{Type: results.Decimal, Unit: fourByteText(unit)},
	}
}

// release releases the saved draft and loads the publication that a
// Correction builds on.
func (f *textLimitFixture) release(t *testing.T) {
	t.Helper()
	if _, err := f.service.ReleaseStandaloneResults(t.Context(), f.actor, results.ReleaseStandaloneResultsInput{
		EventID: f.eventID, CompetitionSessionID: f.standaloneID, CommandID: "release-character-limit-results",
	}); err != nil {
		t.Fatalf("release standalone Results: %v", err)
	}
	history, err := f.service.GetCorrectionHistory(
		t.Context(), f.actor, f.eventID, results.PublicationScopeStandalone, f.standaloneID,
	)
	if err != nil || len(history.Publications) != 1 {
		t.Fatalf("load standalone publication history: %d publications, error %v", len(history.Publications), err)
	}
	f.publication = history.Publications[0]
	if err = json.Unmarshal([]byte(f.publication.JSON), &f.model); err != nil {
		t.Fatalf("decode standalone publication: %v", err)
	}
	f.model.Items[0].NoPublicResults.Explanation = "Corrected explanation"
}

func (f *textLimitFixture) correction(commandID string, crewReason, publicNote int) results.SaveCorrectionInput {
	return results.SaveCorrectionInput{
		EventID: f.eventID, Scope: results.PublicationScopeStandalone, ScopeSessionID: f.standaloneID,
		CommandID: commandID, BasePublicationRevision: f.publication.Revision,
		PublicationOrder: f.publication.PublicationOrder, Items: f.model.Items,
		Template:   f.publication.Template,
		CrewReason: fourByteText(crewReason), PublicNote: fourByteText(publicNote),
	}
}
