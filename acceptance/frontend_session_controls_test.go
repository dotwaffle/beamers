package acceptance_test

import (
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	rundownv1 "github.com/dotwaffle/beamers/gen/beamers/rundown/v1"
	"github.com/dotwaffle/beamers/gen/beamers/rundown/v1/rundownv1connect"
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
		if summary := strings.Index(part, "</section>"); strings.HasPrefix(part, ` tabindex`) && summary != -1 {
			end = summary
		}
		if start != -1 && end > start {
			text := frontendMarkup.ReplaceAllString(part[start+1:end], " ")
			alerts = append(alerts, strings.Join(strings.Fields(html.UnescapeString(text)), " "))
		}
	}
	return alerts
}

var frontendMarkup = regexp.MustCompile(`<[^>]*>`)

// controlFormValues returns every hidden field of the page form that posts
// the action.
func controlFormValues(t *testing.T, body, action string) url.Values {
	t.Helper()
	marker := `name="action" value="` + action + `"`
	for _, form := range regexp.MustCompile(`(?s)<form\b.*?</form>`).FindAllString(body, -1) {
		if !strings.Contains(form, marker) {
			continue
		}
		values := make(url.Values)
		hidden := regexp.MustCompile(`type="hidden" name="([^"]+)" value="([^"]*)"`)
		for _, match := range hidden.FindAllStringSubmatch(form, -1) {
			values.Add(match[1], html.UnescapeString(match[2]))
		}
		return values
	}
	t.Fatalf("page has no %s form", action)
	return nil
}

var frontendDateTime = regexp.MustCompile(`datetime="([^"]+)"`)

// firstDateTime returns the first datetime attribute of an HTML fragment.
func firstDateTime(t *testing.T, fragment string) string {
	t.Helper()
	match := frontendDateTime.FindStringSubmatch(fragment)
	if len(match) != 2 {
		t.Fatalf("fragment has no time element")
	}
	return match[1]
}

// containsInstant reports whether a time element of the page names the
// instant, in any time zone.
func containsInstant(t *testing.T, body, instant string) bool {
	t.Helper()
	want, err := time.Parse(time.RFC3339, instant)
	if err != nil {
		t.Fatalf("parse instant %q: %v", instant, err)
	}
	for _, match := range frontendDateTime.FindAllStringSubmatch(body, -1) {
		if got, parseErr := time.Parse(time.RFC3339, match[1]); parseErr == nil && got.Equal(want) {
			return true
		}
	}
	return false
}

// pullForwardChange returns the fragment of the Pull Forward preview that
// lists the moved Session.
func pullForwardChange(t *testing.T, body string, sessionID int64) string {
	t.Helper()
	marker := `data-pull-forward-session="` + strconv.FormatInt(sessionID, 10) + `"`
	start := strings.Index(body, marker)
	if start == -1 {
		t.Fatalf("Pull Forward preview does not list Session #%d", sessionID)
	}
	change, _, _ := strings.Cut(body[start:], "</li>")
	return change
}

// addSoftBoundarySession publishes a Session with Soft Boundaries after the
// Opening Keynote in the same Lane, so an early End can pull it forward.
func addSoftBoundarySession(t *testing.T, client *http.Client, server *runningServer) int64 {
	t.Helper()
	rundownClient := connectClient(rundownv1connect.NewRundownServiceClient, client, server.address)
	current, err := rundownClient.GetCrewRundown(
		t.Context(), connect.NewRequest(&rundownv1.GetCrewRundownRequest{EventId: 1}),
	)
	if err != nil {
		t.Fatalf("load Rundown before the Soft Boundary Session: %v", err)
	}
	plannedStart := time.Date(2099, 8, 21, 9, 0, 0, 0, time.UTC)
	edited, err := rundownClient.EditDraft(t.Context(), connect.NewRequest(&rundownv1.EditDraftRequest{
		EventId: 1, CommandId: "add-lightning-talks",
		ExpectedDraftRevision: current.Msg.GetDraftRevision(),
		Sessions: []*rundownv1.SessionDraft{{
			Ref: "lightning", Title: "Lightning Talks",
			Type:               rundownv1.SessionType_SESSION_TYPE_PRESENTATION,
			AudienceVisibility: rundownv1.AudienceVisibility_AUDIENCE_VISIBILITY_PUBLIC,
			PlannedStart:       timestamppb.New(plannedStart),
			PlannedEnd:         timestamppb.New(plannedStart.Add(time.Hour)),
			TimingPolicy:       rundownv1.TimingPolicy_TIMING_POLICY_FIXED_END,
			MinimumDuration:    durationpb.New(30 * time.Minute),
			StartBoundary:      rundownv1.Boundary_BOUNDARY_SOFT,
			EndBoundary:        rundownv1.Boundary_BOUNDARY_SOFT,
			Lanes: []*rundownv1.TargetRef{{
				Target: &rundownv1.TargetRef_Id{Id: current.Msg.GetLanes()[0].GetId()},
			}},
			Locations: []*rundownv1.TargetRef{{
				Target: &rundownv1.TargetRef_Id{Id: current.Msg.GetLocations()[0].GetId()},
			}},
		}},
	}))
	if err != nil {
		t.Fatalf("add the Soft Boundary Session: %v", err)
	}
	publishEditedDraft(t, rundownClient, edited.Msg, "publish-lightning-talks")
	return crewSessionID(t, rundownClient, "Lightning Talks")
}

func crewSessionID(t *testing.T, client rundownv1connect.RundownServiceClient, title string) int64 {
	t.Helper()
	current, err := client.GetCrewRundown(
		t.Context(), connect.NewRequest(&rundownv1.GetCrewRundownRequest{EventId: 1}),
	)
	if err != nil {
		t.Fatalf("load Rundown: %v", err)
	}
	for _, session := range current.Msg.GetSessions() {
		if session.GetTitle() == title {
			return session.GetId()
		}
	}
	t.Fatalf("Rundown has no Session %q", title)
	return 0
}

// editPublishedSession publishes one change to a Published Session.
func editPublishedSession(
	t *testing.T, client *http.Client, server *runningServer, commandID string, session *rundownv1.SessionDraft,
) {
	t.Helper()
	rundownClient := connectClient(rundownv1connect.NewRundownServiceClient, client, server.address)
	current, err := rundownClient.GetCrewRundown(
		t.Context(), connect.NewRequest(&rundownv1.GetCrewRundownRequest{EventId: 1}),
	)
	if err != nil {
		t.Fatalf("load Rundown before %s: %v", commandID, err)
	}
	edited, err := rundownClient.EditDraft(t.Context(), connect.NewRequest(&rundownv1.EditDraftRequest{
		EventId: 1, CommandId: commandID, ExpectedDraftRevision: current.Msg.GetDraftRevision(),
		Sessions: []*rundownv1.SessionDraft{session},
	}))
	if err != nil {
		t.Fatalf("edit Draft for %s: %v", commandID, err)
	}
	publishEditedDraft(t, rundownClient, edited.Msg, "publish-"+commandID)
}

// TestOperationsPullsForwardLaterSessions ends a Session early, previews
// Pull Forward and confirms it, with the refusals of an unconfirmed, a
// stale, a crafted and a malformed submission.
func TestOperationsPullsForwardLaterSessions(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	keynoteID := prepareActiveSchedule(t, administrator, server)
	keynote := strconv.FormatInt(keynoteID, 10)
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	operations := "/backstage/events/1/operations"
	for _, action := range []string{"start-session", "end-session"} {
		page := getFrontendPage(t, administrator, server.address, operations)
		values := controlFormValues(t, frontendSessionArticle(t, page.body, keynoteID), action)
		if answer := postFrontendForm(t, administrator, server.address, operations, values); answer.status != http.StatusSeeOther {
			t.Fatalf("%s = %d %q", action, answer.status, frontendAlerts(answer.body))
		}
	}
	page := getFrontendPage(t, administrator, server.address, operations)
	previewForm := controlFormValues(t, frontendSessionArticle(t, page.body, keynoteID), "preview-pull-forward")
	// Every later Session of the Lane has a Hard Start Boundary.
	none := postFrontendForm(t, administrator, server.address, operations, previewForm)
	if none.status != http.StatusOK || !strings.Contains(none.body, "No later Session can move.") ||
		strings.Contains(none.body, `name="action" value="pull-forward"`) {
		t.Fatalf("Pull Forward preview without a movable Session = %d", none.status)
	}

	lightningID := addSoftBoundarySession(t, administrator, server)
	lightning := strconv.FormatInt(lightningID, 10)
	page = getFrontendPage(t, administrator, server.address, operations)
	scheduled := firstDateTime(t, frontendSessionArticle(t, page.body, lightningID))

	// Form rules: no query string, no repeated scalar field.
	if answer := postFrontendForm(t, administrator, server.address, operations+"?session_id=1", previewForm); answer.status != http.StatusBadRequest {
		t.Fatalf("Pull Forward preview with a query string = %d", answer.status)
	}
	signed := maps.Clone(previewForm)
	signed.Set("session_id", "+"+keynote)
	if answer := postFrontendForm(t, administrator, server.address, operations, signed); answer.status != http.StatusBadRequest {
		t.Fatalf("Pull Forward preview of a signed Session ID = %d", answer.status)
	}
	preview := postFrontendForm(t, administrator, server.address, operations, previewForm)
	change := pullForwardChange(t, preview.body, lightningID)
	moved := firstDateTime(t, change)
	if preview.status != http.StatusOK || !strings.Contains(change, "Lightning Talks") || moved >= scheduled {
		t.Fatalf("Pull Forward preview = %d, %s moves from %s to %s", preview.status, lightning, scheduled, moved)
	}
	confirm := controlFormValues(t, preview.body, "pull-forward")
	if confirm.Get("session_id") != keynote || confirm.Get("preview_fingerprint") == "" || confirm.Get("command_id") == "" {
		t.Fatalf("Pull Forward form fields %v", slices.Sorted(maps.Keys(confirm)))
	}
	for _, repeated := range []string{"command_id", "confirmed"} {
		values := maps.Clone(confirm)
		values.Set("confirmed", "true")
		values.Add(repeated, values.Get(repeated))
		if answer := postFrontendForm(t, administrator, server.address, operations, values); answer.status != http.StatusBadRequest {
			t.Fatalf("Pull Forward with a repeated %s = %d", repeated, answer.status)
		}
	}
	signedRevision := maps.Clone(confirm)
	signedRevision.Set("confirmed", "true")
	signedRevision.Set("expected_live_state_revision", "+"+confirm.Get("expected_live_state_revision"))
	if answer := postFrontendForm(t, administrator, server.address, operations, signedRevision); answer.status != http.StatusBadRequest {
		t.Fatalf("Pull Forward with a signed revision = %d", answer.status)
	}
	withQuery := maps.Clone(confirm)
	withQuery.Set("confirmed", "true")
	if answer := postFrontendForm(t, administrator, server.address, operations+"?confirmed=true", withQuery); answer.status != http.StatusBadRequest {
		t.Fatalf("Pull Forward with a query string = %d", answer.status)
	}

	// Without confirmation nothing moves, and the fresh form is unchecked.
	unconfirmed := postFrontendForm(t, administrator, server.address, operations, confirm)
	if unconfirmed.status != http.StatusConflict || strings.Contains(unconfirmed.body, `value="true" checked`) {
		t.Fatalf("unconfirmed Pull Forward = %d %q", unconfirmed.status, frontendAlerts(unconfirmed.body))
	}
	assertAccessibleFormErrors(t, unconfirmed, map[string]string{
		"pull-forward-" + keynote + "-confirmed": "Confirm Pull Forward.",
	})
	if after := getFrontendPage(t, administrator, server.address, operations); firstDateTime(t, frontendSessionArticle(t, after.body, lightningID)) != scheduled {
		t.Fatalf("unconfirmed Pull Forward moved Session #%s", lightning)
	}

	// An Operator without the Session's Lane is refused and audited.
	operator := provisionOperatorWithLanes(t, administrator, server, nil)
	operator.CheckRedirect = administrator.CheckRedirect
	operatorPage := getFrontendPage(t, operator, server.address, operations)
	crafted := maps.Clone(confirm)
	crafted.Set("csrf_token", requireFrontendCSRF(t, operatorPage))
	crafted.Set("command_id", "operator-crafted-pull-forward")
	crafted.Set("confirmed", "true")
	if answer := postFrontendForm(t, operator, server.address, operations, crafted); answer.status != http.StatusForbidden {
		t.Fatalf("Pull Forward by an Operator without the Lane = %d", answer.status)
	}

	// A timing change of a moved Session makes the preview stale.
	retimed := time.Date(2099, 8, 21, 9, 30, 0, 0, time.UTC)
	editPublishedSession(t, administrator, server, "retime-lightning-talks", &rundownv1.SessionDraft{
		Id: lightningID, PlannedStart: timestamppb.New(retimed), PlannedEnd: timestamppb.New(retimed.Add(time.Hour)),
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"planned_start", "planned_end"}},
	})
	confirm = controlFormValues(t, unconfirmed.body, "pull-forward")
	confirm.Set("confirmed", "true")
	stale := postFrontendForm(t, administrator, server.address, operations, confirm)
	fresh := controlFormValues(t, stale.body, "pull-forward")
	if stale.status != http.StatusConflict || fresh.Get("command_id") == confirm.Get("command_id") ||
		fresh.Get("preview_fingerprint") == confirm.Get("preview_fingerprint") ||
		strings.Contains(stale.body, `value="true" checked`) {
		t.Fatalf("stale Pull Forward = %d %q", stale.status, frontendAlerts(stale.body))
	}
	assertAccessibleFormErrors(t, stale, map[string]string{
		"pull-forward-" + keynote + "-confirmed": "The timing preview changed; review and confirm Pull Forward again.",
	})
	moved = firstDateTime(t, pullForwardChange(t, stale.body, lightningID))

	// A title-only change does not change the move, so the preview stays
	// valid and the confirmed move is the previewed move.
	editPublishedSession(t, administrator, server, "rename-lightning-talks", &rundownv1.SessionDraft{
		Id: lightningID, Title: "Renamed Lightning Talks",
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	})
	fresh.Set("confirmed", "true")
	for attempt := range 2 {
		if answer := postFrontendForm(t, administrator, server.address, operations, fresh); answer.status != http.StatusSeeOther {
			t.Fatalf("Pull Forward, attempt %d = %d %q", attempt, answer.status, frontendAlerts(answer.body))
		}
	}
	after := getFrontendPage(t, administrator, server.address, operations)
	if got := firstDateTime(t, frontendSessionArticle(t, after.body, lightningID)); got != moved {
		t.Fatalf("Forecast Start after Pull Forward = %s, want %s", got, moved)
	}
	public := getFrontendPage(t, authenticatedClient(t), server.address, "/events/beamconf-2099/schedule/sessions/"+lightning)
	if public.status != http.StatusOK || !containsInstant(t, public.body, moved) {
		t.Fatalf("public Schedule after Pull Forward = %d, lacks %s", public.status, moved)
	}
	entries, _ := readAuditHistory(t, administrator, server.address)
	outcomes := map[string]int{}
	for _, entry := range entries {
		if entry.Action == "PullForward" {
			outcomes[entry.Outcome+" "+entry.Reason]++
		}
	}
	// One entry per command: the double submit replays its receipt.
	if len(outcomes) != 4 || outcomes["Succeeded "] != 1 ||
		outcomes["Rejected session_scope_required"] != 1 ||
		outcomes["Rejected pull_forward_confirmation_required"] != 1 ||
		outcomes["Rejected pull_forward_preview_stale"] != 1 {
		t.Fatalf("Pull Forward Audit Entries = %v", outcomes)
	}
	server.stop(t)
}

// TestOperationsCorrectsLiveDetails corrects a Live Session through its own
// route, with the refusals of an unconfirmed, a stale, an oversized and a
// malformed submission.
func TestOperationsCorrectsLiveDetails(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	keynoteID := prepareActiveSchedule(t, administrator, server)
	keynote := strconv.FormatInt(keynoteID, 10)
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	operations := "/backstage/events/1/operations"
	liveDetails := operations + "/live-details"
	page := getFrontendPage(t, administrator, server.address, operations)
	start := controlFormValues(t, frontendSessionArticle(t, page.body, keynoteID), "start-session")
	if answer := postFrontendForm(t, administrator, server.address, operations, start); answer.status != http.StatusSeeOther {
		t.Fatalf("start-session = %d %q", answer.status, frontendAlerts(answer.body))
	}
	correction := func() url.Values {
		t.Helper()
		current := getFrontendPage(t, administrator, server.address, operations)
		values := controlFormValues(t, frontendSessionArticle(t, current.body, keynoteID), "correct-live-details")
		values.Set("confirmed", "true")
		return values
	}

	form := frontendSessionArticle(t, getFrontendPage(t, administrator, server.address, operations).body, keynoteID)
	for _, field := range []string{"title", "speaker", "public_details"} {
		if !strings.Contains(form, `name="update_fields" value="`+field+`"`) || !strings.Contains(form, `name="`+field+`"`) {
			t.Fatalf("correction form lacks the %s field", field)
		}
	}

	// A body over the Operations limit is refused on the correction route.
	oversized := correction()
	oversized.Set("padding", strings.Repeat("x", 256<<10))
	if answer := postFrontendForm(t, administrator, server.address, liveDetails, oversized); answer.status != http.StatusBadRequest {
		t.Fatalf("256 KiB correction post = %d", answer.status)
	}

	// Form rules: no query string, no repeated scalar field.
	values := correction()
	values.Set("update_fields", "title")
	values.Set("title", "Corrected Keynote")
	if answer := postFrontendForm(t, administrator, server.address, liveDetails+"?update_fields=speaker", values); answer.status != http.StatusBadRequest {
		t.Fatalf("correction with a query string = %d", answer.status)
	}
	for _, repeated := range []string{"command_id", "confirmed", "title"} {
		twice := maps.Clone(values)
		twice.Add(repeated, twice.Get(repeated))
		if answer := postFrontendForm(t, administrator, server.address, liveDetails, twice); answer.status != http.StatusBadRequest {
			t.Fatalf("correction with a repeated %s = %d", repeated, answer.status)
		}
	}
	wrongAction := maps.Clone(values)
	wrongAction.Set("action", "end-session")
	if answer := postFrontendForm(t, administrator, server.address, liveDetails, wrongAction); answer.status != http.StatusBadRequest {
		t.Fatalf("correction route with another action = %d", answer.status)
	}
	if answer := getFrontendPage(t, administrator, server.address, liveDetails); answer.status != http.StatusMethodNotAllowed {
		t.Fatalf("GET correction route = %d", answer.status)
	}
	noFields := maps.Clone(values)
	noFields.Del("update_fields")
	noFields.Set("command_id", "browser-live-details-without-fields")
	if answer := postFrontendForm(t, administrator, server.address, liveDetails, noFields); answer.status != http.StatusUnprocessableEntity {
		t.Fatalf("correction without fields = %d %q", answer.status, frontendAlerts(answer.body))
	} else {
		assertAccessibleFormErrors(t, answer, map[string]string{
			"correct-live-details-" + keynote + "-update-fields": "Choose at least one field;",
		})
	}
	unconfirmed := maps.Clone(values)
	unconfirmed.Del("confirmed")
	refused := postFrontendForm(t, administrator, server.address, liveDetails, unconfirmed)
	if refused.status != http.StatusUnprocessableEntity || strings.Contains(refused.body, "<h3>Corrected Keynote</h3>") {
		t.Fatalf("unconfirmed correction = %d %q", refused.status, frontendAlerts(refused.body))
	}
	assertAccessibleFormErrors(t, refused, map[string]string{
		"correct-live-details-" + keynote + "-confirmed": "Confirm the correction.",
	})
	// The refusal page offers a new command ID and an unchecked form.
	retry := controlFormValues(t, frontendSessionArticle(t, refused.body, keynoteID), "correct-live-details")
	if retry.Get("command_id") == values.Get("command_id") ||
		strings.Contains(frontendSessionArticle(t, refused.body, keynoteID), `value="title" checked`) {
		t.Fatalf("refused correction form reuses its command or its field selection")
	}
	for name, value := range map[string]string{"confirmed": "true", "update_fields": "title", "title": "Corrected Keynote"} {
		retry.Set(name, value)
	}
	retry.Add("update_fields", "speaker")
	retry.Set("speaker", "Corrected Speaker")
	values = retry
	if answer := postFrontendForm(t, administrator, server.address, liveDetails, values); answer.status != http.StatusSeeOther {
		t.Fatalf("title correction = %d %q", answer.status, frontendAlerts(answer.body))
	}
	page = getFrontendPage(t, administrator, server.address, operations)
	if !strings.Contains(frontendSessionArticle(t, page.body, keynoteID), "<h3>Corrected Keynote</h3>") {
		t.Fatalf("Operations row after the correction lacks the corrected title")
	}

	// The stale form of the first correction answers a conflict.
	stale := maps.Clone(values)
	stale.Set("command_id", "browser-stale-live-details-correction")
	if answer := postFrontendForm(t, administrator, server.address, liveDetails, stale); answer.status != http.StatusConflict {
		t.Fatalf("stale correction = %d %q", answer.status, frontendAlerts(answer.body))
	}

	// Ten thousand runes, sent with CRLF line breaks, are stored with LF.
	// With CRLF they would be 10,100 runes, over the limit.
	line := strings.Repeat("x", 99)
	details := strings.Repeat(line+"\r\n", 100)
	long := correction()
	long.Set("update_fields", "public_details")
	long.Set("public_details", details)
	if answer := postFrontendForm(t, administrator, server.address, liveDetails, long); answer.status != http.StatusSeeOther {
		t.Fatalf("long correction = %d %q", answer.status, frontendAlerts(answer.body))
	}
	rundownClient := connectClient(rundownv1connect.NewRundownServiceClient, administrator, server.address)
	current, err := rundownClient.GetCrewRundown(
		t.Context(), connect.NewRequest(&rundownv1.GetCrewRundownRequest{EventId: 1}),
	)
	if err != nil {
		t.Fatalf("load Rundown after the long correction: %v", err)
	}
	for _, session := range current.Msg.GetSessions() {
		if session.GetId() == keynoteID && session.GetPublicDetails() != strings.ReplaceAll(details, "\r\n", "\n") {
			t.Fatalf("stored public details have %d bytes, want LF line breaks", len(session.GetPublicDetails()))
		}
	}

	// The Run history shows each Amendment with its changed field.
	history := getFrontendPage(t, administrator, server.address, "/backstage/events/1/sessions?history="+keynote)
	panel := sessionHistoryPanel(t, history.body, keynoteID)
	if history.status != http.StatusOK || strings.Count(panel, "data-amendment-id=") != 2 ||
		strings.Count(panel, `data-changed-field="title"`) != 1 ||
		strings.Count(panel, `data-changed-field="speaker"`) != 1 ||
		strings.Count(panel, `data-changed-field="public_details"`) != 1 ||
		!strings.Contains(panel, "<dd>Corrected Keynote</dd>") {
		t.Fatalf("Run history after the corrections = %d", history.status)
	}
	server.stop(t)
}

// TestOperationsCapturesThePublicScheduleBaseline previews and captures the
// Public Schedule Baseline of the Active Event and of an Event that is not
// Active, with the refusals of an unconfirmed, a stale, an unacknowledged,
// a repeated, a crafted and a malformed submission.
func TestOperationsCapturesThePublicScheduleBaseline(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	keynoteID := prepareActiveSchedule(t, administrator, server)
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	operations := "/backstage/events/1/operations"
	page := getFrontendPage(t, administrator, server.address, operations)
	previewForm := controlFormValues(t, page.body, "preview-schedule-baseline")
	if answer := postFrontendForm(t, administrator, server.address, operations+"?x=1", previewForm); answer.status != http.StatusBadRequest {
		t.Fatalf("Baseline preview with a query string = %d", answer.status)
	}
	preview := postFrontendForm(t, administrator, server.address, operations, previewForm)
	section := baselineSection(t, preview.body)
	if preview.status != http.StatusOK || !strings.Contains(section, "is the Active Event.") ||
		!strings.Contains(section, `data-baseline-session="`+strconv.FormatInt(keynoteID, 10)+`"`) ||
		strings.Contains(section, `name="acknowledged_event_name"`) {
		t.Fatalf("Baseline preview = %d", preview.status)
	}
	capture := controlFormValues(t, section, "capture-schedule-baseline")
	if capture.Get("fingerprint") == "" || capture.Get("command_id") == "" || capture.Get("published_revision") == "" {
		t.Fatalf("Baseline capture form fields %v", slices.Sorted(maps.Keys(capture)))
	}
	capture.Set("confirmed", "true")
	for name, value := range map[string]string{
		"fingerprint": capture.Get("fingerprint"), "published_revision": "+" + capture.Get("published_revision"),
	} {
		malformed := maps.Clone(capture)
		if name == "fingerprint" {
			malformed.Add(name, value)
		} else {
			malformed.Set(name, value)
		}
		if answer := postFrontendForm(t, administrator, server.address, operations, malformed); answer.status != http.StatusBadRequest {
			t.Fatalf("Baseline capture with a malformed %s = %d", name, answer.status)
		}
	}
	if answer := postFrontendForm(t, administrator, server.address, operations+"?confirmed=true", capture); answer.status != http.StatusBadRequest {
		t.Fatalf("Baseline capture with a query string = %d", answer.status)
	}

	// Without confirmation the handler refuses, and the fresh form is new.
	unconfirmed := maps.Clone(capture)
	unconfirmed.Del("confirmed")
	refused := postFrontendForm(t, administrator, server.address, operations, unconfirmed)
	if refused.status != http.StatusUnprocessableEntity {
		t.Fatalf("unconfirmed Baseline capture = %d %q", refused.status, frontendAlerts(refused.body))
	}
	assertAccessibleFormErrors(t, refused, map[string]string{
		"capture-schedule-baseline-confirmed": "Confirm the capture.",
	})
	if retry := controlFormValues(t, baselineSection(t, refused.body), "capture-schedule-baseline"); retry.Get("command_id") == capture.Get("command_id") ||
		retry.Get("fingerprint") != capture.Get("fingerprint") {
		t.Fatalf("refused Baseline capture does not offer a new command for the same preview")
	}

	// A Published change makes the preview stale.
	editPublishedSession(t, administrator, server, "rename-keynote-before-baseline", &rundownv1.SessionDraft{
		Id: keynoteID, Title: "Renamed Keynote",
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	})
	stale := postFrontendForm(t, administrator, server.address, operations, capture)
	if stale.status != http.StatusConflict || !strings.Contains(baselineSection(t, stale.body), "Renamed Keynote") {
		t.Fatalf("stale Baseline capture = %d %q", stale.status, frontendAlerts(stale.body))
	}
	assertAccessibleFormErrors(t, stale, map[string]string{
		"capture-schedule-baseline-confirmed": "The Public Schedule changed; review the preview and capture again.",
	})
	fresh := controlFormValues(t, baselineSection(t, stale.body), "capture-schedule-baseline")
	if fresh.Get("fingerprint") == capture.Get("fingerprint") || fresh.Get("command_id") == capture.Get("command_id") {
		t.Fatalf("stale Baseline capture does not offer a fresh preview")
	}
	fresh.Set("confirmed", "true")
	for attempt := range 2 {
		if answer := postFrontendForm(t, administrator, server.address, operations, fresh); answer.status != http.StatusSeeOther {
			t.Fatalf("Baseline capture, attempt %d = %d %q", attempt, answer.status, frontendAlerts(answer.body))
		}
	}
	captured := postFrontendForm(t, administrator, server.address, operations, previewForm)
	if section := baselineSection(t, captured.body); captured.status != http.StatusOK ||
		!strings.Contains(section, "The Public Schedule Baseline is captured.") ||
		strings.Contains(section, `value="capture-schedule-baseline"`) {
		t.Fatalf("Baseline preview after the capture = %d", captured.status)
	}
	again := maps.Clone(fresh)
	again.Set("command_id", "browser-repeat-baseline-capture")
	if answer := postFrontendForm(t, administrator, server.address, operations, again); answer.status != http.StatusConflict ||
		!strings.Contains(strings.Join(frontendAlerts(answer.body), " "), "The Public Schedule Baseline is already captured.") {
		t.Fatalf("repeated Baseline capture = %d %q", answer.status, frontendAlerts(answer.body))
	}

	// An Operator sees no Baseline section, and a crafted preview is refused.
	operator := provisionOperatorWithLanes(t, administrator, server, nil)
	operatorPage := getFrontendPage(t, operator, server.address, operations)
	if strings.Contains(operatorPage.body, `id="schedule-baseline"`) {
		t.Fatalf("Operations page shows the Baseline section to an Operator")
	}
	crafted := maps.Clone(previewForm)
	crafted.Set("csrf_token", requireFrontendCSRF(t, operatorPage))
	if answer := postFrontendForm(t, operator, server.address, operations, crafted); answer.status != http.StatusForbidden {
		t.Fatalf("Baseline preview by an Operator = %d", answer.status)
	}

	entries, _ := readAuditHistory(t, administrator, server.address)
	outcomes := map[string]int{}
	for _, entry := range entries {
		if entry.Action == "CapturePublicScheduleBaseline" {
			outcomes[entry.Outcome+" "+entry.Reason]++
		}
	}
	if len(outcomes) != 3 || outcomes["Succeeded "] != 1 || outcomes["Rejected stale_preview"] != 1 ||
		outcomes["Rejected already_captured"] != 1 {
		t.Fatalf("Baseline Audit Entries = %v", outcomes)
	}
	server.stop(t)
}

// TestOperationsCapturesABaselineForAnEventThatIsNotActive requires the
// typed Event name before it captures the baseline of an Event that is not
// Active.
func TestOperationsCapturesABaselineForAnEventThatIsNotActive(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	assertJSONRequest(
		t, administrator, server.address, "/admin/events",
		map[string]string{
			"name": "Revision 2100", "planned_start_date": "2100-09-01",
			"planned_end_date": "2100-09-02", "timezone": "Europe/Berlin",
			"event_locale": "en-GB", "content_language": "en-GB",
			"event_day_boundary": "06:00", "command_id": "create-baseline-event",
		},
		http.StatusCreated,
		"{\"id\":1,\"name\":\"Revision 2100\",\"planned_start_date\":\"2100-09-01\",\"planned_end_date\":\"2100-09-02\",\"timezone\":\"Europe/Berlin\",\"event_locale\":\"en-GB\",\"content_language\":\"en-GB\",\"event_day_boundary\":\"06:00\",\"revision\":1}\n",
	)
	assertJSONRequest(
		t, administrator, server.address, "/admin/events/1/grants",
		map[string]any{"account_id": 1, "role": "Producer", "command_id": "grant-baseline-producer"},
		http.StatusCreated, "{\"event_id\":1,\"account_id\":1,\"role\":\"Producer\"}\n",
	)
	operations := "/backstage/events/1/operations"
	page := getFrontendPage(t, administrator, server.address, operations)
	preview := postFrontendForm(t, administrator, server.address, operations,
		controlFormValues(t, page.body, "preview-schedule-baseline"))
	section := baselineSection(t, preview.body)
	if preview.status != http.StatusOK || !strings.Contains(section, "is not the Active Event.") ||
		!strings.Contains(section, `name="acknowledged_event_name"`) {
		t.Fatalf("Baseline preview of an Event that is not Active = %d", preview.status)
	}
	capture := controlFormValues(t, section, "capture-schedule-baseline")
	capture.Set("confirmed", "true")
	capture.Set("acknowledged_event_name", "Revision 2099")
	refused := postFrontendForm(t, administrator, server.address, operations, capture)
	if refused.status != http.StatusUnprocessableEntity {
		t.Fatalf("Baseline capture with another Event name = %d %q", refused.status, frontendAlerts(refused.body))
	}
	assertAccessibleFormErrors(t, refused, map[string]string{
		"capture-schedule-baseline-acknowledged-event-name": "Type the Event name exactly as shown.",
	})
	if strings.Contains(refused.body, `value="Revision 2099"`) {
		t.Fatalf("refused Baseline capture keeps the typed Event name")
	}
	retry := controlFormValues(t, baselineSection(t, refused.body), "capture-schedule-baseline")
	retry.Set("confirmed", "true")
	retry.Set("acknowledged_event_name", "Revision 2100")
	if answer := postFrontendForm(t, administrator, server.address, operations, retry); answer.status != http.StatusSeeOther {
		t.Fatalf("Baseline capture with the Event name = %d %q", answer.status, frontendAlerts(answer.body))
	}
	server.stop(t)
}

// baselineSection returns the Public Schedule Baseline section of the
// Operations page.
func baselineSection(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, `<section id="schedule-baseline">`)
	if start == -1 {
		t.Fatalf("Operations page has no Baseline section")
	}
	section, _, _ := strings.Cut(body[start:], "</section>")
	return section
}
