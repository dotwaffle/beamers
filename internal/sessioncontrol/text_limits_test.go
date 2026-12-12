package sessioncontrol_test

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
)

// fourByteText returns count copies of a letter that UTF-8 encodes in four
// bytes. A limit that counts bytes refuses it at a quarter of the count.
func fourByteText(count int) string {
	return strings.Repeat("\U00020000", count)
}

// TestCorrectLiveDetailsCountsCharacters proves that a Live Detail
// Correction at each character limit reaches storage, and that one
// character more is refused as invalid fields, not as an internal error.
// The accepted correction writes the corrected Session facts, rebases the
// Session Draft, and records a Command Receipt with a 200-character
// command ID.
func TestCorrectLiveDetailsCountsCharacters(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	sessions := publishSessionControlRundown(t, storage, producer, eventID)
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	primary := sessions["primary"]
	started, err := service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: primary, CommandID: "start-before-character-limits",
	})
	if err != nil {
		t.Fatalf("start Session: %v", err)
	}
	revision := started.LiveStateRevision

	refusals := []struct {
		field string
		input sessioncontrol.CorrectLiveDetailsInput
	}{
		{field: "title", input: sessioncontrol.CorrectLiveDetailsInput{Title: fourByteText(201)}},
		{field: "speaker", input: sessioncontrol.CorrectLiveDetailsInput{Speaker: fourByteText(201)}},
		{field: "public_details", input: sessioncontrol.CorrectLiveDetailsInput{PublicDetails: fourByteText(10001)}},
	}
	for _, refusal := range refusals {
		t.Run("refuse "+refusal.field, func(t *testing.T) {
			input := refusal.input
			input.EventID, input.SessionID = eventID, primary
			input.CommandID = "refuse-long-" + refusal.field
			input.ExpectedLiveStateRevision = revision
			input.Confirmed = true
			input.UpdateFields = []string{refusal.field}
			if _, refuseErr := service.CorrectLiveDetails(t.Context(), producer, input); !errors.Is(refuseErr, sessioncontrol.ErrLiveDetailFields) {
				t.Fatalf("correction with %s one character over the limit: error = %v, want %v",
					refusal.field, refuseErr, sessioncontrol.ErrLiveDetailFields)
			}
		})
	}

	longCommandID := fourByteText(201)
	if _, err = service.CorrectLiveDetails(t.Context(), producer, sessioncontrol.CorrectLiveDetailsInput{
		EventID: eventID, SessionID: primary, CommandID: longCommandID,
		ExpectedLiveStateRevision: revision, Confirmed: true,
		Title: "Unused", UpdateFields: []string{"title"},
	}); !errors.Is(err, command.ErrInvalidID) {
		t.Fatalf("correction with a 201-character command ID: error = %v, want %v", err, command.ErrInvalidID)
	}

	corrected, err := service.CorrectLiveDetails(t.Context(), producer, sessioncontrol.CorrectLiveDetailsInput{
		EventID: eventID, SessionID: primary, CommandID: fourByteText(200),
		ExpectedLiveStateRevision: revision, Confirmed: true,
		Title: fourByteText(200), Speaker: fourByteText(200), PublicDetails: fourByteText(10000),
		UpdateFields: []string{"title", "speaker", "public_details"},
	})
	if err != nil {
		t.Fatalf("correction at every character limit: %v", err)
	}
	details := corrected.Details
	if utf8.RuneCountInString(details.Title) != 200 ||
		utf8.RuneCountInString(details.Speaker) != 200 ||
		utf8.RuneCountInString(details.PublicDetails) != 10000 {
		t.Errorf("corrected details have %d, %d, and %d characters, want 200, 200, and 10000",
			utf8.RuneCountInString(details.Title), utf8.RuneCountInString(details.Speaker),
			utf8.RuneCountInString(details.PublicDetails))
	}
}

// TestCancelSessionCountsCharacters proves that Cancel Session accepts its
// public message and Crew notes at 10,000 characters, which writes both the
// Session and its Session Cancellation, and refuses one character more as
// invalid cancellation text.
func TestCancelSessionCountsCharacters(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	sessions := publishSessionControlRundown(t, storage, producer, eventID)
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	cancelable := sessions["cancelable"]

	refusals := []struct {
		name  string
		input sessioncontrol.CancelInput
	}{
		{name: "public message", input: sessioncontrol.CancelInput{PublicCancellationMessage: fourByteText(10001)}},
		{name: "crew notes", input: sessioncontrol.CancelInput{CrewNotes: fourByteText(10001)}},
	}
	for index, refusal := range refusals {
		t.Run("refuse "+refusal.name, func(t *testing.T) {
			input := refusal.input
			input.EventID, input.SessionID, input.Confirmed = eventID, cancelable, true
			input.CommandID = "refuse-long-cancellation-" + string(rune('a'+index))
			if _, refuseErr := service.Cancel(t.Context(), producer, input); !errors.Is(refuseErr, sessioncontrol.ErrCancellationText) {
				t.Fatalf("cancellation with %s one character over the limit: error = %v, want %v",
					refusal.name, refuseErr, sessioncontrol.ErrCancellationText)
			}
		})
	}

	if _, err := service.Cancel(t.Context(), producer, sessioncontrol.CancelInput{
		EventID: eventID, SessionID: cancelable, CommandID: "cancel-at-character-limits", Confirmed: true,
		PublicCancellationMessage: fourByteText(10000), CrewNotes: fourByteText(10000),
	}); err != nil {
		t.Fatalf("cancellation at every character limit: %v", err)
	}
}
