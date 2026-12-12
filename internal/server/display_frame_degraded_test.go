package server

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/dotwaffle/beamers/internal/store/storetest"
)

// TestDisplayFrameServesTheCachedStateWhileStorageIsDegraded guards the
// degraded path of the frame route (ADR 0042, ADR 0064). A Display whose
// state the server read before storage degraded keeps getting frames. A
// Display without such a state gets 503 display_frame_unavailable in the
// JSON form, never a frame that the server cannot prove.
func TestDisplayFrameServesTheCachedStateWhileStorageIsDegraded(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())
	before := test.frame(t, "left")

	databasePath := filepath.Join(test.application.config.DataDir, "beamers.db")
	if err := storetest.FailCommandEvidence(t.Context(), databasePath); err != nil {
		t.Fatalf("fail durable command evidence: %v", err)
	}
	if err := test.application.installation.Overrides().PrepareEmergencyStorage(t.Context()); err == nil {
		t.Fatal("storage did not degrade")
	}

	during := test.frame(t, "left")
	if during.Frame.Digest != before.Frame.Digest {
		t.Errorf("degraded frame digest = %q, want the cached state %q", during.Frame.Digest, before.Frame.Digest)
	}
	if during.AcknowledgmentProof == "" {
		t.Error("degraded frame has no acknowledgment proof")
	}

	unknown := test.get(t, "/display/frame", test.credentials["right"], nil)
	if unknown.Code != http.StatusServiceUnavailable {
		t.Fatalf("uncached Display frame status = %d, want %d", unknown.Code, http.StatusServiceUnavailable)
	}
	if code := jsonCode(t, unknown); code != codeDisplayFrameUnavail {
		t.Errorf("uncached Display frame code = %q, want %q", code, codeDisplayFrameUnavail)
	}
}
