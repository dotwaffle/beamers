package frontend

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
)

// TestReversibleMatchesTheStoreRule pins that a change is reversible only
// with a recorded prior value, as the store requires: a creation records
// none, and a fact set from nothing records null.
func TestReversibleMatchesTheStoreRule(t *testing.T) {
	for previous, want := range map[string]bool{
		"":          false,
		"null":      false,
		`"Keynote"`: true,
		"false":     true,
		`{"id": 1}`: true,
	} {
		if got := reversible(rundown.DraftChange{PreviousValueJSON: previous}); got != want {
			t.Errorf("reversible(%q) = %t, want %t", previous, got, want)
		}
	}
}

// TestTimingPagesRenderFullPrecisionInstants pins the machine-readable
// timing of the Run history and the Operations page. The datetime of the
// Actual Start, the Actual End, the Target adjustment and the Forecast end
// keeps the sub-second part of the stored instant.
func TestTimingPagesRenderFullPrecisionInstants(t *testing.T) {
	event := events.Event{ID: 1, Timezone: "Europe/Berlin", EventLocale: "en-GB"}
	actualStart := time.Date(2099, 8, 21, 8, 0, 0, 123456789, time.UTC)
	actualEnd := time.Date(2099, 8, 21, 8, 59, 59, 500000000, time.UTC)
	adjustedAt := time.Date(2099, 8, 21, 8, 30, 1, 1000, time.UTC)
	forecastEnd := time.Date(2099, 8, 21, 9, 0, 1, 987654321, time.UTC)

	var history bytes.Buffer
	if err := SessionHistory(BackstageSessionsPage{
		Event: event,
		History: &SessionHistoryPanel{SessionID: 1, History: sessioncontrol.HistoryResult{
			Runs: []sessioncontrol.RunHistory{
				{ID: 1, ActualStart: actualStart, ActualEnd: &actualEnd, TargetAdjustedAt: adjustedAt},
				{ID: 2, ActualStart: actualStart},
			},
		}},
	}).Render(t.Context(), &history); err != nil {
		t.Fatalf("render Run history: %v", err)
	}
	for _, want := range []string{
		`datetime="2099-08-21T08:00:00.123456789Z"`,
		`datetime="2099-08-21T08:59:59.5Z"`,
		`<dd data-target-adjusted-at><time data-event-time datetime="2099-08-21T08:30:01.000001Z"`,
	} {
		if !strings.Contains(history.String(), want) {
			t.Errorf("Run history lacks %s: %s", want, history.String())
		}
	}
	if got := strings.Count(history.String(), "Target adjusted at"); got != 1 {
		t.Errorf("Run history shows %d Target adjustments, want one for the adjusted Run", got)
	}

	var operations bytes.Buffer
	if err := Operations(OperationsPage{
		Event: event,
		Rundown: rundown.CrewRundown{Sessions: []rundown.CrewSession{
			{ID: 1, Title: "Live", Lifecycle: rundown.SessionLive, ForecastStart: actualStart, ForecastEnd: forecastEnd},
		}},
	}).Render(t.Context(), &operations); err != nil {
		t.Fatalf("render Operations page: %v", err)
	}
	if want := `<p data-forecast-end><span>Forecast end </span><time data-event-time datetime="2099-08-21T09:00:01.987654321Z"`; !strings.Contains(operations.String(), want) {
		t.Errorf("Operations page lacks %s: %s", want, operations.String())
	}
}
