package acceptance_test

import (
	"html"
	"maps"
	"net/http"
	"net/url"
	"regexp"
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

const planningPath = "/backstage/events/1/planning"

// addDraftSession adds a Session to the Draft without a Publish and returns
// its ID from the Planning page.
func addDraftSession(t *testing.T, client *http.Client, server *runningServer, title string) int {
	t.Helper()
	rundownClient := connectClient(rundownv1connect.NewRundownServiceClient, client, server.address)
	current, err := rundownClient.GetCrewRundown(
		t.Context(), connect.NewRequest(&rundownv1.GetCrewRundownRequest{EventId: 1}),
	)
	if err != nil {
		t.Fatalf("load Rundown before the Draft Session: %v", err)
	}
	plannedStart := time.Date(2099, 8, 21, 11, 0, 0, 0, time.UTC)
	if _, err = rundownClient.EditDraft(t.Context(), connect.NewRequest(&rundownv1.EditDraftRequest{
		EventId: 1, CommandId: "add-draft-session-" + strings.ToLower(strings.ReplaceAll(title, " ", "-")),
		ExpectedDraftRevision: current.Msg.GetDraftRevision(),
		Sessions: []*rundownv1.SessionDraft{{
			Ref: "draft-only", Title: title,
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
	})); err != nil {
		t.Fatalf("add the Draft Session: %v", err)
	}
	page := getFrontendPage(t, client, server.address, planningPath)
	match := regexp.MustCompile(`Session #(\d+): ` + regexp.QuoteMeta(title)).FindStringSubmatch(page.body)
	if len(match) != 2 {
		t.Fatalf("Planning page does not list the Draft Session")
	}
	id, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatalf("parse Draft Session ID: %v", err)
	}
	return id
}

// deletionFormSessions returns the Session ID of every Draft Session
// deletion form of the page.
func deletionFormSessions(body string) []string {
	var sessions []string
	for _, form := range regexp.MustCompile(`(?s)<form\b.*?</form>`).FindAllString(body, -1) {
		if strings.Contains(form, `name="action" value="delete-draft-session"`) {
			sessions = append(sessions, frontendNamedValues(form, "session_id").Get("session_id"))
		}
	}
	return sessions
}

// draftSessionDetails returns the Planning page details of one Draft
// Session.
func draftSessionDetails(t *testing.T, body string, sessionID int) string {
	t.Helper()
	start := strings.Index(body, "Session #"+strconv.Itoa(sessionID)+": ")
	if start == -1 {
		t.Fatalf("Planning page does not list Session #%d", sessionID)
	}
	start = strings.LastIndex(body[:start], "<details")
	details, _, _ := strings.Cut(body[start:], "</details>")
	return details
}

// TestPlanningDeletesNeverPublishedDraftSessions deletes a Draft-only
// Session, with the refusals of an unconfirmed, a stale, a Published, an
// unknown and a malformed submission.
func TestPlanningDeletesNeverPublishedDraftSessions(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	keynoteID := int(prepareActiveSchedule(t, administrator, server))
	draftID := addDraftSession(t, administrator, server, "Unpublished Workshop")
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	page := getFrontendPage(t, administrator, server.address, planningPath)
	offered := deletionFormSessions(page.body)
	if len(offered) != 1 || offered[0] != strconv.Itoa(draftID) {
		t.Fatalf("Planning page offers deletion for Sessions %v, want only #%d", offered, draftID)
	}
	form := controlFormValues(t, draftSessionDetails(t, page.body, draftID), "delete-draft-session")
	if form.Get("session_id") != strconv.Itoa(draftID) || form.Get("command_id") == "" {
		t.Fatalf("Draft Session deletion form lacks its Session or command")
	}
	form.Set("confirmed", "true")
	id := strconv.Itoa(draftID)
	malformed := map[string]url.Values{
		"repeated session_id": {"session_id": {id, id}},
		"signed session_id":   {"session_id": {"+" + id}},
		"signed revision":     {"expected_draft_revision": {"-1"}},
	}
	for name, change := range malformed {
		values := maps.Clone(form)
		maps.Copy(values, change)
		if answer := postFrontendForm(t, administrator, server.address, planningPath, values); answer.status != http.StatusBadRequest {
			t.Fatalf("Draft Session deletion with a %s = %d", name, answer.status)
		}
	}
	if answer := postFrontendForm(t, administrator, server.address, planningPath+"?confirmed=true", form); answer.status != http.StatusBadRequest {
		t.Fatalf("Draft Session deletion with a query string = %d", answer.status)
	}

	unconfirmed := maps.Clone(form)
	unconfirmed.Del("confirmed")
	refused := postFrontendForm(t, administrator, server.address, planningPath, unconfirmed)
	if refused.status != http.StatusUnprocessableEntity ||
		!strings.Contains(draftSessionDetails(t, refused.body, draftID), "<details open") {
		t.Fatalf("unconfirmed Draft Session deletion = %d %q", refused.status, frontendAlerts(refused.body))
	}
	assertAccessibleFormErrors(t, refused, map[string]string{
		"session-" + strconv.Itoa(draftID) + "-delete-confirmed": "Confirm the deletion.",
	})

	stale := maps.Clone(form)
	revision, err := strconv.Atoi(form.Get("expected_draft_revision"))
	if err != nil || revision == 0 {
		t.Fatalf("Draft revision %q", form.Get("expected_draft_revision"))
	}
	stale.Set("expected_draft_revision", strconv.Itoa(revision-1))
	stale.Set("command_id", "browser-stale-draft-session-deletion")
	if answer := postFrontendForm(t, administrator, server.address, planningPath, stale); answer.status != http.StatusConflict ||
		!strings.Contains(strings.Join(frontendAlerts(answer.body), " "), "Draft changed.") {
		t.Fatalf("stale Draft Session deletion = %d %q", answer.status, frontendAlerts(answer.body))
	}
	published := maps.Clone(form)
	published.Set("session_id", strconv.Itoa(keynoteID))
	published.Set("command_id", "browser-delete-published-session")
	if answer := postFrontendForm(t, administrator, server.address, planningPath, published); answer.status != http.StatusConflict ||
		!strings.Contains(strings.Join(frontendAlerts(answer.body), " "), "Only a never-Published, unreferenced Draft Session can be deleted.") {
		t.Fatalf("deletion of a Published Session = %d %q", answer.status, frontendAlerts(answer.body))
	}
	unknown := maps.Clone(form)
	unknown.Set("session_id", "999")
	unknown.Set("command_id", "browser-delete-unknown-session")
	if answer := postFrontendForm(t, administrator, server.address, planningPath, unknown); answer.status != http.StatusNotFound {
		t.Fatalf("deletion of an unknown Session = %d", answer.status)
	}

	for attempt := range 2 {
		if answer := postFrontendForm(t, administrator, server.address, planningPath, form); answer.status != http.StatusSeeOther {
			t.Fatalf("Draft Session deletion, attempt %d = %d %q", attempt, answer.status, frontendAlerts(answer.body))
		}
	}
	if after := getFrontendPage(t, administrator, server.address, planningPath); strings.Contains(after.body, "Unpublished Workshop") {
		t.Fatalf("Planning page still lists the deleted Draft Session")
	}
	entries, _ := readAuditHistory(t, administrator, server.address)
	outcomes := map[string]int{}
	for _, entry := range entries {
		if entry.Action == "DeleteDraftSession" {
			outcomes[entry.Outcome+" "+entry.Reason]++
		}
	}
	// The stale, the Published and the unknown deletions are each one
	// rejection; the double submit replays.
	if len(outcomes) != 2 || outcomes["Succeeded "] != 1 || outcomes["Rejected "] != 3 {
		t.Fatalf("Draft Session deletion Audit Entries = %v", outcomes)
	}
	server.stop(t)
}

// discardForm returns the Draft discard form of the Planning page.
func discardForm(t *testing.T, body string) string {
	t.Helper()
	for _, form := range regexp.MustCompile(`(?s)<form\b.*?</form>`).FindAllString(body, -1) {
		if strings.Contains(form, `name="action" value="discard-draft-changes"`) {
			return form
		}
	}
	t.Fatalf("Planning page has no Draft discard form")
	return ""
}

// discardChoice returns the change ID of the discard checkbox whose label
// names the text.
func discardChoice(t *testing.T, form, text string) string {
	t.Helper()
	expression := regexp.MustCompile(`(?s)name="change_id" value="(\d+)"[^>]*>\s*([^<]*)`)
	for _, match := range expression.FindAllStringSubmatch(form, -1) {
		if strings.Contains(html.UnescapeString(match[2]), text) {
			return match[1]
		}
	}
	t.Fatalf("Draft discard form offers no change that names %q", text)
	return ""
}

// TestPlanningDiscardsSelectedDraftChanges discards one reversible Draft
// change, with the refusals of an irreversible, an empty, an unconfirmed,
// a stale and a malformed submission.
func TestPlanningDiscardsSelectedDraftChanges(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	keynoteID := prepareActiveSchedule(t, administrator, server)
	draftID := addDraftSession(t, administrator, server, "Unpublished Workshop")
	rundownClient := connectClient(rundownv1connect.NewRundownServiceClient, administrator, server.address)
	current, err := rundownClient.GetCrewRundown(
		t.Context(), connect.NewRequest(&rundownv1.GetCrewRundownRequest{EventId: 1}),
	)
	if err != nil {
		t.Fatalf("load Rundown before the rename: %v", err)
	}
	if _, err = rundownClient.EditDraft(t.Context(), connect.NewRequest(&rundownv1.EditDraftRequest{
		EventId: 1, CommandId: "rename-keynote-in-draft", ExpectedDraftRevision: current.Msg.GetDraftRevision(),
		Sessions: []*rundownv1.SessionDraft{{
			Id: keynoteID, Title: "Draft Keynote Title",
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
		}},
	})); err != nil {
		t.Fatalf("rename the keynote in the Draft: %v", err)
	}
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	page := getFrontendPage(t, administrator, server.address, planningPath)
	form := discardForm(t, page.body)
	if strings.Contains(form, " checked") || !strings.Contains(form, "A new item cannot be discarded; delete it instead.") {
		t.Fatalf("Draft discard form preselects a change or offers no text for a new item")
	}
	rename := discardChoice(t, form, "Draft Keynote Title")
	irreversible := regexp.MustCompile(`data-irreversible-change="(\d+)"`).FindStringSubmatch(form)
	if len(irreversible) != 2 || strings.Contains(form, `name="change_id" value="`+irreversible[1]+`"`) {
		t.Fatalf("Draft discard form offers a checkbox for a new item")
	}
	values := frontendNamedValues(form, "csrf_token", "action", "command_id", "expected_draft_revision")
	values.Set("change_id", rename)
	values.Set("confirmed", "true")
	for name, change := range map[string]url.Values{
		"repeated change_id": {"change_id": {rename, rename}},
		"signed change_id":   {"change_id": {"+" + rename}},
		"repeated confirmed": {"confirmed": {"true", "true"}},
		"signed revision":    {"expected_draft_revision": {"+" + values.Get("expected_draft_revision")}},
	} {
		malformed := maps.Clone(values)
		maps.Copy(malformed, change)
		if answer := postFrontendForm(t, administrator, server.address, planningPath, malformed); answer.status != http.StatusBadRequest {
			t.Fatalf("Draft discard with a %s = %d", name, answer.status)
		}
	}
	if answer := postFrontendForm(t, administrator, server.address, planningPath+"?change_id="+rename, values); answer.status != http.StatusBadRequest {
		t.Fatalf("Draft discard with a query string = %d", answer.status)
	}
	for field, change := range map[string]url.Values{
		"discard-changes":   {"change_id": nil},
		"discard-confirmed": {"confirmed": nil},
	} {
		refusedValues := maps.Clone(values)
		maps.Copy(refusedValues, change)
		refused := postFrontendForm(t, administrator, server.address, planningPath, refusedValues)
		if refused.status != http.StatusUnprocessableEntity {
			t.Fatalf("Draft discard without %s = %d %q", field, refused.status, frontendAlerts(refused.body))
		}
		message := map[string]string{
			"discard-changes": "Choose at least one change to discard.", "discard-confirmed": "Confirm the discard.",
		}[field]
		assertAccessibleFormErrors(t, refused, map[string]string{field: message})
		if strings.Contains(discardForm(t, refused.body), " checked") {
			t.Fatalf("refused Draft discard keeps a selection")
		}
	}
	crafted := maps.Clone(values)
	crafted.Set("change_id", irreversible[1])
	crafted.Set("command_id", "browser-discard-new-session")
	if answer := postFrontendForm(t, administrator, server.address, planningPath, crafted); answer.status != http.StatusConflict ||
		!strings.Contains(strings.Join(frontendAlerts(answer.body), " "), "A change without a prior value cannot be restored") {
		t.Fatalf("discard of a new item = %d %q", answer.status, frontendAlerts(answer.body))
	}
	stale := maps.Clone(values)
	revision, err := strconv.Atoi(values.Get("expected_draft_revision"))
	if err != nil || revision == 0 {
		t.Fatalf("Draft revision %q", values.Get("expected_draft_revision"))
	}
	stale.Set("expected_draft_revision", strconv.Itoa(revision-1))
	stale.Set("command_id", "browser-stale-discard")
	if answer := postFrontendForm(t, administrator, server.address, planningPath, stale); answer.status != http.StatusConflict ||
		!strings.Contains(strings.Join(frontendAlerts(answer.body), " "), "Draft changed.") {
		t.Fatalf("stale Draft discard = %d %q", answer.status, frontendAlerts(answer.body))
	}

	for attempt := range 2 {
		if answer := postFrontendForm(t, administrator, server.address, planningPath, values); answer.status != http.StatusSeeOther {
			t.Fatalf("Draft discard, attempt %d = %d %q", attempt, answer.status, frontendAlerts(answer.body))
		}
	}
	after := getFrontendPage(t, administrator, server.address, planningPath)
	if strings.Contains(after.body, "Draft Keynote Title") ||
		!strings.Contains(after.body, "Session #"+strconv.FormatInt(keynoteID, 10)+": Opening Keynote") ||
		!strings.Contains(after.body, "Session #"+strconv.Itoa(draftID)+": Unpublished Workshop") {
		t.Fatalf("Planning page after the discard does not show the prior title and the kept new Session")
	}
	entries, _ := readAuditHistory(t, administrator, server.address)
	succeeded := 0
	for _, entry := range entries {
		if entry.Action == "DiscardDraftChanges" && entry.Outcome == "Succeeded" {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatalf("Draft discard Audit Entries = %d, want 1", succeeded)
	}
	server.stop(t)
}
