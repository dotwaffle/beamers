package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/events"
)

type themePreviewTest struct {
	handler      http.Handler
	sessionToken string
	eventID      int
	otherEventID int
}

// newThemePreviewTest creates an Event that the Administrator produces,
// and another Event without any grant.
func newThemePreviewTest(t *testing.T) themePreviewTest {
	t.Helper()
	app, sessionToken, installation, _ := newDiagnosticsTestApplication(t, loopbackListener())
	actor, err := installation.Authentication().Sessions().Authenticate(t.Context(), sessionToken)
	if err != nil {
		t.Fatalf("authenticate Administrator: %v", err)
	}
	create := func(name string) int {
		t.Helper()
		event, createErr := installation.Events().Create(t.Context(), actor, events.CreateInput{
			Name: name, PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-22",
			Timezone: "UTC", EventLocale: "en-GB", ContentLanguage: "en",
			EventDayBoundary: "06:00", EntryDefaultDisposition: "Included",
			CommandID: "preview-create-" + strings.ToLower(strings.ReplaceAll(name, " ", "-")),
		})
		if createErr != nil {
			t.Fatalf("create Event %s: %v", name, createErr)
		}
		return event.ID
	}
	// The protection headers come from the interface policy, which wraps
	// the application as the listener does.
	test := themePreviewTest{
		handler: protectInterfaces(app, interfacePolicy{
			logger: slog.New(slog.DiscardHandler), listenerAddress: loopbackListener(),
		}),
		sessionToken: sessionToken,
	}
	test.eventID = create("Preview Event")
	test.otherEventID = create("Other Event")
	if _, err = installation.Events().GrantEventAccess(
		t.Context(), actor, test.eventID, actor.ID, "Producer", "preview-grant-producer",
	); err != nil {
		t.Fatalf("grant Producer: %v", err)
	}
	return test
}

func (test themePreviewTest) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: test.sessionToken})
	response := httptest.NewRecorder()
	test.handler.ServeHTTP(response, request)
	return response
}

func framingHeaders(response *httptest.ResponseRecorder) (frameAncestors, frameOptions string) {
	for directive := range strings.SplitSeq(response.Header().Get("Content-Security-Policy"), ";") {
		if value, found := strings.CutPrefix(strings.TrimSpace(directive), "frame-ancestors "); found {
			frameAncestors = value
		}
	}
	return frameAncestors, response.Header().Get("X-Frame-Options")
}

// TestOnlyASuccessfulThemePreviewAllowsSameOriginFraming guards the one
// framing exception of ADR 0064. A successful Display Theme Preview allows
// this origin to frame it. Its errors, and every other page, refuse every
// frame.
func TestOnlyASuccessfulThemePreviewAllowsSameOriginFraming(t *testing.T) {
	t.Parallel()
	test := newThemePreviewTest(t)
	base := "/backstage/events/" + strconv.Itoa(test.eventID) + "/theme"

	preview := test.get(t, base+"/display-preview?revision=0&variant=event-overview")
	if preview.Code != http.StatusOK {
		t.Fatalf("Theme Preview status = %d: %s", preview.Code, preview.Body.String())
	}
	if ancestors, options := framingHeaders(preview); ancestors != "'self'" || options != "SAMEORIGIN" {
		t.Errorf("Theme Preview framing = %q, %q; want 'self', SAMEORIGIN", ancestors, options)
	}
	if got := preview.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Theme Preview Cache-Control = %q, want no-store", got)
	}
	body := preview.Body.String()
	if !strings.Contains(body, displays.StylesheetPath()) || strings.Contains(body, "<script") {
		t.Error("Theme Preview is not the Display document without script")
	}
	if !strings.Contains(preview.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Error("Theme Preview lost the rest of its content security policy")
	}

	other := "/backstage/events/" + strconv.Itoa(test.otherEventID) + "/theme"
	for _, refused := range []struct {
		name   string
		path   string
		status int
	}{
		{"unknown variant", base + "/display-preview?revision=0&variant=stage-timer", http.StatusBadRequest},
		{"bad revision", base + "/display-preview?revision=-1", http.StatusBadRequest},
		{"unknown revision", base + "/display-preview?revision=999", http.StatusNotFound},
		{"no grant", other + "/display-preview?revision=0", http.StatusForbidden},
		{"no Revision", base + "/display-preview", http.StatusBadRequest},
		{"unknown Event", "/backstage/events/999/theme/display-preview?revision=0", http.StatusForbidden},
		{"Event Theme page", base, http.StatusOK},
	} {
		response := test.get(t, refused.path)
		if response.Code != refused.status {
			t.Errorf("%s status = %d, want %d", refused.name, response.Code, refused.status)
		}
		if ancestors, options := framingHeaders(response); ancestors != "'none'" || options != "DENY" {
			t.Errorf("%s framing = %q, %q; want 'none', DENY", refused.name, ancestors, options)
		}
	}

	page := test.get(t, base)
	if page.Code != http.StatusOK ||
		!strings.Contains(page.Body.String(), `sandbox="allow-same-origin"`) ||
		strings.Contains(page.Body.String(), "allow-scripts") ||
		!strings.Contains(page.Body.String(), "/display-preview?revision=0&amp;variant=event-overview") {
		t.Errorf("Event Theme page does not embed the sandboxed Theme Preview: %d", page.Code)
	}
}
