package store

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestResultsCorrectionLifecycleIsAppendOnlyAndReviewBound(t *testing.T) {
	client := openEntTestClient(t)
	installation := &SQLite{client: client}
	event := createSchemaTestEvent(t, client)
	ceremony := createPublishedResultsSession(
		t,
		client,
		event.ID,
		"Ceremony",
		"Prizegiving",
	)
	ctx := hostMaintenanceContext(t.Context())
	now := time.Date(2026, 8, 21, 16, 0, 0, 0, time.UTC)
	params := AppendResultsCorrectionParams{
		EventID: event.ID, Scope: ResultsPublicationPrizegiving,
		ScopeSessionID: ceremony.ID, ExpectedRevision: 0,
		BasePublicationRevision: 3, Status: ResultsCorrectionDraft,
		PublicationOrder: []PrizegivingResultItemRef{{
			Kind: "CompetitionResults", CompetitionSessionID: 9, DisplayOrder: 1,
		}},
		ItemsJSON: `[{"kind":"CompetitionResults"}]`,
		Template: PrizegivingResultsTextTemplate{
			Revision: 2, Source: "{{.EventTitle}}",
		},
		CrewReason: "Correct the published placement.",
		PublicNote: "Placement corrected.", CreatedByAccountID: 7, Now: now,
	}
	transaction := beginCommand(t, installation, ctx)
	draft, err := transaction.AppendResultsCorrection(ctx, params)
	if err != nil {
		t.Fatalf("append Results Correction Draft: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Results Correction Draft: %v", err)
	}
	if draft.Revision != 1 || draft.Status != ResultsCorrectionDraft {
		t.Fatalf("Results Correction Draft = %+v", draft)
	}
	params.ExpectedRevision = 1
	params.Status = ResultsCorrectionReady
	params.Now = now.Add(time.Minute)
	transaction = beginCommand(t, installation, ctx)
	ready, err := transaction.AppendResultsCorrection(ctx, params)
	if err != nil {
		t.Fatalf("append Ready Results Correction: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Ready Results Correction: %v", err)
	}
	if ready.Revision != 2 || ready.Status != ResultsCorrectionReady {
		t.Fatalf("Ready Results Correction = %+v", ready)
	}
	changed := params
	changed.ExpectedRevision = 2
	changed.Status = ResultsCorrectionPublished
	changed.PublicNote = "Changed after review."
	changed.PublishedResultsRevision = 4
	transaction = beginCommand(t, installation, ctx)
	if _, err = transaction.AppendResultsCorrection(
		ctx,
		changed,
	); !errors.Is(err, ErrResultsCorrectionTransition) {
		t.Fatalf("changed reviewed Results Correction error = %v", err)
	}
	if err = transaction.Rollback(); err != nil {
		t.Fatalf("roll back changed Results Correction: %v", err)
	}
	params.ExpectedRevision = 2
	params.Status = ResultsCorrectionPublished
	params.PublishedResultsRevision = 4
	params.Now = now.Add(2 * time.Minute)
	transaction = beginCommand(t, installation, ctx)
	published, err := transaction.AppendResultsCorrection(ctx, params)
	if err != nil {
		t.Fatalf("append Published Results Correction: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Published Results Correction: %v", err)
	}
	if published.Revision != 3 ||
		published.Status != ResultsCorrectionPublished ||
		published.PublishedResultsRevision != 4 {
		t.Fatalf("Published Results Correction = %+v", published)
	}
	loaded, err := installation.LoadResultsCorrection(
		ctx,
		event.ID,
		ResultsPublicationPrizegiving,
		ceremony.ID,
	)
	if err != nil || loaded.Revision != published.Revision {
		t.Fatalf("load Results Correction = %+v, %v", loaded, err)
	}
}

// TestResultsCorrectionTextCountsCharacters proves that the store keeps a
// Crew Reason and a public note of 10,000 four-byte characters each, and
// refuses one character more. The service cannot reach this limit, because
// it copies the same text into an Audit Entry in the same command, and the
// Audit Entry limits it to 1000 characters.
func TestResultsCorrectionTextCountsCharacters(t *testing.T) {
	client := openEntTestClient(t)
	installation := &SQLite{client: client}
	event := createSchemaTestEvent(t, client)
	ceremony := createPublishedResultsSession(t, client, event.ID, "Ceremony", "Prizegiving")
	ctx := hostMaintenanceContext(t.Context())
	fourByteText := func(count int) string { return strings.Repeat("\U00020000", count) }
	params := func(crewReason, publicNote int) AppendResultsCorrectionParams {
		return AppendResultsCorrectionParams{
			EventID: event.ID, Scope: ResultsPublicationPrizegiving,
			ScopeSessionID: ceremony.ID, BasePublicationRevision: 1,
			Status:     ResultsCorrectionDraft,
			ItemsJSON:  `[{"kind":"CompetitionResults"}]`,
			Template:   PrizegivingResultsTextTemplate{Revision: 1, Source: "{{.EventTitle}}"},
			CrewReason: fourByteText(crewReason), PublicNote: fourByteText(publicNote),
			CreatedByAccountID: 7, Now: time.Date(2026, 8, 21, 16, 0, 0, 0, time.UTC),
		}
	}
	for _, refusal := range []struct {
		name                   string
		crewReason, publicNote int
	}{
		{name: "Crew Reason", crewReason: 10001, publicNote: 1},
		{name: "public note", crewReason: 1, publicNote: 10001},
	} {
		transaction := beginCommand(t, installation, ctx)
		if _, err := transaction.AppendResultsCorrection(
			ctx, params(refusal.crewReason, refusal.publicNote),
		); err == nil {
			t.Errorf("Results Correction with a %s of 10001 characters was accepted", refusal.name)
		}
		if err := transaction.Rollback(); err != nil {
			t.Fatalf("roll back refused Results Correction: %v", err)
		}
	}

	transaction := beginCommand(t, installation, ctx)
	appended, err := transaction.AppendResultsCorrection(ctx, params(10000, 10000))
	if err != nil {
		t.Fatalf("append Results Correction at the character limits: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit Results Correction at the character limits: %v", err)
	}
	if utf8.RuneCountInString(appended.CrewReason) != 10000 ||
		utf8.RuneCountInString(appended.PublicNote) != 10000 {
		t.Errorf("appended Results Correction text has %d and %d characters, want 10000 each",
			utf8.RuneCountInString(appended.CrewReason), utf8.RuneCountInString(appended.PublicNote))
	}
}
