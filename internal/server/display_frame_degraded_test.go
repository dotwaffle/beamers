package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/overrides"
	"github.com/dotwaffle/beamers/internal/store"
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

// TestDegradedFrameRefusesAnExpiredCachedUrgentNotice guards the expiry of
// a cached Override at the frame route. The cached state cannot show what
// replaces an expired Urgent Notice, so the route answers 503
// display_frame_unavailable and the Display keeps its frame.
func TestDegradedFrameRefusesAnExpiredCachedUrgentNotice(t *testing.T) {
	t.Parallel()
	fixture := newBoundaryFixture(t, "location-signage")
	fixture.clock.set(boundaryFixtureStart)
	if _, err := fixture.installation.Overrides().ActivateUrgentNotice(t.Context(), fixture.actor, overrides.PriorityInput{
		EventID: fixture.eventID, Target: overrides.Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Doors close soon", Presentation: "Replace", DurationSeconds: 300,
		CommandID: "degraded-timed-urgent-notice",
	}); err != nil {
		t.Fatalf("activate timed Urgent Notice: %v", err)
	}
	mux := newRouteMux()
	if err := registerDisplayFrameRoutes(
		mux, fixture.installation.Displays(), fixture.tickets,
		slog.New(slog.DiscardHandler), loopbackListener(), nil,
	); err != nil {
		t.Fatalf("register Display frame routes: %v", err)
	}
	frameAt := func(at time.Time) *httptest.ResponseRecorder {
		t.Helper()
		fixture.clock.set(at)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/display/frame", http.NoBody)
		request.AddCookie(&http.Cookie{Name: displayCookieName, Value: fixture.credential})
		response := httptest.NewRecorder()
		mux.mux.ServeHTTP(response, request)
		return response
	}
	if cached := frameAt(boundaryFixtureStart); cached.Code != http.StatusOK {
		t.Fatalf("frame before degraded storage = %d, code %q", cached.Code, jsonCode(t, cached))
	}

	databasePath := filepath.Join(fixture.dataDir, "beamers.db")
	if err := storetest.FailCommandEvidence(t.Context(), databasePath); err != nil {
		t.Fatalf("fail durable command evidence: %v", err)
	}
	if err := fixture.installation.Overrides().PrepareEmergencyStorage(t.Context()); err == nil {
		t.Fatal("storage did not degrade")
	}

	expiry := boundaryFixtureStart.Add(5 * time.Minute)
	if before := frameAt(expiry.Add(-time.Second)); before.Code != http.StatusOK {
		t.Fatalf("degraded frame before the expiry = %d, code %q", before.Code, jsonCode(t, before))
	}
	after := frameAt(expiry)
	if after.Code != http.StatusServiceUnavailable {
		t.Fatalf("degraded frame at the expiry = %d, want %d", after.Code, http.StatusServiceUnavailable)
	}
	if code := jsonCode(t, after); code != codeDisplayFrameUnavail {
		t.Errorf("degraded frame at the expiry code = %q, want %q", code, codeDisplayFrameUnavail)
	}
}
