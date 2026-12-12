package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displaystream"
)

// acknowledgeAt reads the frame at at and acknowledges it through the
// route, at the same instant, with the clock offset offset.
func (route timedNoticeRoute) acknowledgeAt(t *testing.T, at time.Time, offset int64) {
	t.Helper()
	response := route.frameAt(t, at)
	if response.Code != http.StatusOK {
		t.Fatalf("frame at %s = %d", at.Format(time.RFC3339), response.Code)
	}
	var frame displayFrameResponse
	if err := json.Unmarshal(response.Body.Bytes(), &frame); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	body, err := json.Marshal(displayAcknowledgmentRequest{
		AcknowledgmentProof: frame.AcknowledgmentProof, ClockOffsetMilliseconds: offset,
		ClockUncertaintyMilliseconds: 20,
	})
	if err != nil {
		t.Fatalf("encode acknowledgment: %v", err)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/display/acknowledgment",
		strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.AddCookie(&http.Cookie{Name: displayCookieName, Value: route.credential})
	acknowledged := httptest.NewRecorder()
	route.mux.mux.ServeHTTP(acknowledged, request)
	if acknowledged.Code != http.StatusNoContent {
		t.Fatalf("acknowledgment at %s = %d, code %q", at.Format(time.RFC3339), acknowledged.Code, jsonCode(t, acknowledged))
	}
}

// deliveryAt returns the delivery state of the Display in the Crew list at
// the instant at.
func (route timedNoticeRoute) deliveryAt(t *testing.T, at time.Time, ledger displays.DeliveryLedger) string {
	t.Helper()
	route.clock.set(at)
	statuses, err := route.installation.Displays().List(t.Context(), route.actor, ledger)
	if err != nil {
		t.Fatalf("list Displays: %v", err)
	}
	for _, found := range statuses {
		if found.ID == route.displayID {
			return found.DeliveryState
		}
	}
	t.Fatalf("Display %d is not listed", route.displayID)
	return ""
}

// restartedLedger has the stream cursor of the hub but no ledger record,
// like the hub of a restarted process before the next acknowledgment.
type restartedLedger struct{ hub *displaystream.Hub }

func (ledger restartedLedger) Cursor() displaystream.Cursor { return ledger.hub.Cursor() }

func (restartedLedger) ContentBoundary(int64) time.Time { return time.Time{} }

// TestCrewListShowsLaggingFromTheContentBoundary guards the delivery state
// at a content boundary (final review, finding 7). The acknowledged frame
// shows a timed Urgent Notice. At its expiry no write advances the stream,
// but the acknowledged content is no longer current, so the Crew list shows
// Lagging until a fresh acknowledgment. Without a ledger record, as after a
// restart, the state follows the stored tuple alone.
func TestCrewListShowsLaggingFromTheContentBoundary(t *testing.T) {
	t.Parallel()
	route := newTimedNoticeRoute(t)
	expiry := boundaryFixtureStart.Add(5 * time.Minute)
	route.acknowledgeAt(t, expiry.Add(-5*time.Second), 5)
	if got := route.deliveryAt(t, expiry.Add(-time.Second), route.tickets); got != displays.DeliveryApplied {
		t.Fatalf("delivery before the boundary = %q, want %q", got, displays.DeliveryApplied)
	}
	position := route.tickets.Cursor().Position
	if got := route.deliveryAt(t, expiry, route.tickets); got != displays.DeliveryLagging {
		t.Errorf("delivery at the boundary = %q, want %q", got, displays.DeliveryLagging)
	}
	if route.tickets.Cursor().Position != position {
		t.Fatal("the stream advanced at the boundary, so the test proves nothing")
	}
	if got := route.deliveryAt(t, expiry, restartedLedger{hub: route.tickets}); got != displays.DeliveryApplied {
		t.Errorf("delivery at the boundary without a ledger record = %q, want %q", got, displays.DeliveryApplied)
	}
	route.acknowledgeAt(t, expiry.Add(time.Second), 5)
	if got := route.deliveryAt(t, expiry.Add(2*time.Second), route.tickets); got != displays.DeliveryApplied {
		t.Errorf("delivery after a fresh acknowledgment = %q, want %q", got, displays.DeliveryApplied)
	}
}

// TestCrewListShowsTheSaturatedClockOffsetAsExcessiveSkew guards the limit
// that the client saturates a clock offset at (final review, finding 9).
// The server accepts an offset of exactly 24 hours in each direction, and
// the Crew list shows the Display as excessively skewed.
func TestCrewListShowsTheSaturatedClockOffsetAsExcessiveSkew(t *testing.T) {
	t.Parallel()
	const day = int64(24 * 60 * 60 * 1000)
	for index, offset := range []int64{day, -day} {
		route := newTimedNoticeRoute(t)
		at := boundaryFixtureStart.Add(time.Duration(index+1) * time.Minute)
		route.acknowledgeAt(t, at, offset)
		if got := route.deliveryAt(t, at, route.tickets); got != displays.DeliveryExcessivelySkewed {
			t.Errorf("delivery with offset %d = %q, want %q", offset, got, displays.DeliveryExcessivelySkewed)
		}
	}
}
