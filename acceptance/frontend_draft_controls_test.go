package acceptance_test

import (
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
