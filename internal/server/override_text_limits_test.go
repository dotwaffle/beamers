package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/store"
)

// sendEscapedJSON sends value as a JSON request in which every four-byte
// letter is escaped as a surrogate pair, 12 bytes for each character. It
// returns the status and the request body length.
func (fixture backstageFormFixture) sendEscapedJSON(
	t *testing.T,
	method, path string,
	value any,
) (status, bodyBytes int) {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode %s request: %v", path, err)
	}
	encoded = bytes.ReplaceAll(encoded, []byte("\U00020000"), []byte(`\ud840\udc00`))
	request, err := http.NewRequestWithContext(t.Context(), method, fixture.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("create %s request: %v", path, err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := fixture.client.Do(request)
	if err != nil {
		t.Fatalf("send %s request: %v", path, err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response.StatusCode, len(encoded)
}

// TestDisplayOverrideRoutesFitCharacterLimits proves that each Display
// Override JSON route that carries text admits text of 2,000 four-byte
// characters, escaped as JSON surrogate pairs.
func TestDisplayOverrideRoutesFitCharacterLimits(t *testing.T) {
	fixture := openBackstageFormFixture(t)
	preflight, err := fixture.installation.Activation().Preflight(
		t.Context(), fixture.administrator, fixture.eventID,
	)
	if err != nil || len(preflight.Blockers) != 0 {
		t.Fatalf("preflight Override limit Event: %d blockers, error %v", len(preflight.Blockers), err)
	}
	if _, err = fixture.installation.Activation().Activate(
		t.Context(), fixture.administrator, activation.ActivateInput{
			EventID: fixture.eventID, CommandID: "override-limit-activate-event",
			Confirmation: preflight.Confirmation,
		},
	); err != nil {
		t.Fatalf("activate Override limit Event: %v", err)
	}
	text := fourByteText(store.MaxDisplayOverrideTextCharacters)
	base := "/crew/events/" + strconv.Itoa(fixture.eventID)
	requests := []struct {
		name, method, path string
		body               map[string]any
	}{
		{
			name: "configure Stage Messages", method: http.MethodPatch,
			path: base + "/stage-message-configuration",
			body: map[string]any{
				"default_duration_seconds": 60, "expected_revision": 0,
				"command_id": "override-limit-configure",
				"presets":    []map[string]any{{"key": "wrap", "text": text, "target_group_key": "venue"}},
			},
		},
		{
			name: "preview Stage Message", method: http.MethodPost, path: base + "/stage-messages/preview",
			body: map[string]any{"text": text, "target_group_key": "venue", "until_cleared": true},
		},
		{
			name: "send Stage Message", method: http.MethodPost, path: base + "/stage-messages",
			body: map[string]any{
				"text": text, "target_group_key": "venue", "until_cleared": true,
				"command_id": "override-limit-stage-message",
			},
		},
		{
			name: "preview Technical Difficulties", method: http.MethodPost,
			path: base + "/technical-difficulties/preview",
			body: map[string]any{"text": text, "target_group_key": "venue", "until_cleared": true},
		},
		{
			name: "activate Technical Difficulties", method: http.MethodPost,
			path: base + "/technical-difficulties",
			body: map[string]any{
				"text": text, "target_group_key": "venue", "until_cleared": true,
				"command_id": "override-limit-technical-difficulties",
			},
		},
		{
			name: "preview Urgent Notice", method: http.MethodPost, path: base + "/urgent-notices/preview",
			body: map[string]any{
				"text": text, "target": map[string]any{"type": "Event"},
				"presentation": "Overlay", "until_cleared": true,
			},
		},
	}
	for _, request := range requests {
		t.Run(request.name, func(t *testing.T) {
			status, bodyBytes := fixture.sendEscapedJSON(t, request.method, request.path, request.body)
			if status != http.StatusOK {
				t.Fatalf("%s request of %d bytes: status = %d, want %d",
					request.name, bodyBytes, status, http.StatusOK)
			}
		})
	}
}

// TestEmergencyQueryCountsTextCharacters proves that the Emergency Alert
// confirmation page accepts a message of 2,000 four-byte characters, and
// marks one character more as an error of the message field.
func TestEmergencyQueryCountsTextCharacters(t *testing.T) {
	for _, test := range []struct {
		count     int
		wantField string
	}{
		{count: store.MaxDisplayOverrideTextCharacters, wantField: ""},
		{count: store.MaxDisplayOverrideTextCharacters + 1, wantField: "emergency-text"},
	} {
		query := url.Values{"text": {fourByteText(test.count)}, "target_type": {"Event"}}
		request := httptest.NewRequestWithContext(
			t.Context(), http.MethodGet, "/crew/events/1/emergency-alerts/confirmation?"+query.Encode(), nil,
		)
		_, _, field, message := emergencyQueryInput(1, request)
		if field != test.wantField {
			t.Errorf("Emergency message of %d characters: field = %q (%s), want %q",
				test.count, field, message, test.wantField)
		}
	}
}
