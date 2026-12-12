package server

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/displays"
)

// TestDisplayClientForAnUnknownDigestIsCurrentAndUncached guards the upgrade
// path of ADR 0064. A page from an earlier release asks for its own script
// digest. The server answers with the current script, which the page must
// not cache under the earlier digest, so the client's version check can
// start the controlled reload.
func TestDisplayClientForAnUnknownDigestIsCurrentAndUncached(t *testing.T) {
	t.Parallel()
	test := newDisplayFrameTest(t, loopbackListener())

	stale := test.get(t, "/display/assets/"+strings.Repeat("0", 64)+"/client.js", "", nil)
	if stale.Code != http.StatusOK {
		t.Fatalf("stale client status = %d, want %d", stale.Code, http.StatusOK)
	}
	if !bytes.Equal(stale.Body.Bytes(), displays.ClientJavaScript) {
		t.Error("stale client path does not serve the current client")
	}
	if got := stale.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("stale client Cache-Control = %q, want no-store", got)
	}

	current := test.get(t, displays.ClientJavaScriptPath(), "", nil)
	if got := current.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("current client Cache-Control = %q", got)
	}

	for _, path := range []string{
		"/display/assets/" + strings.Repeat("0", 64) + "/display.css",
		"/display/assets/" + strings.Repeat("0", 64) + "/open-sans.ttf",
		"/display/assets/" + strings.Repeat("A", 64) + "/client.js",
		"/display/assets/" + strings.Repeat("0", 63) + "/client.js",
		"/display/assets/" + strings.Repeat("0", 64) + "/other.js",
	} {
		if response := test.get(t, path, "", nil); response.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want %d", path, response.Code, http.StatusNotFound)
		}
	}
}
