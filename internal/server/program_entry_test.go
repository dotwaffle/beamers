package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dotwaffle/beamers/internal/events"
)

func programEntryRequest(t *testing.T, path, token string, headers map[string]string) *http.Request {
	t.Helper()
	request := localRequest(t, path)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	return request
}

// TestProgramStreamRefusesForeignRequestsBeforeOpening pins the Fetch
// Metadata rule of the Program event stream. Opening the stream marks the
// Control Owner connected, so the refusal comes before the stream opens:
// its plain body differs from the refusal of an unknown channel.
func TestProgramStreamRefusesForeignRequestsBeforeOpening(t *testing.T) {
	t.Parallel()
	application, token, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	const path = "http://example.com/crew/program/41/events?event_id=1"
	cases := map[string]struct {
		headers map[string]string
		refused bool
	}{
		"non-browser client":   {},
		"same-origin":          {headers: map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://example.com"}},
		"same-site":            {headers: map[string]string{"Sec-Fetch-Site": "same-site"}, refused: true},
		"cross-site":           {headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, refused: true},
		"user navigation":      {headers: map[string]string{"Sec-Fetch-Site": "none"}, refused: true},
		"foreign Origin":       {headers: map[string]string{"Origin": "http://sibling.example.com"}, refused: true},
		"prefetch":             {headers: map[string]string{"Sec-Purpose": "prefetch;prerender"}, refused: true},
		"legacy prefetch":      {headers: map[string]string{"Purpose": "prefetch"}, refused: true},
		"same-origin prefetch": {headers: map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Purpose": "prefetch"}, refused: true},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			recorder := httptest.NewRecorder()
			application.ServeHTTP(recorder, programEntryRequest(t, path, token, testCase.headers))
			body := strings.TrimSpace(recorder.Body.String())
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", recorder.Code)
			}
			want := "Program stream unavailable"
			if testCase.refused {
				want = "Program stream refused"
			}
			if body != want {
				t.Fatalf("body = %q, want %q", body, want)
			}
		})
	}
}

// TestProgramPageReadsWithoutMutating pins that the Program page no longer
// counts as a mutating read: while a drain refuses mutations, the page is
// still served.
func TestProgramPageReadsWithoutMutating(t *testing.T) {
	t.Parallel()
	application, token, _, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	application.mu.Lock()
	application.rejectMutations = true
	application.mu.Unlock()
	recorder := httptest.NewRecorder()
	application.ServeHTTP(recorder, programEntryRequest(
		t, "http://example.com/crew/program/41?event_id=1", token, nil,
	))
	if recorder.Code == http.StatusServiceUnavailable {
		t.Fatalf("Program page during a drain = %d, want it served as a read", recorder.Code)
	}
}

// TestProgramPageLogsMissingChannelsBelowError keeps a request for a
// Program Channel that does not exist out of the Error log.
func TestProgramPageLogsMissingChannelsBelowError(t *testing.T) {
	t.Parallel()
	_, token, installation, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	administrator, err := installation.Authentication().Sessions().Authenticate(t.Context(), token)
	if err != nil {
		t.Fatalf("authenticate Administrator: %v", err)
	}
	event, err := installation.Events().Create(t.Context(), administrator, events.CreateInput{
		Name: "Missing Channel Event", PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-22",
		Timezone: "UTC", EventLocale: "en-GB", ContentLanguage: "en",
		EventDayBoundary: "06:00", EntryDefaultDisposition: "Included",
		CommandID: "missing-channel-create-event",
	})
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	if _, err = installation.Events().GrantEventAccess(
		t.Context(), administrator, event.ID, administrator.ID, "Producer", "missing-channel-grant-producer",
	); err != nil {
		t.Fatalf("grant Producer: %v", err)
	}
	records := &levelRecorder{}
	handlers := programViewHandlers{
		authentication:     installation.Authentication(),
		service:            installation.ProgramControl(),
		logger:             slog.New(records),
		allowPlaintextCrew: true,
		buildVersion:       "test",
	}
	request := programEntryRequest(
		t, "http://example.com/crew/program/41?event_id="+strconv.Itoa(event.ID), token, nil,
	)
	request.SetPathValue("sessionID", "41")
	recorder := httptest.NewRecorder()
	handlers.view(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("Program page of a missing Session = %d, want %d", recorder.Code, http.StatusForbidden)
	}
	levels := records.levels()
	if len(levels) != 1 || levels[0] >= slog.LevelError {
		t.Fatalf("log levels of a missing Program Channel = %v, want one record below Error", levels)
	}
	if level := programPageLogLevel(errors.New("storage failed")); level != slog.LevelError {
		t.Errorf("storage failure log level = %v, want Error", level)
	}
}

// levelRecorder keeps the level of each log record.
type levelRecorder struct {
	mu     sync.Mutex
	logged []slog.Level
}

func (recorder *levelRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (recorder *levelRecorder) Handle(_ context.Context, record slog.Record) error {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.logged = append(recorder.logged, record.Level)
	return nil
}

func (recorder *levelRecorder) WithAttrs([]slog.Attr) slog.Handler { return recorder }

func (recorder *levelRecorder) WithGroup(string) slog.Handler { return recorder }

func (recorder *levelRecorder) levels() []slog.Level {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return slices.Clone(recorder.logged)
}
