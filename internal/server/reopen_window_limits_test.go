package server

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/attachments"
	"github.com/dotwaffle/beamers/internal/frontend"
)

// TestReopenWindowFormMarksLongReason proves that the Reopen Window form
// marks a reason of more than 1000 characters as an error of the reason
// field, and accepts a reason of 1000 four-byte characters.
func TestReopenWindowFormMarksLongReason(t *testing.T) {
	t.Parallel()
	reasonField := frontend.WorkflowFieldID("create-reopen-window", 7, 0, 0, "reason")
	for _, test := range []struct {
		count     int
		wantError bool
	}{
		{count: attachments.MaxReopenReasonCharacters, wantError: false},
		{count: attachments.MaxReopenReasonCharacters + 1, wantError: true},
	} {
		formErrors := createReopenWindowFormErrors(url.Values{
			"reason": {fourByteText(test.count)}, "expires_at": {"2026-08-21T12:00"},
		}, 7)
		marked := false
		for _, formError := range formErrors {
			marked = marked || formError.FieldID == reasonField
		}
		if marked != test.wantError {
			t.Errorf("Reopen reason of %d characters: reason field marked = %t, want %t (errors %+v)",
				test.count, marked, test.wantError, formErrors)
		}
	}
}

// TestReopenWindowRouteFitsReasonLimit proves that the Reopen Window JSON
// route admits a reason of 1000 four-byte characters, escaped as JSON
// surrogate pairs.
func TestReopenWindowRouteFitsReasonLimit(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	status, bodyBytes := fixture.sendEscapedJSON(t, http.MethodPost,
		"/crew/events/"+strconv.Itoa(fixture.eventID)+"/reopen-windows",
		map[string]any{
			"target_id": fixture.presentationID, "target_type": "Presentation",
			"reason":     fourByteText(attachments.MaxReopenReasonCharacters),
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"command_id": "reopen-limit-create",
		})
	if status != http.StatusCreated {
		t.Fatalf("Reopen Window request of %d bytes: status = %d, want %d", bodyBytes, status, http.StatusCreated)
	}
}
