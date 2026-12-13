package sessioncontrol_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/command"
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
			refused.SessionID != primary || refused.Rule != "minimum_duration" || refused.Corrected ||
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

// TestPublishChecksTheCorrectedDetails pins that a Publish checks a
// Session with its effective Published details: a Live Detail Correction
// that the selection does not clear replaces the Published title. The
// Published title here breaks the title rule, as data from before the
// rule can, and the corrected title is valid, so a Publish of an
// unrelated change succeeds and keeps the correction.
func TestPublishChecksTheCorrectedDetails(t *testing.T) {
	storage, producer, eventID, dataDir := openSessionControlTestIn(t)
	primary := publishSessionControlRundown(t, storage, producer, eventID)["primary"]
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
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
	corrected, err := service.CorrectLiveDetails(t.Context(), producer, sessioncontrol.CorrectLiveDetailsInput{
		EventID: eventID, SessionID: primary, CommandID: "correct-primary-title",
		ExpectedLiveStateRevision: started.LiveStateRevision, Confirmed: true,
		Title: "Corrected Title", UpdateFields: []string{"title"},
	})
	if err != nil {
		t.Fatalf("correct the Live title: %v", err)
	}
	if _, err = service.End(t.Context(), producer, sessioncontrol.EndInput{
		EventID: eventID, SessionID: primary, CommandID: "end-primary",
		ExpectedLiveStateRevision: corrected.State.LiveStateRevision,
	}); err != nil {
		t.Fatalf("end the primary Session: %v", err)
	}
	if err = storetest.SetLatestPublishedSessionFact(t.Context(), filepath.Join(dataDir, "beamers.db"),
		primary, "title", "Broken\x07Title"); err != nil {
		t.Fatalf("break the Published title: %v", err)
	}
	draft, err := queries.DraftRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read Draft: %v", err)
	}
	var plannedEnd time.Time
	for _, session := range draft.Sessions {
		if session.ID == primary {
			plannedEnd = session.PlannedEnd
		}
	}
	if _, err = commands.EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: eventID, CommandID: "extend-primary", ExpectedDraftRevision: draft.DraftRevision,
		Sessions: []rundown.SessionDraftInput{{ID: primary, PlannedEnd: plannedEnd.Add(10 * time.Minute), UpdateFields: []string{"planned_end"}}},
	}); err != nil {
		t.Fatalf("extend the primary Session: %v", err)
	}
	preview, err := queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("preview the Publish: %v", err)
	}
	if len(preview.ValidationFailures) != 0 {
		t.Fatalf("Publish preview failures = %q, want none", preview.ValidationFailures)
	}
	if _, err = commands.Publish(t.Context(), producer, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-extension",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish the extension: %v", err)
	}
	crew, err := queries.CrewRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read the Published Rundown: %v", err)
	}
	for _, session := range crew.Sessions {
		if session.ID == primary && session.Title != "Corrected Title" {
			t.Errorf("Published title = %q, want the kept correction", session.Title)
		}
	}
}

// TestLiveDetailCorrectionNamesTheRuleOfACorrectedValue pins that a
// corrected value that breaks a Session rule refuses with the rule and
// the fact, marked as a corrected value, keeps the sentinel, and replays
// with the same details. Only a broken Session Draft gets Planning advice.
func TestLiveDetailCorrectionNamesTheRuleOfACorrectedValue(t *testing.T) {
	storage, producer, eventID, _ := openSessionControlTestIn(t)
	primary := publishSessionControlRundown(t, storage, producer, eventID)["primary"]
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	started, err := service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: primary, CommandID: "start-primary",
	})
	if err != nil {
		t.Fatalf("start the primary Session: %v", err)
	}
	input := sessioncontrol.CorrectLiveDetailsInput{
		EventID: eventID, SessionID: primary, CommandID: "correct-primary-newline",
		ExpectedLiveStateRevision: started.LiveStateRevision, Confirmed: true,
		Title: "Opening\nTalk", UpdateFields: []string{"title"},
	}
	for _, step := range []string{"first", "replayed"} {
		_, err = service.CorrectLiveDetails(t.Context(), producer, input)
		var refused *sessioncontrol.LiveDetailRuleError
		if !errors.Is(err, sessioncontrol.ErrLiveDetailFields) || !errors.As(err, &refused) ||
			refused.SessionID != primary || refused.Rule != "title" || refused.Fact() != "title" || !refused.Corrected ||
			refused.Message != "must be 1 to 200 characters without control characters" {
			t.Fatalf("%s correction = %#v (%v), want the title refusal of the corrected value", step, refused, err)
		}
		if command.Replayed(err) != (step == "replayed") {
			t.Errorf("%s correction Replayed = %t", step, command.Replayed(err))
		}
	}
}
