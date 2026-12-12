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

	"github.com/dotwaffle/beamers/internal/eventthemes"
	"github.com/dotwaffle/beamers/internal/overrides"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/store/storetest"
	"github.com/dotwaffle/beamers/internal/themevalue"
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

// frameBodyAt reads a frame that must succeed.
func (route timedNoticeRoute) frameBodyAt(t *testing.T, at time.Time) displayFrameResponse {
	t.Helper()
	response := route.frameAt(t, at)
	if response.Code != http.StatusOK {
		t.Fatalf("frame at %s = %d, code %q", at.Format(time.RFC3339), response.Code, jsonCode(t, response))
	}
	var body displayFrameResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	return body
}

// okFrameAt reads a frame that must succeed and returns its main markup.
func (route timedNoticeRoute) okFrameAt(t *testing.T, at time.Time) string {
	t.Helper()
	return route.frameBodyAt(t, at).Main
}

// degrade caches the frame at the fixture start, which must show the
// Override kind, then degrades storage.
func (route timedNoticeRoute) degrade(t *testing.T, kind string) {
	t.Helper()
	if main := route.okFrameAt(t, boundaryFixtureStart); !strings.Contains(main, `data-override-kind="`+kind+`"`) {
		t.Fatalf("cached frame does not show the %s", kind)
	}
	route.degradeStorage(t)
}

func (route timedNoticeRoute) degradeStorage(t *testing.T) {
	t.Helper()
	databasePath := filepath.Join(route.dataDir, "beamers.db")
	if err := storetest.FailCommandEvidence(t.Context(), databasePath); err != nil {
		t.Fatalf("fail durable command evidence: %v", err)
	}
	if err := route.installation.Overrides().PrepareEmergencyStorage(t.Context()); err == nil {
		t.Fatal("storage did not degrade")
	}
}

// showsNoOverride fails the test when the frame at at shows an Override or
// does not show the View.
func (route timedNoticeRoute) showsNoOverride(t *testing.T, at time.Time, step string) {
	t.Helper()
	main := route.okFrameAt(t, at)
	if strings.Contains(main, "data-override-kind") || !strings.Contains(main, "Opening Keynote") {
		t.Errorf("frame %s does not show the View without Overrides", step)
	}
}

func (route timedNoticeRoute) showsAlert(t *testing.T, at time.Time, step string) {
	t.Helper()
	if main := route.okFrameAt(t, at); !strings.Contains(main, `data-override-kind="EmergencyAlert"`) {
		t.Fatalf("frame %s does not show the Emergency Alert", step)
	}
}

var eventTarget = overrides.Target{Type: store.DisplayOverrideTargetEvent}

var crewTarget = overrides.Target{Type: store.DisplayOverrideTargetCrew}

// TestDegradedFrameDropsAnExpiredCachedOverride guards the expiry of a
// cached Override at the frame route. While storage is degraded, the frame
// is always the cached state without its expired Overrides. It names the
// next cached expiry as its boundary, and equal content keeps its digest.
func TestDegradedFrameDropsAnExpiredCachedOverride(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	if _, err := route.installation.Overrides().ActivateTechnicalDifficulties(t.Context(), route.actor,
		overrides.TechnicalDifficultiesInput{
			EventID: route.eventID, TargetGroupKey: "stage", Text: "Please stand by",
			DurationSeconds: 600, CommandID: "degraded-timed-difficulties",
		}); err != nil {
		t.Fatalf("activate timed Technical Difficulties: %v", err)
	}
	route.degrade(t, "UrgentNotice")
	noticeExpiry := boundaryFixtureStart.Add(5 * time.Minute)
	difficultiesExpiry := boundaryFixtureStart.Add(10 * time.Minute)

	before := route.frameBodyAt(t, noticeExpiry.Add(-time.Second))
	if before.NextRefreshAt != noticeExpiry.Format(displayFrameTimeLayout) {
		t.Errorf("degraded frame boundary = %q, want the Urgent Notice expiry", before.NextRefreshAt)
	}
	at := route.frameBodyAt(t, noticeExpiry)
	if strings.Contains(at.Main, `data-override-kind="UrgentNotice"`) ||
		!strings.Contains(at.Main, `data-override-kind="TechnicalDifficulties"`) {
		t.Error("degraded frame at the expiry does not show the cached Technical Difficulties in place of the notice")
	}
	if at.NextRefreshAt != difficultiesExpiry.Format(displayFrameTimeLayout) {
		t.Errorf("degraded frame boundary after the notice = %q, want the Technical Difficulties expiry", at.NextRefreshAt)
	}
	later := route.frameBodyAt(t, noticeExpiry.Add(time.Minute))
	if later.Frame.Digest != at.Frame.Digest {
		t.Error("equal degraded content has different digests")
	}
	if before.Frame.Digest == at.Frame.Digest {
		t.Error("the digest did not change when the notice left the screen")
	}
	route.showsNoOverride(t, difficultiesExpiry, "after every cached Override expired")
}

// TestClearedDegradedEmergencyAlertLeavesTheScreenOverExpiredContent runs
// the schedules of the reviews at the route. A degraded Emergency Alert
// covers a cached Urgent Notice that expires. When the alert is cleared, it
// leaves the screen, also when an alert for other Displays follows it
// before the next frame.
func TestClearedDegradedEmergencyAlertLeavesTheScreenOverExpiredContent(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	route.degrade(t, "UrgentNotice")

	route.clock.set(boundaryFixtureStart.Add(time.Minute))
	activated := route.activateEmergency(t, eventTarget, "over-notice", true)
	route.showsAlert(t, boundaryFixtureStart.Add(2*time.Minute), "with the degraded alert")
	expired := boundaryFixtureStart.Add(6 * time.Minute)
	route.showsAlert(t, expired, "over the expired notice")

	route.clearEmergency(t, activated, "over-notice")
	other := route.activateEmergency(t, crewTarget, "crew-only", true)
	route.showsNoOverride(t, expired.Add(time.Minute), "after the clear and an alert for other Displays")
	route.clearEmergency(t, other, "crew-only")
	route.showsNoOverride(t, expired.Add(2*time.Minute), "after both clears")
}

// TestClearedCachedEmergencyAlertNeverReturns guards a durable Emergency
// Alert in the cached state. When it is cleared while storage is degraded,
// later degraded alerts, for other Displays or for this one, never bring
// it back.
func TestClearedCachedEmergencyAlertNeverReturns(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	durable := route.activateEmergency(t, eventTarget, "durable", false)
	route.degrade(t, "EmergencyAlert")

	route.clock.set(boundaryFixtureStart.Add(time.Minute))
	route.clearEmergency(t, durable, "durable")
	route.showsNoOverride(t, boundaryFixtureStart.Add(6*time.Minute), "after the clear of the cached alert")
	other := route.activateEmergency(t, crewTarget, "crew-only", true)
	route.showsNoOverride(t, boundaryFixtureStart.Add(7*time.Minute), "with an alert for other Displays")
	route.clearEmergency(t, other, "crew-only")
	route.showsNoOverride(t, boundaryFixtureStart.Add(8*time.Minute), "after the clear of the other alert")
	own := route.activateEmergency(t, eventTarget, "own", true)
	route.showsAlert(t, boundaryFixtureStart.Add(9*time.Minute), "with a new alert for the Display")
	route.clearEmergency(t, own, "own")
	route.showsNoOverride(t, boundaryFixtureStart.Add(10*time.Minute), "after the clear of the new alert")
}

// activateEventTheme activates an Event Theme Revision and returns its ID.
func (route timedNoticeRoute) activateEventTheme(t *testing.T) int {
	t.Helper()
	service := route.installation.EventThemes()
	revision, err := service.CreateDraft(t.Context(), route.actor, route.eventID, eventthemes.CreateDraftInput{
		Config:    themevalue.EventConfig{Overrides: themevalue.Config{AccentColor: "#ffdf6e"}},
		CommandID: "degraded-event-theme",
	})
	if err != nil {
		t.Fatalf("create Event Theme: %v", err)
	}
	if _, err = service.Activate(t.Context(), route.actor, route.eventID, eventthemes.ActivateInput{
		RevisionID: revision.ID, CommandID: "activate-degraded-event-theme",
	}); err != nil {
		t.Fatalf("activate Event Theme: %v", err)
	}
	return revision.ID
}

func (route timedNoticeRoute) hideEventThemes(t *testing.T) {
	t.Helper()
	route.installation.Displays().InvalidateThemeCache()
	if err := storetest.HideEventThemeRevisions(t.Context(), filepath.Join(route.dataDir, "beamers.db")); err != nil {
		t.Fatalf("hide Event Themes: %v", err)
	}
}

// TestDegradedFrameKeepsTheLastGoodTheme runs the Theme schedule of the
// review at the route. The Theme lookup fails after storage degrades. The
// frames with the degraded alert and after its clear keep the last Theme
// that the Display got, so the cleared alert leaves the screen.
func TestDegradedFrameKeepsTheLastGoodTheme(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	themeID := route.activateEventTheme(t)
	if got := route.frameBodyAt(t, boundaryFixtureStart).Frame.Theme.EventRevision; got != themeID {
		t.Fatalf("healthy frame Event Theme = %d, want %d", got, themeID)
	}
	route.degradeStorage(t)
	route.hideEventThemes(t)

	route.clock.set(boundaryFixtureStart.Add(time.Minute))
	activated := route.activateEmergency(t, eventTarget, "theme", true)
	route.showsAlert(t, boundaryFixtureStart.Add(2*time.Minute), "with the degraded alert")
	route.clearEmergency(t, activated, "theme")
	after := route.frameBodyAt(t, boundaryFixtureStart.Add(6*time.Minute))
	if strings.Contains(after.Main, "data-override-kind") {
		t.Error("frame after the clear still shows an Override")
	}
	if after.Frame.Theme.EventRevision != themeID {
		t.Errorf("degraded frame Event Theme = %d, want the last good %d", after.Frame.Theme.EventRevision, themeID)
	}
}

// TestDegradedFrameWithoutAGoodThemeUsesTheBuiltInTheme covers a Display
// whose Theme never resolved. Its degraded frame uses the built-in Theme.
func TestDegradedFrameWithoutAGoodThemeUsesTheBuiltInTheme(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	route.activateEventTheme(t)
	route.hideEventThemes(t)
	if healthy := route.frameAt(t, boundaryFixtureStart); healthy.Code != http.StatusServiceUnavailable {
		t.Fatalf("healthy frame without its Theme = %d, want %d", healthy.Code, http.StatusServiceUnavailable)
	}
	route.degradeStorage(t)
	degraded := route.frameBodyAt(t, boundaryFixtureStart.Add(time.Minute))
	if degraded.Frame.Theme != (displayFrameTheme{}) {
		t.Errorf("degraded frame Theme = %+v, want the built-in Theme", degraded.Frame.Theme)
	}
	if !strings.Contains(degraded.Main, `data-override-kind="UrgentNotice"`) {
		t.Error("degraded frame does not show the cached state")
	}
}

func (route timedNoticeRoute) activateEmergency(
	t *testing.T,
	target overrides.Target,
	name string,
	nondurable bool,
) overrides.Override {
	t.Helper()
	service := route.installation.Overrides()
	input := overrides.PriorityInput{EventID: route.eventID, Target: target, Text: "Evacuate using marked exits"}
	preview, err := service.PreviewEmergencyAlert(t.Context(), route.actor, input)
	if err != nil {
		t.Fatalf("preview Emergency Alert: %v", err)
	}
	input.PreviewFingerprint, input.Confirmed, input.ConfirmationMethod = preview.ConfirmationFingerprint, true, "Keyboard"
	input.CommandID = "emergency-" + name
	activated, err := service.ActivateEmergencyAlert(t.Context(), route.actor, input)
	if err != nil || activated.Nondurable != nondurable {
		t.Fatalf("activate Emergency Alert = %+v, %v; want nondurable %t", activated, err, nondurable)
	}
	return activated
}

func (route timedNoticeRoute) clearEmergency(t *testing.T, activated overrides.Override, name string) {
	t.Helper()
	if _, err := route.installation.Overrides().Clear(t.Context(), route.actor, overrides.ClearInput{
		EventID: route.eventID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
		CommandID: "clear-emergency-" + name, Confirmed: true, ConfirmationMethod: "Keyboard",
	}); err != nil {
		t.Fatalf("clear Emergency Alert: %v", err)
	}
}
