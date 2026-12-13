package sessioncontrol_test

import (
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
)

// TestRevertRecordsTheCorrectedDraftValue pins that a Revert records the
// value that the Draft holds as the prior value of its inverse, also when
// a Live Detail Correction set that value. A Discard of the inverse then
// restores the corrected value, which a later Publish keeps.
func TestRevertRecordsTheCorrectedDraftValue(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	primary := publishSessionControlRundown(t, storage, producer, eventID)["primary"]
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	draftTitle := func() (string, int) {
		t.Helper()
		draft, draftErr := queries.DraftRundown(t.Context(), producer, eventID)
		if draftErr != nil {
			t.Fatalf("read Draft: %v", draftErr)
		}
		for _, session := range draft.Sessions {
			if session.ID == primary {
				return session.Title, draft.DraftRevision
			}
		}
		t.Fatalf("Draft has no Session %d", primary)
		return "", 0
	}
	_, revision := draftTitle()
	edited, err := commands.EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: eventID, CommandID: "retitle-primary", ExpectedDraftRevision: revision,
		Sessions: []rundown.SessionDraftInput{{ID: primary, Title: "Edited Title", UpdateFields: []string{"title"}}},
	})
	if err != nil {
		t.Fatalf("retitle the primary Session: %v", err)
	}
	preview, err := queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("preview the title Publish: %v", err)
	}
	if _, err = commands.Publish(t.Context(), producer, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-edited-title",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish the edited title: %v", err)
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

	_, revision = draftTitle()
	reverted, err := commands.RevertDraftChange(t.Context(), producer, rundown.DraftHistoryInput{
		EventID: eventID, CommandID: "revert-edited-title", ExpectedDraftRevision: revision,
		ChangeIDs: []int{edited.Changes[0].ID},
	})
	if err != nil {
		t.Fatalf("revert the Published title change: %v", err)
	}
	if title, _ := draftTitle(); title != "Primary" {
		t.Fatalf("Draft title after the Revert = %q, want %q", title, "Primary")
	}
	if len(reverted.Changes) != 1 {
		t.Fatalf("Revert changes = %+v, want one inverse", reverted.Changes)
	}
	history, err := queries.DraftHistory(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read Draft history: %v", err)
	}
	if inverse := history.Changes[0].Change; inverse.ID != reverted.Changes[0].ID ||
		inverse.PreviousValueJSON != `"Corrected Title"` {
		t.Fatalf("Revert inverse = %+v, want the corrected title as its prior value", inverse)
	}

	_, revision = draftTitle()
	if _, err = commands.DiscardDraftChanges(t.Context(), producer, rundown.DraftHistoryInput{
		EventID: eventID, CommandID: "discard-title-revert", ExpectedDraftRevision: revision,
		ChangeIDs: []int{reverted.Changes[0].ID},
	}); err != nil {
		t.Fatalf("discard the Revert: %v", err)
	}
	if title, _ := draftTitle(); title != "Corrected Title" {
		t.Fatalf("Draft title after the Discard = %q, want %q", title, "Corrected Title")
	}
	// The Draft matches the corrected Published title, so no title change
	// remains Effective.
	history, err = queries.DraftHistory(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read Draft history after the Discard: %v", err)
	}
	for _, entry := range history.Changes {
		if change := entry.Change; change.Status == "Effective" && change.TargetID == primary && change.FactKey == "title" {
			t.Fatalf("Effective title change %+v after the Discard, want none", change)
		}
	}

	// A Publish of an unrelated change of the Session keeps the corrected
	// Published title.
	_, revision = draftTitle()
	if _, err = commands.EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: eventID, CommandID: "change-primary-speaker", ExpectedDraftRevision: revision,
		Sessions: []rundown.SessionDraftInput{{ID: primary, Speaker: "New Speaker", UpdateFields: []string{"speaker"}}},
	}); err != nil {
		t.Fatalf("change the primary speaker: %v", err)
	}
	preview, err = queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("preview the speaker Publish: %v", err)
	}
	if len(preview.ChangeIDs) != 1 || len(preview.ValidationFailures) != 0 {
		t.Fatalf("speaker Publish preview = %v, %v, want one change", preview.ChangeIDs, preview.ValidationFailures)
	}
	if _, err = commands.Publish(t.Context(), producer, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-speaker",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish the speaker: %v", err)
	}
	crew, err := queries.CrewRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read the Published Rundown: %v", err)
	}
	for _, session := range crew.Sessions {
		if session.ID == primary && (session.Title != "Corrected Title" || session.Speaker != "New Speaker") {
			t.Fatalf("Published Session = %q by %q, want %q by %q", session.Title, session.Speaker, "Corrected Title", "New Speaker")
		}
	}
}
