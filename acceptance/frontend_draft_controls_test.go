package acceptance_test

import (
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
)

const planningPath = "/backstage/events/1/planning"

// addDraftSession adds a Session to the Draft without a Publish and returns
// its ID from the Planning page.
func addDraftSession(t *testing.T, client *http.Client, server *runningServer, title string) int {
	t.Helper()
	page := getFrontendPage(t, client, server.address, planningPath)
	plannedStart := time.Date(2099, 8, 21, 11, 0, 0, 0, time.UTC)
	planningDraft(t, client, server.address, 1,
		"add-draft-session-"+strings.ToLower(strings.ReplaceAll(title, " ", "-")),
		planningSession{
			Title: title, Type: "Presentation", Visibility: "Public",
			Start: plannedStart, End: plannedStart.Add(time.Hour),
			TimingPolicy: "FixedEnd", MinimumDuration: 30 * time.Minute,
			StartBoundary: "Soft", EndBoundary: "Soft",
			LaneID:     planningStructureID(t, page.body, "session_lane_id", "Main Lane"),
			LocationID: planningStructureID(t, page.body, "session_location_id", "Main Hall"),
			Timezone:   "Europe/Berlin",
		}.values(t),
	)
	page = getFrontendPage(t, client, server.address, planningPath)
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
	editDraftSession(t, administrator, server, "rename-keynote-in-draft", keynoteID,
		url.Values{"session_title": {"Draft Keynote Title"}})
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
	if strings.Contains(discardForm(t, after.body), "Draft Keynote Title") ||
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

// editDraftSession applies one Draft edit to a Session through its
// Planning editor and returns the change ID.
func editDraftSession(
	t *testing.T, client *http.Client, server *runningServer, commandID string, sessionID int64, overrides url.Values,
) int64 {
	t.Helper()
	changes := planningEditSession(t, client, server.address, sessionID, commandID, overrides)
	if len(changes) != 1 {
		t.Fatalf("Draft edit %s added changes %v, want one", commandID, changes)
	}
	return changes[0]
}

// historyEntry returns the Draft change history entry of one change.
func historyEntry(t *testing.T, body string, changeID int64) string {
	t.Helper()
	start := strings.Index(body, `<li data-draft-change="`+strconv.FormatInt(changeID, 10)+`"`)
	if start == -1 {
		t.Fatalf("Draft change history does not list change #%d", changeID)
	}
	entry, _, _ := strings.Cut(body[start:], "</li>")
	return entry
}

// revertFormChanges returns the change ID of every Revert form of the page.
func revertFormChanges(body string) []string {
	var changes []string
	for _, form := range regexp.MustCompile(`(?s)<form\b.*?</form>`).FindAllString(body, -1) {
		if strings.Contains(form, `name="action" value="revert-draft-change"`) {
			changes = append(changes, frontendNamedValues(form, "change_id").Get("change_id"))
		}
	}
	return changes
}

// revertForm returns the Revert form fields of one history entry.
func revertForm(t *testing.T, body string, changeID int64) url.Values {
	t.Helper()
	form := regexp.MustCompile(`(?s)<form\b.*?</form>`).FindString(historyEntry(t, body, changeID))
	if form == "" {
		t.Fatalf("Draft change history has no Revert form for change #%d", changeID)
	}
	return frontendNamedValues(form, "csrf_token", "action", "command_id", "expected_draft_revision", "change_id")
}

// TestPlanningRevertsDraftChangesFromTheirHistory reverts a Draft change to
// a Draft value and then to the Published value, and offers no Revert
// without current evidence.
func TestPlanningRevertsDraftChangesFromTheirHistory(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	keynoteID := prepareActiveSchedule(t, administrator, server)
	rename := func(commandID, title string) int64 {
		return editDraftSession(t, administrator, server, commandID, keynoteID, url.Values{"session_title": {title}})
	}
	changeB := rename("rename-keynote-b", "Draft B")
	changeC := rename("rename-keynote-c", "Draft C")

	// A Draft-only Session that is deleted leaves history without current
	// evidence.
	workshopID := addDraftSession(t, administrator, server, "Unpublished Workshop")
	workshopRename := editDraftSession(t, administrator, server, "rename-workshop", int64(workshopID),
		url.Values{"session_title": {"Renamed Workshop"}})
	discard := frontendFormFields(discardForm(t, getFrontendPage(t, administrator, server.address, planningPath).body))
	discard.Set("command_id", "discard-workshop-rename")
	discard.Set("change_id", strconv.FormatInt(workshopRename, 10))
	discard.Set("confirmed", "true")
	postFrontendCommand(t, administrator, server.address, planningPath, "discard the workshop rename", discard)
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	page := getFrontendPage(t, administrator, server.address, planningPath)
	if entry := historyEntry(t, page.body, workshopRename); !strings.Contains(entry, `data-status="Discarded"`) ||
		!strings.Contains(entry, ">Discarded<") {
		t.Fatalf("Draft change history does not show the discarded change as Discarded")
	}
	deletion := controlFormValues(t, draftSessionDetails(t, page.body, workshopID), "delete-draft-session")
	deletion.Set("confirmed", "true")
	if answer := postFrontendForm(t, administrator, server.address, planningPath, deletion); answer.status != http.StatusSeeOther {
		t.Fatalf("delete the workshop = %d %q", answer.status, frontendAlerts(answer.body))
	}

	page = getFrontendPage(t, administrator, server.address, planningPath)
	offered := revertFormChanges(page.body)
	b, c := strconv.FormatInt(changeB, 10), strconv.FormatInt(changeC, 10)
	if !slices.Contains(offered, b) || !slices.Contains(offered, c) ||
		slices.Contains(offered, strconv.FormatInt(workshopRename, 10)) {
		t.Fatalf("Revert forms for changes %v; want #%s and #%s, not #%d", offered, b, c, workshopRename)
	}
	revertC := revertForm(t, page.body, changeC)
	for name, change := range map[string]url.Values{
		"repeated change_id": {"change_id": {c, c}},
		"signed change_id":   {"change_id": {"+" + c}},
		"signed revision":    {"expected_draft_revision": {"+" + revertC.Get("expected_draft_revision")}},
	} {
		malformed := maps.Clone(revertC)
		maps.Copy(malformed, change)
		if answer := postFrontendForm(t, administrator, server.address, planningPath, malformed); answer.status != http.StatusBadRequest {
			t.Fatalf("Revert with a %s = %d", name, answer.status)
		}
	}
	if answer := postFrontendForm(t, administrator, server.address, planningPath+"?change_id="+b, revertC); answer.status != http.StatusBadRequest {
		t.Fatalf("Revert with a query string = %d", answer.status)
	}
	stale := maps.Clone(revertC)
	staleRevision, err := strconv.Atoi(revertC.Get("expected_draft_revision"))
	if err != nil || staleRevision == 0 {
		t.Fatalf("Draft revision %q", revertC.Get("expected_draft_revision"))
	}
	stale.Set("expected_draft_revision", strconv.Itoa(staleRevision-1))
	stale.Set("command_id", "browser-stale-revert")
	if answer := postFrontendForm(t, administrator, server.address, planningPath, stale); answer.status != http.StatusConflict ||
		!strings.Contains(strings.Join(frontendAlerts(answer.body), " "), "Draft changed.") {
		t.Fatalf("stale Revert = %d %q", answer.status, frontendAlerts(answer.body))
	}

	// Revert to a Draft value appends an Effective inverse, ready to
	// publish.
	for attempt := range 2 {
		if answer := postFrontendForm(t, administrator, server.address, planningPath, revertC); answer.status != http.StatusSeeOther {
			t.Fatalf("Revert to the Draft title, attempt %d = %d %q", attempt, answer.status, frontendAlerts(answer.body))
		}
	}
	keynote := "Session #" + strconv.FormatInt(keynoteID, 10) + ": "
	newestStatus := regexp.MustCompile(`<li data-draft-change="\d+" data-status="([^"]+)">`)
	page = getFrontendPage(t, administrator, server.address, planningPath)
	if newest := newestStatus.FindStringSubmatch(page.body); len(newest) != 2 || newest[1] != "Effective" ||
		!strings.Contains(page.body, keynote+"Draft B") || !strings.Contains(discardForm(t, page.body), "Draft B") {
		t.Fatalf("Planning page after the Revert to the Draft title does not offer the Effective inverse")
	}

	// Revert to the Published value: the inverse is Reverted and nothing
	// remains to publish.
	if answer := postFrontendForm(t, administrator, server.address, planningPath, revertForm(t, page.body, changeB)); answer.status != http.StatusSeeOther {
		t.Fatalf("Revert to the Published title = %d %q", answer.status, frontendAlerts(answer.body))
	}
	page = getFrontendPage(t, administrator, server.address, planningPath)
	if newest := newestStatus.FindStringSubmatch(page.body); len(newest) != 2 || newest[1] != "Reverted" ||
		!strings.Contains(page.body, "The Draft matches the Published Rundown for this fact.") ||
		!strings.Contains(page.body, "No effective Draft changes.") || !strings.Contains(page.body, keynote+"Opening Keynote") {
		t.Fatalf("Planning page after the Revert to the Published title does not show the Reverted outcome")
	}
	entries, _ := readAuditHistory(t, administrator, server.address)
	succeeded := 0
	for _, entry := range entries {
		if entry.Action == "RevertDraftChange" && entry.Outcome == "Succeeded" {
			succeeded++
		}
	}
	if succeeded != 2 {
		t.Fatalf("Revert Audit Entries = %d, want 2", succeeded)
	}
	server.stop(t)
}

// planningFormAction returns the action of the first form of the page that
// posts the Planning action.
func planningFormAction(t *testing.T, body, action string) string {
	t.Helper()
	marker := `name="action" value="` + action + `"`
	for _, form := range regexp.MustCompile(`(?s)<form\b.*?</form>`).FindAllString(body, -1) {
		if !strings.Contains(form, marker) {
			continue
		}
		opening, _, _ := strings.Cut(form, ">")
		if match := regexp.MustCompile(`\baction="([^"]*)"`).FindStringSubmatch(opening); match != nil {
			return html.UnescapeString(match[1])
		}
		return ""
	}
	t.Fatalf("Planning page has no %s form", action)
	return ""
}

// TestPlanningControlsPostToTheirOwnPath pins that the Delete, Discard and
// Revert forms post to the canonical Planning path, also on a page opened
// with a query string and on the answer to a refused submission, so the
// browser never posts a query that the handler refuses.
func TestPlanningControlsPostToTheirOwnPath(t *testing.T) {
	administrator, server := startAuthenticatedAdministrator(t)
	keynoteID := prepareActiveSchedule(t, administrator, server)
	addDraftSession(t, administrator, server, "Draft-only Workshop")
	editDraftSession(t, administrator, server, "rename-keynote-for-action", keynoteID,
		url.Values{"session_title": {"Draft Keynote Title"}})
	administrator.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	actions := []string{"delete-draft-session", "discard-draft-changes", "revert-draft-change"}
	page := getFrontendPage(t, administrator, server.address, planningPath+"?x=1")
	for _, action := range actions {
		if got := planningFormAction(t, page.body, action); got != planningPath {
			t.Errorf("%s form on a page with a query string posts to %q, want %q", action, got, planningPath)
		}
	}
	form := controlFormValues(t, page.body, "discard-draft-changes")
	form.Set("change_id", discardChoice(t, discardForm(t, page.body), "Draft Keynote Title"))
	form.Set("confirmed", "true")
	refused := postFrontendForm(t, administrator, server.address, planningPath+"?x=1", form)
	if refused.status != http.StatusBadRequest {
		t.Fatalf("Draft discard with a query string = %d", refused.status)
	}
	for _, action := range actions {
		if got := planningFormAction(t, refused.body, action); got != planningPath {
			t.Errorf("%s form on the refusal posts to %q, want %q", action, got, planningPath)
		}
	}
	if answer := postFrontendForm(t, administrator, server.address, planningFormAction(t, page.body, "discard-draft-changes"), form); answer.status != http.StatusSeeOther {
		t.Fatalf("Draft discard to the form action = %d %q", answer.status, frontendAlerts(answer.body))
	}
	server.stop(t)
}
