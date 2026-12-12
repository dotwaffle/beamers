package acceptance_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// sessionHistoryPanel returns the Run history panel of the Session in a
// Sessions page body.
func sessionHistoryPanel(t *testing.T, body string, sessionID int64) string {
	t.Helper()
	marker := `id="session-` + strconv.FormatInt(sessionID, 10) + `-history"`
	start := strings.Index(body, marker)
	if start == -1 {
		t.Fatalf("Run history panel of Session #%d not found", sessionID)
	}
	panel, _, closed := strings.Cut(body[start:], "</section>")
	if !closed {
		t.Fatalf("Run history panel of Session #%d has no end", sessionID)
	}
	return panel
}

// TestSessionsPageShowsRunHistory covers the Run history panel of the
// Sessions page: each Run with its Snapshot, each Cancellation with its
// Crew notes, the strict history query, and the panel for an Operator who
// sees no Session list.
func TestSessionsPageShowsRunHistory(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	sessionID := prepareActiveSchedule(t, administrator, server)
	id := strconv.FormatInt(sessionID, 10)
	operations := "/backstage/events/1/operations"
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	page := getFrontendPage(t, administrator, server.address, operations)
	started := postFrontendForm(t, administrator, server.address, operations, url.Values{
		"csrf_token":                   {requireFrontendCSRF(t, page)},
		"action":                       {"start-session"},
		"command_id":                   {"history-start-keynote"},
		"session_id":                   {id},
		"expected_live_state_revision": {"0"},
	})
	if started.status != http.StatusSeeOther {
		t.Fatalf("Start Session = %d %q", started.status, frontendAlerts(started.body))
	}
	page = getFrontendPage(t, administrator, server.address, operations)
	canceled := postFrontendForm(t, administrator, server.address, operations, url.Values{
		"csrf_token":                   {requireFrontendCSRF(t, page)},
		"action":                       {"cancel-session"},
		"command_id":                   {"history-cancel-keynote"},
		"session_id":                   {id},
		"expected_live_state_revision": {"1"},
		"confirmed":                    {"true"},
		"public_cancellation_message":  {"Speaker delayed."},
		"crew_notes":                   {"Move to the next open placement."},
	})
	if canceled.status != http.StatusSeeOther {
		t.Fatalf("Cancel Session = %d %q", canceled.status, frontendAlerts(canceled.body))
	}

	sessions := "/backstage/events/1/sessions"
	list := getFrontendPage(t, administrator, server.address, sessions)
	link := fmt.Sprintf(`href="%s?history=%s#session-%s-history"`, sessions, id, id)
	if list.status != http.StatusOK || !strings.Contains(frontendSessionArticle(t, list.body, sessionID), link) ||
		strings.Contains(list.body, "-history-heading") {
		t.Fatalf("Sessions page without history = %d", list.status)
	}
	shown := getFrontendPage(t, administrator, server.address, sessions+"?history="+id)
	article := frontendSessionArticle(t, shown.body, sessionID)
	panel := sessionHistoryPanel(t, shown.body, sessionID)
	if shown.status != http.StatusOK || !strings.Contains(article, panel) {
		t.Fatalf("Run history = %d, or the panel is outside its Session article", shown.status)
	}
	for _, want := range []string{
		"Opening Keynote", "Original Speaker", "<dd>Canceled</dd>",
		"Speaker delayed.", "Move to the next open placement.", "data-cancellation-id=",
	} {
		if !strings.Contains(panel, want) {
			t.Fatalf("Run history panel lacks %q: %q", want, panel)
		}
	}
	if strings.Count(panel, "data-run-id=") != 1 {
		t.Fatalf("Run history panel = %q, want one Run", panel)
	}

	// A Session that is not in the Event answers like any unknown
	// Backstage target.
	missing := getFrontendPage(t, administrator, server.address, sessions+"?history=999999")
	if missing.status != http.StatusNotFound || !strings.Contains(missing.body, "Page not found") {
		t.Fatalf("Run history of an unknown Session = %d", missing.status)
	}
	for _, query := range []string{
		"history=01", "history=-1", "history=", "history=1e3", "history=" + id + "&history=" + id, "history=%zz",
	} {
		refused := getFrontendPage(t, administrator, server.address, sessions+"?"+query)
		if refused.status != http.StatusBadRequest || strings.Contains(refused.body, "Move to the next") {
			t.Fatalf("Sessions page with %q = %d", query, refused.status)
		}
	}

	// An Operator without a Lane scope sees no Session list, but still gets
	// the Run history of an Event Session.
	operator := provisionOperatorWithLanes(t, administrator, server, nil)
	scoped := getFrontendPage(t, operator, server.address, sessions+"?history="+id)
	panel = sessionHistoryPanel(t, scoped.body, sessionID)
	empty := strings.Index(scoped.body, "No Sessions are available in your Event scope.")
	if scoped.status != http.StatusOK || empty == -1 ||
		strings.Index(scoped.body, panel) > empty || !strings.Contains(panel, "Move to the next open placement.") {
		t.Fatalf("Run history for an Operator without a Lane scope = %d, panel %q", scoped.status, panel)
	}
	server.stop(t)
}

// frontendAlerts returns the alert text of a page, so a failure message
// shows the refusal without the CSRF token of the page.
func frontendAlerts(body string) []string {
	var alerts []string
	for _, part := range strings.Split(body, `role="alert"`)[1:] {
		start := strings.Index(part, ">")
		end := strings.Index(part, "</")
		if start != -1 && end > start {
			alerts = append(alerts, part[start+1:end])
		}
	}
	return alerts
}
