package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

// timedNoticeRoute is a boundary fixture with a timed Urgent Notice that
// expires five minutes after the fixture start, behind the real frame route.
type timedNoticeRoute struct {
	*boundaryFixture
	mux *routeMux
}

func newTimedNoticeRoute(t *testing.T) timedNoticeRoute {
	t.Helper()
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
	return timedNoticeRoute{boundaryFixture: fixture, mux: mux}
}

func (route timedNoticeRoute) frameAt(t *testing.T, at time.Time) *httptest.ResponseRecorder {
	t.Helper()
	route.clock.set(at)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/display/frame", http.NoBody)
	request.AddCookie(&http.Cookie{Name: displayCookieName, Value: route.credential})
	response := httptest.NewRecorder()
	route.mux.mux.ServeHTTP(response, request)
	return response
}

// okFrameAt reads a frame that must succeed and returns its main markup.
func (route timedNoticeRoute) okFrameAt(t *testing.T, at time.Time) string {
	t.Helper()
	response := route.frameAt(t, at)
	if response.Code != http.StatusOK {
		t.Fatalf("frame at %s = %d, code %q", at.Format(time.RFC3339), response.Code, jsonCode(t, response))
	}
	var body displayFrameResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	return body.Main
}

// degrade caches the frame at the fixture start, then degrades storage.
func (route timedNoticeRoute) degrade(t *testing.T) {
	t.Helper()
	if main := route.okFrameAt(t, boundaryFixtureStart); !strings.Contains(main, `data-override-kind="UrgentNotice"`) {
		t.Fatal("cached frame does not show the Urgent Notice")
	}
	databasePath := filepath.Join(route.dataDir, "beamers.db")
	if err := storetest.FailCommandEvidence(t.Context(), databasePath); err != nil {
		t.Fatalf("fail durable command evidence: %v", err)
	}
	if err := route.installation.Overrides().PrepareEmergencyStorage(t.Context()); err == nil {
		t.Fatal("storage did not degrade")
	}
}

// TestDegradedFrameRefusesAnExpiredCachedUrgentNotice guards the expiry of
// a cached Override at the frame route. The cached state cannot show what
// replaces an expired Urgent Notice, so the route answers 503
// display_frame_unavailable and the Display keeps its frame.
func TestDegradedFrameRefusesAnExpiredCachedUrgentNotice(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	route.degrade(t)
	expiry := boundaryFixtureStart.Add(5 * time.Minute)
	route.okFrameAt(t, expiry.Add(-time.Second))
	after := route.frameAt(t, expiry)
	if after.Code != http.StatusServiceUnavailable {
		t.Fatalf("degraded frame at the expiry = %d, want %d", after.Code, http.StatusServiceUnavailable)
	}
	if code := jsonCode(t, after); code != codeDisplayFrameUnavail {
		t.Errorf("degraded frame at the expiry code = %q, want %q", code, codeDisplayFrameUnavail)
	}
}

// TestClearedDegradedEmergencyAlertLeavesTheScreenOverExpiredContent runs
// the schedule of the final review at the route. A degraded Emergency Alert
// covers a cached Urgent Notice that expires. When the alert is cleared,
// the Display gets a frame without the alert and without the expired
// notice, not 503 with the alert left on screen.
func TestClearedDegradedEmergencyAlertLeavesTheScreenOverExpiredContent(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	route.degrade(t)

	route.clock.set(boundaryFixtureStart.Add(time.Minute))
	activated := route.activateDegradedEmergency(t, overrides.Target{Type: store.DisplayOverrideTargetEvent}, "over-notice")
	if main := route.okFrameAt(t, boundaryFixtureStart.Add(2*time.Minute)); !strings.Contains(main, `data-override-kind="EmergencyAlert"`) {
		t.Fatal("frame does not show the degraded Emergency Alert")
	}
	expired := boundaryFixtureStart.Add(6 * time.Minute)
	if main := route.okFrameAt(t, expired); !strings.Contains(main, `data-override-kind="EmergencyAlert"`) {
		t.Fatal("Emergency Alert does not cover the expired cached notice")
	}

	route.clearDegradedEmergency(t, activated, "over-notice")
	main := route.okFrameAt(t, expired.Add(time.Minute))
	if strings.Contains(main, "data-override-kind") || !strings.Contains(main, "Opening Keynote") {
		t.Errorf("frame after the clear does not show the View without the alert and the expired notice")
	}
}

// TestClearedDegradedEmergencyAlertOfOtherDisplaysKeepsTheRefusal covers
// the limit of the exception. An alert that never targeted the Display was
// never on its screen, so its clear does not lift the 503 rule.
func TestClearedDegradedEmergencyAlertOfOtherDisplaysKeepsTheRefusal(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	route.degrade(t)
	route.clock.set(boundaryFixtureStart.Add(time.Minute))
	activated := route.activateDegradedEmergency(t, overrides.Target{Type: store.DisplayOverrideTargetCrew}, "crew-only")
	route.clearDegradedEmergency(t, activated, "crew-only")
	after := route.frameAt(t, boundaryFixtureStart.Add(6*time.Minute))
	if after.Code != http.StatusServiceUnavailable || jsonCode(t, after) != codeDisplayFrameUnavail {
		t.Errorf("frame over the expired notice = %d, want 503 %s", after.Code, codeDisplayFrameUnavail)
	}
}

func (route timedNoticeRoute) activateDegradedEmergency(
	t *testing.T,
	target overrides.Target,
	name string,
) overrides.Override {
	t.Helper()
	service := route.installation.Overrides()
	input := overrides.PriorityInput{EventID: route.eventID, Target: target, Text: "Evacuate using marked exits"}
	preview, err := service.PreviewEmergencyAlert(t.Context(), route.actor, input)
	if err != nil {
		t.Fatalf("preview degraded Emergency Alert: %v", err)
	}
	input.PreviewFingerprint, input.Confirmed, input.ConfirmationMethod = preview.ConfirmationFingerprint, true, "Keyboard"
	input.CommandID = "degraded-emergency-" + name
	activated, err := service.ActivateEmergencyAlert(t.Context(), route.actor, input)
	if err != nil || !activated.Nondurable {
		t.Fatalf("activate degraded Emergency Alert = %+v, %v", activated, err)
	}
	return activated
}

func (route timedNoticeRoute) clearDegradedEmergency(t *testing.T, activated overrides.Override, name string) {
	t.Helper()
	if _, err := route.installation.Overrides().Clear(t.Context(), route.actor, overrides.ClearInput{
		EventID: route.eventID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
		CommandID: "clear-degraded-emergency-" + name, Confirmed: true, ConfirmationMethod: "Keyboard",
	}); err != nil {
		t.Fatalf("clear degraded Emergency Alert: %v", err)
	}
}
