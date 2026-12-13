package server

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/frontend"
)

// TestRecoveryTokenFormFitsReasonLimit proves that the Administration form
// carries an offline verification reason of 1000 four-byte characters to the
// service, which URL encoding makes 12,000 bytes, and that one character
// more is marked as an error of the reason field.
func TestRecoveryTokenFormFitsReasonLimit(t *testing.T) {
	t.Parallel()
	fixture := openBackstageFormFixture(t)
	participant, err := fixture.installation.Authentication().Accounts().Register(
		t.Context(), "recovery-form-participant", "Recovery Form Participant",
		"recovery form correct horse battery staple",
	)
	if err != nil {
		t.Fatalf("register the recovery participant: %v", err)
	}
	reasonField := frontend.AdministrationFieldID("issue-recovery-token", participant.ID, "reason")
	issue := func(commandID string, count int) (int, int, string) {
		values := url.Values{
			"csrf_token": {fixture.csrf}, "action": {"issue-recovery-token"},
			"command_id": {commandID}, "account_id": {strconv.Itoa(participant.ID)},
			"reason": {fourByteText(count)},
		}
		response := submissionForm(t, fixture.client, fixture.baseURL+"/backstage/administration", values)
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatalf("read Administration response: %v", readErr)
		}
		return response.StatusCode, len(values.Encode()), string(body)
	}
	status, bodyBytes, body := issue("recovery-form-over-limit", 1001)
	// A browser counts UTF-16 code units, so the field allows twice the
	// character limit. The service enforces the limit of 1000 characters.
	if !strings.Contains(body, `maxlength="2000"`) {
		t.Errorf("recovery reason field has no maxlength of 2000 (twice the character limit)")
	}
	if status == http.StatusBadRequest || !strings.Contains(body, `aria-describedby="`+reasonField+`-error"`) {
		t.Fatalf("recovery reason of 1001 characters (%d bytes): status = %d, want the reason field error",
			bodyBytes, status)
	}
	status, bodyBytes, _ = issue("recovery-form-at-limit", 1000)
	if status != http.StatusOK {
		t.Fatalf("recovery reason of 1000 characters (%d bytes): status = %d, want %d",
			bodyBytes, status, http.StatusOK)
	}
}
