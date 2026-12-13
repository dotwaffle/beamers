package server

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"

	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/frontend"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
)

// capacityOperations drives the Session commands of the capacity soak
// through the Operations page forms, as crew do. The forms answer 303, so
// the timing of a command is read from the pages after it: the Live state
// revision and the Forecast End from the Operations page, and the Actual
// Start and the Target adjustment time from the Run history.
type capacityOperations struct {
	client    *http.Client
	origin    string
	eventID   int
	sessionID int
	csrfToken string
}

var (
	capacityCSRFInput      = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
	capacityFingerprint    = regexp.MustCompile(`name="preview_fingerprint" value="([^"]*)"`)
	capacityForecastEnd    = regexp.MustCompile(`<p data-forecast-end>.*?datetime="([^"]+)"`)
	capacityTargetAdjusted = regexp.MustCompile(`<dd data-target-adjusted-at><time[^>]*datetime="([^"]+)"`)
	capacityActualStart    = regexp.MustCompile(`(?s)<dt>Actual Start</dt>\s*<dd><time[^>]*datetime="([^"]+)"`)
	capacityRunHistory     = regexp.MustCompile(`(?s)<div data-run-id="\d+">.*?</dl>`)
)

// newCapacityOperations reads the CSRF token of the Operations page once.
// The client must keep the CSRF cookie that the page sets.
func newCapacityOperations(
	ctx context.Context,
	client *http.Client,
	origin string,
	eventID, sessionID int,
) (*capacityOperations, error) {
	driver := &capacityOperations{client: client, origin: origin, eventID: eventID, sessionID: sessionID}
	page, err := driver.get(ctx, driver.operationsPath())
	if err != nil {
		return nil, err
	}
	match := capacityCSRFInput.FindStringSubmatch(page)
	if match == nil {
		return nil, errors.New("Operations page has no CSRF token")
	}
	driver.csrfToken = match[1]
	return driver, nil
}

func (driver *capacityOperations) operationsPath() string {
	return fmt.Sprintf("/backstage/events/%d/operations", driver.eventID)
}

func (driver *capacityOperations) historyPath() string {
	return fmt.Sprintf("/backstage/events/%d/sessions?history=%d", driver.eventID, driver.sessionID)
}

func (driver *capacityOperations) get(ctx context.Context, path string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, driver.origin+path, http.NoBody)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "text/html")
	return driver.do(request, http.StatusOK)
}

func (driver *capacityOperations) post(ctx context.Context, values url.Values, want int) (string, error) {
	values.Set("csrf_token", driver.csrfToken)
	values.Set("session_id", strconv.Itoa(driver.sessionID))
	request, err := http.NewRequestWithContext(
		ctx, http.MethodPost, driver.origin+driver.operationsPath(),
		strings.NewReader(values.Encode()),
	)
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "text/html")
	return driver.do(request, want)
}

func (driver *capacityOperations) do(request *http.Request, want int) (string, error) {
	response, err := driver.client.Do(request)
	if err != nil {
		return "", err
	}
	body, readErr := io.ReadAll(response.Body)
	if err := errors.Join(readErr, response.Body.Close()); err != nil {
		return "", err
	}
	if response.StatusCode != want {
		return "", fmt.Errorf("%s %s = %d, want %d", request.Method, request.URL.Path, response.StatusCode, want)
	}
	return string(body), nil
}

// start posts the Start form of the Session.
func (driver *capacityOperations) start(ctx context.Context, commandID string) error {
	_, err := driver.post(ctx, url.Values{
		"action": {"start-session"}, "command_id": {commandID},
		"expected_live_state_revision": {"0"},
	}, http.StatusSeeOther)
	return err
}

// previewAdjustTarget posts the Adjust Target preview of a custom
// adjustment and returns the preview fingerprint of its confirmation form.
func (driver *capacityOperations) previewAdjustTarget(
	ctx context.Context,
	revision int64,
	adjustment time.Duration,
) (string, error) {
	page, err := driver.post(ctx, url.Values{
		"action": {"preview-adjust-target"}, "adjustment": {adjustment.String()},
		"expected_live_state_revision": {strconv.FormatInt(revision, 10)},
	}, http.StatusOK)
	if err != nil {
		return "", err
	}
	match := capacityFingerprint.FindStringSubmatch(page)
	if match == nil {
		return "", errors.New("adjust Target preview has no fingerprint")
	}
	return html.UnescapeString(match[1]), nil
}

// adjustTarget posts the confirmed Adjust Target form of a custom
// adjustment.
func (driver *capacityOperations) adjustTarget(
	ctx context.Context,
	commandID string,
	revision int64,
	adjustment time.Duration,
	fingerprint string,
) error {
	_, err := driver.post(ctx, url.Values{
		"action": {"adjust-target"}, "command_id": {commandID},
		"expected_live_state_revision": {strconv.FormatInt(revision, 10)},
		"adjustment":                   {adjustment.String()},
		"preview_fingerprint":          {fingerprint}, "confirmed": {"true"},
		"hard_boundary_confirmed": {"true"},
	}, http.StatusSeeOther)
	return err
}

// capacityLiveTiming is the timing of the Live Session that the pages show
// after a command.
type capacityLiveTiming struct {
	revision    int64
	forecastEnd time.Time
	actualStart time.Time
	adjustedAt  time.Time
}

// readTiming reads the Live state revision and the Forecast End from the
// Operations page, and the Actual Start and the Target adjustment time of
// the latest Run from the Run history.
func (driver *capacityOperations) readTiming(ctx context.Context) (capacityLiveTiming, error) {
	page, err := driver.get(ctx, driver.operationsPath())
	if err != nil {
		return capacityLiveTiming{}, err
	}
	timing, err := capacityOperationsTiming(page, driver.sessionID)
	if err != nil {
		return capacityLiveTiming{}, err
	}
	history, err := driver.get(ctx, driver.historyPath())
	if err != nil {
		return capacityLiveTiming{}, err
	}
	timing.actualStart, timing.adjustedAt, err = capacityRunTiming(history)
	return timing, err
}

// capacityOperationsTiming extracts the Live state revision and the
// Forecast End of one Session from the Operations page.
func capacityOperationsTiming(page string, sessionID int) (capacityLiveTiming, error) {
	start := strings.Index(page, `id="session-`+strconv.Itoa(sessionID)+`"`)
	if start < 0 {
		return capacityLiveTiming{}, fmt.Errorf("Operations page has no Session %d", sessionID)
	}
	article, _, _ := strings.Cut(page[start:], "</article>")
	revision := regexp.MustCompile(`revision <code>(\d+)</code>`).FindStringSubmatch(article)
	forecast := capacityForecastEnd.FindStringSubmatch(article)
	if revision == nil || forecast == nil {
		return capacityLiveTiming{}, fmt.Errorf("Operations page lacks the revision or Forecast End of Session %d", sessionID)
	}
	value, err := strconv.ParseInt(revision[1], 10, 64)
	if err != nil {
		return capacityLiveTiming{}, err
	}
	forecastEnd, err := time.Parse(time.RFC3339Nano, forecast[1])
	return capacityLiveTiming{revision: value, forecastEnd: forecastEnd}, err
}

// capacityRunTiming extracts the Actual Start and the Target adjustment
// time of the latest Run from the Run history panel. The adjustment time
// is zero before the first adjustment.
func capacityRunTiming(page string) (actualStart, adjustedAt time.Time, err error) {
	runs := capacityRunHistory.FindAllString(page, -1)
	if len(runs) == 0 {
		return time.Time{}, time.Time{}, errors.New("run history has no Run")
	}
	latest := runs[len(runs)-1]
	start := capacityActualStart.FindStringSubmatch(latest)
	if start == nil {
		return time.Time{}, time.Time{}, errors.New("run history has no Actual Start")
	}
	if actualStart, err = time.Parse(time.RFC3339Nano, start[1]); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if adjusted := capacityTargetAdjusted.FindStringSubmatch(latest); adjusted != nil {
		adjustedAt, err = time.Parse(time.RFC3339Nano, adjusted[1])
	}
	return actualStart, adjustedAt, err
}

// TestCapacityOperationsReadsPageTiming pins the capacity soak's page
// readers to the rendered pages. The soak measures Display timer drift
// against these values, so they must keep the stored sub-second instants.
func TestCapacityOperationsReadsPageTiming(t *testing.T) {
	t.Parallel()
	event := events.Event{ID: 1, Timezone: "Europe/Berlin", EventLocale: "en-GB"}
	actualStart := time.Date(2099, 8, 21, 8, 0, 0, 123456789, time.UTC)
	adjustedAt := time.Date(2099, 8, 21, 8, 30, 1, 1000, time.UTC)
	forecastEnd := time.Date(2099, 8, 21, 9, 0, 1, 987654321, time.UTC)
	render := func(component templ.Component) string {
		t.Helper()
		var output strings.Builder
		if err := component.Render(t.Context(), &output); err != nil {
			t.Fatalf("render page: %v", err)
		}
		return output.String()
	}

	operationsPage := render(frontend.Operations(frontend.OperationsPage{
		Event: event,
		Rundown: rundown.CrewRundown{Sessions: []rundown.CrewSession{
			{ID: 7, Title: "Other", Lifecycle: rundown.SessionLive, LiveStateRevision: 2, ForecastEnd: adjustedAt},
			{ID: 12, Title: "Live", Lifecycle: rundown.SessionLive, LiveStateRevision: 9, ForecastEnd: forecastEnd},
		}},
	}))
	timing, err := capacityOperationsTiming(operationsPage, 12)
	if err != nil {
		t.Fatalf("read Operations timing: %v", err)
	}
	if timing.revision != 9 || !timing.forecastEnd.Equal(forecastEnd) {
		t.Errorf("Operations timing = revision %d Forecast End %s, want 9 and %s",
			timing.revision, timing.forecastEnd, forecastEnd)
	}

	history := func(adjusted time.Time) string {
		return render(frontend.SessionHistory(frontend.BackstageSessionsPage{
			Event: event,
			History: &frontend.SessionHistoryPanel{SessionID: 12, History: sessioncontrol.HistoryResult{
				Runs: []sessioncontrol.RunHistory{
					{ID: 1, ActualStart: actualStart.Add(-time.Hour), TargetAdjustedAt: adjustedAt.Add(-time.Hour)},
					{ID: 2, ActualStart: actualStart, TargetAdjustedAt: adjusted},
				},
			}},
		}))
	}
	start, adjusted, err := capacityRunTiming(history(adjustedAt))
	if err != nil || !start.Equal(actualStart) || !adjusted.Equal(adjustedAt) {
		t.Errorf("Run timing = %s, %s, %v; want the latest Run %s, %s", start, adjusted, err, actualStart, adjustedAt)
	}
	if _, adjusted, err = capacityRunTiming(history(time.Time{})); err != nil || !adjusted.IsZero() {
		t.Errorf("Run timing before an adjustment = %s, %v; want zero", adjusted, err)
	}
}

// TestCapacityFreshnessEndsWhenTheCacheTakesTheETag pins the public
// freshness measurement of the soak. The cache can refresh while the
// command loop still waits for the Display fanout and reads the timing
// pages; the latency must end at that refresh, not when the observer
// starts.
func TestCapacityFreshnessEndsWhenTheCacheTakesTheETag(t *testing.T) {
	t.Parallel()
	origin := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("ETag", `"after"`)
		_, _ = response.Write([]byte("schedule"))
	}))
	t.Cleanup(origin.Close)
	cache := newCapacityScheduleCache(origin.URL, origin.Client())
	cache.etagValue = `"before"`

	committed := time.Now()
	cache.mu.Lock()
	err := cache.refresh(t.Context())
	cache.mu.Unlock()
	if err != nil {
		t.Fatalf("refresh the capacity Schedule cache: %v", err)
	}
	etag, changedAt := cache.etagChange()
	if etag != `"after"` || changedAt.Before(committed) {
		t.Fatalf("cache ETag = %s taken at %s, want the new ETag after %s", etag, changedAt, committed)
	}
	const readDelay = 300 * time.Millisecond
	time.Sleep(readDelay)

	results := make(chan capacityFreshnessResult, 1)
	observeCapacityFreshness(t.Context(), cache, `"before"`, committed, results)
	result := <-results
	if result.err != nil {
		t.Fatalf("observe freshness: %v", result.err)
	}
	if want := changedAt.Sub(committed); result.latency != want || result.latency >= readDelay {
		t.Errorf("freshness latency = %s, want %s from the ETag change", result.latency, want)
	}
}
