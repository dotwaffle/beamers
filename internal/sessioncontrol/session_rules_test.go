package sessioncontrol_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// TestLiveDetailCorrectionChecksTheSessionDraftBeforeItWrites pins that a
// Live Detail Correction checks the Session Draft that it would leave
// before its first write. The broken Draft comes from data that predates
// the rule. The refusal records the rule and the Session, writes nothing
// else, and replays from its receipt.
func TestLiveDetailCorrectionChecksTheSessionDraftBeforeItWrites(t *testing.T) {
	storage, producer, eventID, dataDir := openSessionControlTestIn(t)
	primary := publishSessionControlRundown(t, storage, producer, eventID)["primary"]
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	started, err := service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: primary, CommandID: "start-primary",
	})
	if err != nil {
		t.Fatalf("start the primary Session: %v", err)
	}
	database := filepath.Join(dataDir, "beamers.db")
	if err = storetest.SetSessionDraftMinimumDuration(t.Context(), database, primary, int((240 * time.Hour).Seconds())); err != nil {
		t.Fatalf("break the primary Session Draft: %v", err)
	}
	draftBefore, err := queries.DraftRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read Draft: %v", err)
	}
	input := sessioncontrol.CorrectLiveDetailsInput{
		EventID: eventID, SessionID: primary, CommandID: "correct-primary-title",
		ExpectedLiveStateRevision: started.LiveStateRevision, Confirmed: true,
		Title: "Corrected Title", UpdateFields: []string{"title"},
	}
	requireRule := func(step string, err error) {
		t.Helper()
		var refused *sessioncontrol.LiveDetailRuleError
		if !errors.Is(err, sessioncontrol.ErrLiveDetailFields) || !errors.As(err, &refused) ||
			refused.SessionID != primary || refused.Rule != "minimum_duration" ||
			len(refused.Facts) == 0 || refused.Facts[0] != "minimum_duration" || refused.Message != "must fit within Planned Time" {
			t.Fatalf("%s correction = %v, want the minimum duration refusal of Session %d", step, err, primary)
		}
	}
	_, err = service.CorrectLiveDetails(t.Context(), producer, input)
	requireRule("first", err)
	draftAfter, err := queries.DraftRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read Draft: %v", err)
	}
	if draftAfter.DraftRevision != draftBefore.DraftRevision {
		t.Errorf("Draft revision = %d, want %d", draftAfter.DraftRevision, draftBefore.DraftRevision)
	}
	for _, session := range draftAfter.Sessions {
		if session.ID == primary && session.Title != "Primary" {
			t.Errorf("Draft title = %q, want Primary", session.Title)
		}
	}
	history, err := service.History(t.Context(), producer, eventID, primary)
	if err != nil {
		t.Fatalf("read Session history: %v", err)
	}
	for _, run := range history.Runs {
		if len(run.Amendments) != 0 {
			t.Errorf("Run amendments = %+v, want none", run.Amendments)
		}
	}
	// With a valid Draft a new command succeeds at the same Live State
	// Revision, so the refusal advanced nothing. The same command still
	// replays its refusal.
	if err = storetest.SetSessionDraftMinimumDuration(t.Context(), database, primary, 600); err != nil {
		t.Fatalf("repair the primary Session Draft: %v", err)
	}
	_, err = service.CorrectLiveDetails(t.Context(), producer, input)
	requireRule("replayed", err)
	input.CommandID = "correct-primary-title-again"
	corrected, err := service.CorrectLiveDetails(t.Context(), producer, input)
	if err != nil || corrected.State.LiveStateRevision != started.LiveStateRevision+1 {
		t.Fatalf("correction after the repair = %+v, %v, want the next Live State Revision", corrected, err)
	}
}
