package acceptance_test

import (
	"bytes"
	"errors"
	"html"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var frontendCSRFInput = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
var recoveryCodeOutput = regexp.MustCompile(`data-recovery-code>([^<]+)</code>`)
var recoveryTokenOutput = regexp.MustCompile(`data-recovery-token>([^<]+)</code>`)

type frontendResponse struct {
	status int
	header http.Header
	body   string
}

type frontendHTTPResult struct {
	page frontendResponse
	err  error
}

func readFrontendHTTPResult(
	response *http.Response,
	requestErr error,
) frontendHTTPResult {
	if requestErr != nil {
		return frontendHTTPResult{err: requestErr}
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	return frontendHTTPResult{
		page: frontendResponse{
			status: response.StatusCode,
			header: response.Header,
			body:   string(body),
		},
		err: errors.Join(readErr, closeErr),
	}
}

func frontendEntryRevision(t *testing.T, body string, entryID int) string {
	t.Helper()
	expression := regexp.MustCompile(
		`name="entry_id" value="` + strconv.Itoa(entryID) +
			`">\s*<input type="hidden" name="expected_revision" value="([0-9]+)"`,
	)
	match := expression.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("Entry #%d revision not found in %q", entryID, body)
	}
	return match[1]
}

// frontendEntryArticle isolates one Entry's <article id="entry-N">...</article>
// fragment, so an assertion cannot pass on account of a different Entry's
// markup elsewhere on the same Competition Entries page.
func frontendEntryArticle(t *testing.T, body string, entryID int) string {
	t.Helper()
	start := strings.Index(body, `id="entry-`+strconv.Itoa(entryID)+`"`)
	if start == -1 {
		t.Fatalf("Entry #%d article not found in %q", entryID, body)
	}
	rest := body[start:]
	end := strings.Index(rest, `<article id="entry-`)
	if end == -1 {
		end = strings.Index(rest, "</section>")
	}
	if end == -1 {
		t.Fatalf("Entry #%d article has no closing boundary in %q", entryID, body)
	}
	return rest[:end]
}

// frontendSessionArticle isolates one Session's <article id="session-N">
// fragment on the Operations page, so a lifecycle badge and revision found
// independently cannot combine to pass an assertion for the wrong Session.
func frontendSessionArticle(t *testing.T, body string, sessionID int64) string {
	t.Helper()
	marker := `id="session-` + strconv.FormatInt(sessionID, 10) + `"`
	start := strings.Index(body, marker)
	if start == -1 {
		t.Fatalf("Session #%d article not found in %q", sessionID, body)
	}
	rest := body[start:]
	end := strings.Index(rest, `<article`)
	if end == -1 {
		end = strings.Index(rest, "</section>")
	}
	if end == -1 {
		t.Fatalf("Session #%d article has no closing boundary in %q", sessionID, body)
	}
	return rest[:end]
}

func frontendPresentationRevision(t *testing.T, body string, sessionID int64) string {
	t.Helper()
	expression := regexp.MustCompile(
		`(?s)name="action" value="update-presentation">.*?` +
			`name="session_id" value="` + strconv.FormatInt(sessionID, 10) +
			`">.*?name="expected_revision" value="([0-9]+)"`,
	)
	match := expression.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("Presentation #%d revision not found in %q", sessionID, body)
	}
	return match[1]
}

func frontendNamedValues(body string, names ...string) url.Values {
	values := make(url.Values)
	for _, name := range names {
		expression := regexp.MustCompile(
			`type="hidden" name="` + regexp.QuoteMeta(name) + `" value="([^"]*)"`,
		)
		for _, match := range expression.FindAllStringSubmatch(body, -1) {
			values.Add(name, match[1])
		}
	}
	return values
}

func frontendActivationFormValues(
	t *testing.T,
	body string,
	names ...string,
) url.Values {
	t.Helper()
	for _, form := range regexp.MustCompile(`(?s)<form\b.*?</form>`).FindAllString(body, -1) {
		if strings.Contains(form, `name="action" value="activate"`) {
			return frontendNamedValues(form, names...)
		}
	}
	t.Fatalf("page has no activation form: %q", body)
	return nil
}

func frontendCheckboxValues(body, name string) []string {
	expression := regexp.MustCompile(
		`type="checkbox" name="` + regexp.QuoteMeta(name) + `" value="([^"]*)" checked`,
	)
	var values []string
	for _, match := range expression.FindAllStringSubmatch(body, -1) {
		values = append(values, match[1])
	}
	return values
}

func frontendCheckboxOptions(body, name string) []string {
	expression := regexp.MustCompile(
		`type="checkbox"\s+name="` + regexp.QuoteMeta(name) + `"\s+value="([^"]*)"`,
	)
	var values []string
	for _, match := range expression.FindAllStringSubmatch(body, -1) {
		values = append(values, match[1])
	}
	return values
}

func getFrontendPage(
	t *testing.T,
	client *http.Client,
	address string,
	path string,
) frontendResponse {
	t.Helper()
	return getFrontendPageAccept(t, client, address, path, "text/html")
}

func getFrontendPageAccept(
	t *testing.T,
	client *http.Client,
	address string,
	path string,
	accept string,
) frontendResponse {
	t.Helper()
	request, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"http://"+address+path,
		http.NoBody,
	)
	if err != nil {
		t.Fatalf("create GET %s: %v", path, err)
	}
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	return doFrontendRequest(t, client, request)
}

func postFrontendForm(
	t *testing.T,
	client *http.Client,
	address string,
	path string,
	values url.Values,
) frontendResponse {
	t.Helper()
	request, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"http://"+address+path,
		strings.NewReader(values.Encode()),
	)
	if err != nil {
		t.Fatalf("create POST %s: %v", path, err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "text/html")
	request.Header.Set("Origin", "http://"+address)
	return doFrontendRequest(t, client, request)
}

func postFrontendMultipart(
	t *testing.T,
	client *http.Client,
	address string,
	path string,
	fields map[string]string,
	fileField string,
	filename string,
	content []byte,
) frontendResponse {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatalf("write multipart field %s: %v", name, err)
		}
	}
	if fileField != "" {
		file, err := writer.CreateFormFile(fileField, filename)
		if err != nil {
			t.Fatalf("create multipart file: %v", err)
		}
		if _, err = file.Write(content); err != nil {
			t.Fatalf("write multipart file: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart body: %v", err)
	}
	request, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"http://"+address+path,
		&body,
	)
	if err != nil {
		t.Fatalf("create multipart POST %s: %v", path, err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Accept", "text/html")
	request.Header.Set("Origin", "http://"+address)
	return doFrontendRequest(t, client, request)
}

func doFrontendRequest(
	t *testing.T,
	client *http.Client,
	request *http.Request,
) frontendResponse {
	t.Helper()
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", request.Method, request.URL, err)
	}
	body, readErr := io.ReadAll(response.Body)
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		t.Fatalf("read %s %s: %v", request.Method, request.URL, err)
	}
	return frontendResponse{
		status: response.StatusCode,
		header: response.Header.Clone(),
		body:   string(body),
	}
}

func assertFrontendRecovery(
	t *testing.T,
	response frontendResponse,
	status int,
	heading string,
) {
	t.Helper()
	if response.status != status ||
		response.header.Get("Content-Type") != "text/html; charset=utf-8" ||
		response.header.Get("Cache-Control") != "no-store" ||
		response.header.Get("Location") != "" {
		t.Fatalf(
			"browser recovery = %d Content-Type %q Cache-Control %q Location %q",
			response.status,
			response.header.Get("Content-Type"),
			response.header.Get("Cache-Control"),
			response.header.Get("Location"),
		)
	}
	for _, want := range []string{
		`<html lang="en">`,
		`class="skip-link" href="#main-content"`,
		`<main id="main-content" tabindex="-1">`,
		"<h1>" + heading + "</h1>",
		`<a href="/">Return to Events</a>`,
	} {
		if !strings.Contains(response.body, want) {
			t.Errorf("browser recovery lacks %q: %q", want, response.body)
		}
	}
	for _, name := range []string{
		"Content-Security-Policy",
		"Permissions-Policy",
		"Referrer-Policy",
		"X-Content-Type-Options",
		"X-Frame-Options",
	} {
		if response.header.Get(name) == "" {
			t.Errorf("browser recovery lacks %s", name)
		}
	}
}

func assertAccessibleFormErrors(
	t *testing.T,
	response frontendResponse,
	expected map[string]string,
) {
	t.Helper()
	for _, want := range []string{
		`id="error-summary"`,
		`role="alert"`,
		`tabindex="-1"`,
		`autofocus`,
	} {
		if !strings.Contains(response.body, want) {
			t.Errorf("form error response lacks %q: %q", want, response.body)
		}
	}
	for fieldID, message := range expected {
		for _, want := range []string{
			`href="#` + fieldID + `"`,
			`id="` + fieldID + `-error"`,
			`aria-describedby="` + fieldID + `-error"`,
			message,
		} {
			if !strings.Contains(response.body, want) {
				t.Errorf("form error response lacks %q: %q", want, response.body)
			}
		}
	}
	if got := strings.Count(response.body, `aria-invalid="true"`); got < len(expected) {
		t.Errorf("form error response has %d invalid fields, want at least %d", got, len(expected))
	}
}

var (
	frontendControlGeneration = regexp.MustCompile(`name="control_generation" value="([^"]+)"`)
	frontendExpectedAccount   = regexp.MustCompile(`name="expected_account_id" value="(\d+)"`)
)

// frontendProgramBinding returns the control generation and the Account that
// a Program form of the page names.
func frontendProgramBinding(t *testing.T, response frontendResponse) (generation, accountID string) {
	t.Helper()
	generationMatch := frontendControlGeneration.FindStringSubmatch(response.body)
	accountMatch := frontendExpectedAccount.FindStringSubmatch(response.body)
	if len(generationMatch) != 2 || len(accountMatch) != 2 {
		t.Fatalf("Program form binding page = %d %q", response.status, response.body)
	}
	return generationMatch[1], accountMatch[1]
}

func requireFrontendCSRF(t *testing.T, response frontendResponse) string {
	t.Helper()
	match := frontendCSRFInput.FindStringSubmatch(response.body)
	if len(match) != 2 {
		t.Fatalf("CSRF page = %d %q", response.status, response.body)
	}
	return match[1]
}

func frontendBackstageNavigation(t *testing.T, response frontendResponse) string {
	t.Helper()
	const start = `<nav class="backstage-links"`
	startAt := strings.Index(response.body, start)
	if response.status != http.StatusOK || startAt < 0 {
		t.Fatalf("Backstage navigation page = %d %q", response.status, response.body)
	}
	endAt := strings.Index(response.body[startAt:], "</nav>")
	if endAt < 0 {
		t.Fatalf("Backstage navigation is unclosed: %q", response.body)
	}
	return response.body[startAt : startAt+endAt]
}

func assertFrontendPrimaryNavigation(
	t *testing.T,
	response frontendResponse,
	backstage bool,
) {
	t.Helper()
	const start = `<nav aria-label="Primary"`
	startAt := strings.Index(response.body, start)
	if response.status != http.StatusOK || startAt < 0 {
		t.Fatalf("primary navigation page = %d %q", response.status, response.body)
	}
	endAt := strings.Index(response.body[startAt:], "</nav>")
	if endAt < 0 {
		t.Fatalf("primary navigation is unclosed: %q", response.body)
	}
	navigation := response.body[startAt : startAt+endAt]
	for _, want := range []string{
		`href="/">Events</a>`,
		`href="/profile">Profile</a>`,
		`href="/my-participation">My Participation</a>`,
		`href="/my-schedule">My Schedule</a>`,
		`action="/sign-out"`,
		">Ada Admin</span>",
	} {
		if !strings.Contains(navigation, want) {
			t.Errorf("primary navigation lacks %q: %q", want, navigation)
		}
	}
	if got := strings.Contains(navigation, `href="/backstage">Backstage</a>`); got != backstage {
		t.Errorf("primary navigation Backstage = %t, want %t: %q", got, backstage, navigation)
	}
	if !regexp.MustCompile(`name="csrf_token" value="[^"]+"`).MatchString(navigation) {
		t.Errorf("primary navigation lacks a CSRF proof: %q", navigation)
	}
}

func assertFrontendSignedOutNavigation(t *testing.T, response frontendResponse) {
	t.Helper()
	const start = `<nav aria-label="Primary"`
	startAt := strings.Index(response.body, start)
	if response.status != http.StatusOK || startAt < 0 {
		t.Fatalf("signed-out navigation page = %d %q", response.status, response.body)
	}
	endAt := strings.Index(response.body[startAt:], "</nav>")
	if endAt < 0 {
		t.Fatalf("signed-out navigation is unclosed: %q", response.body)
	}
	navigation := response.body[startAt : startAt+endAt]
	for _, want := range []string{`href="/">Events</a>`, ">Sign in</a>"} {
		if !strings.Contains(navigation, want) {
			t.Errorf("signed-out navigation lacks %q: %q", want, navigation)
		}
	}
	for _, private := range []string{
		`href="/profile"`,
		`href="/my-participation"`,
		`href="/backstage"`,
		`action="/sign-out"`,
	} {
		if strings.Contains(navigation, private) {
			t.Errorf("signed-out navigation exposes %q: %q", private, navigation)
		}
	}
}

func assertFrontendEventShell(
	t *testing.T,
	response frontendResponse,
	activePath string,
	breadcrumbs ...string,
) {
	t.Helper()
	if response.status != http.StatusOK {
		t.Fatalf("Event shell page = %d %q", response.status, response.body)
	}
	eventNavigation := `<nav aria-label="` + breadcrumbs[1] + ` Event"`
	for _, want := range []string{
		`<details class="event-drawer">`,
		`<aside class="event-sidebar">`,
		`<nav aria-label="Breadcrumb"`,
		eventNavigation,
		"BeamConf 2099",
	} {
		if !strings.Contains(response.body, want) {
			t.Errorf("Event shell lacks %q: %q", want, response.body)
		}
	}
	if count := strings.Count(response.body, eventNavigation); count != 2 {
		t.Errorf("Event navigation copies = %d, want 2: %q", count, response.body)
	}
	active := regexp.MustCompile(
		`href="` + regexp.QuoteMeta(activePath) + `"[^>]*aria-current="page"`,
	)
	if !active.MatchString(response.body) {
		t.Errorf("Event shell has no active %q destination: %q", activePath, response.body)
	}
	breadcrumbAt := strings.Index(response.body, `<nav aria-label="Breadcrumb"`)
	if breadcrumbAt < 0 {
		return
	}
	breadcrumbEnd := strings.Index(response.body[breadcrumbAt:], "</nav>")
	if breadcrumbEnd < 0 {
		return
	}
	breadcrumb := response.body[breadcrumbAt : breadcrumbAt+breadcrumbEnd]
	for _, want := range breadcrumbs {
		if !strings.Contains(breadcrumb, want) {
			t.Errorf("Event breadcrumb lacks %q: %q", want, breadcrumb)
		}
	}
}

func frontendLinkPath(t *testing.T, response frontendResponse, label string) string {
	t.Helper()
	link := regexp.MustCompile(`href="([^"]+)">` + regexp.QuoteMeta(label) + `</a>`).
		FindStringSubmatch(response.body)
	if response.status != http.StatusOK || len(link) != 2 {
		t.Fatalf("%q link page = %d %q", label, response.status, response.body)
	}
	return strings.ReplaceAll(link[1], "&amp;", "&")
}

func frontendResponseCookie(
	t *testing.T,
	header http.Header,
	name string,
) *http.Cookie {
	t.Helper()
	response := &http.Response{Header: header}
	for _, cookie := range response.Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("response has no %s cookie: %v", name, header.Values("Set-Cookie"))
	return nil
}

var (
	frontendFormTag     = regexp.MustCompile(`(?s)<form\b.*?</form>`)
	frontendInputTag    = regexp.MustCompile(`(?s)<input\b[^>]*>`)
	frontendTextareaTag = regexp.MustCompile(`(?s)<textarea\b([^>]*)>(.*?)</textarea>`)
	frontendSelectTag   = regexp.MustCompile(`(?s)<select\b([^>]*)>(.*?)</select>`)
	frontendOptionTag   = regexp.MustCompile(`(?s)<option\b([^>]*)>`)
	frontendQuoted      = regexp.MustCompile(`"[^"]*"`)
	frontendDraftChange = regexp.MustCompile(`data-draft-change="(\d+)"`)
)

// frontendAttribute returns the unescaped value of one attribute of a tag.
func frontendAttribute(tag, name string) (string, bool) {
	match := regexp.MustCompile(`\s` + regexp.QuoteMeta(name) + `="([^"]*)"`).FindStringSubmatch(tag)
	if match == nil {
		return "", false
	}
	return html.UnescapeString(match[1]), true
}

// frontendBooleanAttribute reports whether a tag has a boolean attribute,
// such as checked or selected, outside its quoted values.
func frontendBooleanAttribute(tag, name string) bool {
	unquoted := frontendQuoted.ReplaceAllString(tag, `""`)
	return regexp.MustCompile(`\s` + regexp.QuoteMeta(name) + `(\s|/|>|=|$)`).MatchString(unquoted)
}

// frontendForm returns the first form of the page that contains every
// marker.
func frontendForm(t *testing.T, body string, markers ...string) string {
	t.Helper()
	for _, form := range frontendFormTag.FindAllString(body, -1) {
		if !slices.ContainsFunc(markers, func(marker string) bool { return !strings.Contains(form, marker) }) {
			return form
		}
	}
	t.Fatalf("page has no form with %q: %q", markers, body)
	return ""
}

// frontendFormFields returns what a browser submits for a form: each named
// input, the checked boxes, the selected option of each select, and each
// textarea. Buttons are left out.
func frontendFormFields(form string) url.Values {
	values := make(url.Values)
	for _, tag := range frontendInputTag.FindAllString(form, -1) {
		name, named := frontendAttribute(tag, "name")
		if !named {
			continue
		}
		value, _ := frontendAttribute(tag, "value")
		switch inputType, _ := frontendAttribute(tag, "type"); inputType {
		case "submit", "button", "reset", "image", "file":
		case "checkbox", "radio":
			if frontendBooleanAttribute(tag, "checked") {
				values.Add(name, value)
			}
		default:
			values.Add(name, value)
		}
	}
	for _, match := range frontendTextareaTag.FindAllStringSubmatch(form, -1) {
		if name, named := frontendAttribute(match[1], "name"); named {
			values.Add(name, html.UnescapeString(match[2]))
		}
	}
	for _, match := range frontendSelectTag.FindAllStringSubmatch(form, -1) {
		name, named := frontendAttribute(match[1], "name")
		options := frontendOptionTag.FindAllStringSubmatch(match[2], -1)
		if !named || len(options) == 0 {
			continue
		}
		// A select with no selected option submits its first option.
		chosen := options[0][1]
		for _, option := range options {
			if frontendBooleanAttribute(option[1], "selected") {
				chosen = option[1]
				break
			}
		}
		value, _ := frontendAttribute(chosen, "value")
		values.Add(name, value)
	}
	return values
}

// withoutRedirects returns a copy of the client that returns a redirect
// as the answer, so a helper can check the exact 303 of a form command.
// The copy shares the cookie jar and the transport.
func withoutRedirects(client *http.Client) *http.Client {
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &copied
}

// postFrontendCommand posts a command form and fails the test unless the
// answer is 303 See Other.
func postFrontendCommand(
	t *testing.T,
	client *http.Client,
	address, path, label string,
	values url.Values,
) {
	t.Helper()
	answer := postFrontendForm(t, withoutRedirects(client), address, path, values)
	if answer.status != http.StatusSeeOther {
		t.Fatalf("%s = %d %q", label, answer.status, answer.body)
	}
}

// eventLocalMinute formats an instant as the Event-local minute that a
// Planning time field takes. The form has no seconds, so the test fails on
// an instant that is not a whole minute.
func eventLocalMinute(t *testing.T, instant time.Time, timezone string) string {
	t.Helper()
	if instant.IsZero() {
		return ""
	}
	if !instant.Equal(instant.Truncate(time.Minute)) {
		t.Fatalf("Planning time %s is not a whole minute", instant)
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		t.Fatalf("load Event timezone %q: %v", timezone, err)
	}
	return instant.In(location).Format("2006-01-02T15:04")
}

// planningPagePath returns the Planning page of an Event.
func planningPagePath(eventID int64) string {
	return "/backstage/events/" + strconv.FormatInt(eventID, 10) + "/planning"
}

// planningSession holds the fields of a new Draft Session for the Planning
// form. A zero Lane, Location or Track ID names the new structure of the
// same edit. The form takes times as Event-local minutes.
type planningSession struct {
	Title, Speaker, Type, Visibility   string
	PublicDetails, CrewNotes           string
	Start, End                         time.Time
	TimingPolicy                       string
	MinimumDuration                    time.Duration
	StartBoundary, EndBoundary         string
	UploadDeadline, SubmissionDeadline time.Time
	EntryDefault                       string
	LaneID, LocationID, TrackID        int64
	Timezone                           string
}

// values returns the Draft form fields of the Session.
func (session planningSession) values(t *testing.T) url.Values {
	t.Helper()
	values := url.Values{
		"session_title":                     {session.Title},
		"session_speaker":                   {session.Speaker},
		"session_type":                      {session.Type},
		"audience_visibility":               {session.Visibility},
		"public_details":                    {session.PublicDetails},
		"crew_notes":                        {session.CrewNotes},
		"planned_start":                     {eventLocalMinute(t, session.Start, session.Timezone)},
		"planned_end":                       {eventLocalMinute(t, session.End, session.Timezone)},
		"timing_policy":                     {session.TimingPolicy},
		"minimum_duration":                  {session.MinimumDuration.String()},
		"start_boundary":                    {session.StartBoundary},
		"end_boundary":                      {session.EndBoundary},
		"upload_deadline":                   {eventLocalMinute(t, session.UploadDeadline, session.Timezone)},
		"submission_deadline":               {eventLocalMinute(t, session.SubmissionDeadline, session.Timezone)},
		"session_entry_default_disposition": {session.EntryDefault},
	}
	for field, id := range map[string]int64{
		"session_lane_id": session.LaneID, "session_location_id": session.LocationID,
		"session_track_id": session.TrackID,
	} {
		if id != 0 {
			values.Set(field, strconv.FormatInt(id, 10))
		}
	}
	return values
}

// planningChangeIDs returns the IDs of every change in the Draft change
// history of a Planning page.
func planningChangeIDs(body string) []int64 {
	var ids []int64
	for _, match := range frontendDraftChange.FindAllStringSubmatch(body, -1) {
		id, err := strconv.ParseInt(match[1], 10, 64)
		if err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// planningSubmitDraft posts one Draft edit form of the Planning page and
// returns the IDs of the changes it added, in ascending order. The page
// gives the CSRF token and the expected Draft revision.
func planningSubmitDraft(
	t *testing.T,
	client *http.Client,
	address string,
	eventID int64,
	commandID string,
	form string,
	fields url.Values,
) []int64 {
	t.Helper()
	path := planningPagePath(eventID)
	before := getFrontendPage(t, client, address, path)
	values := frontendFormFields(frontendForm(t, before.body, form))
	maps.Copy(values, fields)
	values.Set("command_id", commandID)
	postFrontendCommand(t, client, address, path, "Draft edit "+commandID, values)
	after := getFrontendPage(t, client, address, path)
	known := planningChangeIDs(before.body)
	var added []int64
	for _, id := range planningChangeIDs(after.body) {
		if !slices.Contains(known, id) {
			added = append(added, id)
		}
	}
	if len(added) == 0 {
		t.Fatalf("Draft edit %s added no Draft change", commandID)
	}
	slices.Sort(added)
	return added
}

// planningDraft posts the Draft structure form of the Planning page with
// the fields and returns the IDs of the changes it added.
func planningDraft(
	t *testing.T,
	client *http.Client,
	address string,
	eventID int64,
	commandID string,
	fields url.Values,
) []int64 {
	t.Helper()
	return planningSubmitDraft(t, client, address, eventID, commandID, `id="draft-location-name"`, fields)
}

// planningEditSession posts the editor form of one Draft Session of Event
// 1 with the overrides. The rest of the form is sent as the page shows it, so only
// the overridden fields change. It returns the IDs of the added changes.
func planningEditSession(
	t *testing.T,
	client *http.Client,
	address string,
	sessionID int64,
	commandID string,
	overrides url.Values,
) []int64 {
	t.Helper()
	return planningSubmitDraft(
		t, client, address, 1, commandID,
		`name="session_id" value="`+strconv.FormatInt(sessionID, 10)+`"`,
		overrides,
	)
}

// planningPreview posts a Publish Preview of the Draft changes. It returns
// the preview section, from its heading to the Draft change history, so
// the alerts of the section are the preview's own.
func planningPreview(
	t *testing.T,
	client *http.Client,
	address string,
	eventID int64,
	changeIDs []int64,
) string {
	t.Helper()
	path := planningPagePath(eventID)
	page := getFrontendPage(t, client, address, path)
	request := url.Values{"csrf_token": {requireFrontendCSRF(t, page)}, "action": {"publish-preview"}}
	for _, id := range changeIDs {
		request.Add("change_id", strconv.FormatInt(id, 10))
	}
	preview := postFrontendForm(t, withoutRedirects(client), address, path, request)
	start := strings.Index(preview.body, "<h3>Confirm publish</h3>")
	end := strings.Index(preview.body, `id="draft-history"`)
	if preview.status != http.StatusOK || start == -1 || end < start {
		t.Fatalf("Publish Preview of %v = %d %q", changeIDs, preview.status, preview.body)
	}
	return preview.body[start:end]
}

// planningPublish previews the Publish of the Draft changes, then confirms
// the preview. The confirmation also publishes each change that the
// preview includes automatically.
func planningPublish(
	t *testing.T,
	client *http.Client,
	address string,
	eventID int64,
	commandID string,
	changeIDs []int64,
) {
	t.Helper()
	section := planningPreview(t, client, address, eventID, changeIDs)
	confirmation := frontendFormFields(frontendForm(t, section, `name="action" value="publish"`))
	confirmation.Set("command_id", commandID)
	postFrontendCommand(t, client, address, planningPagePath(eventID), "Publish "+commandID, confirmation)
}

// planningDraftRevision returns the Draft revision that the first Draft
// revision metric of a Planning page shows.
func planningDraftRevision(t *testing.T, body string) int {
	t.Helper()
	match := regexp.MustCompile(`<dt>Draft revision</dt><dd>(\d+)</dd>`).FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("Planning page shows no Draft revision: %q", body)
	}
	revision, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatalf("parse Draft revision %q: %v", match[1], err)
	}
	return revision
}

// planningSessionsOfType returns the IDs of the Published Sessions of
// Event 1 of one type, in the order of their Planning editors. The type
// comes from the Draft editor of each Session.
func planningSessionsOfType(t *testing.T, client *http.Client, address, sessionType string) []int64 {
	t.Helper()
	page := getFrontendPage(t, client, address, planningPagePath(1))
	published := planningPublishedSessions(t, page.body)
	var ids []int64
	for _, form := range frontendFormTag.FindAllString(page.body, -1) {
		fields := frontendFormFields(form)
		if fields.Get("action") != "draft" || fields.Get("session_id") == "" ||
			fields.Get("session_type") != sessionType {
			continue
		}
		id, err := strconv.ParseInt(fields.Get("session_id"), 10, 64)
		if err != nil {
			t.Fatalf("parse Session editor ID %q: %v", fields.Get("session_id"), err)
		}
		if _, ok := published[id]; ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// planningPublishAll publishes every Effective Draft change of the Event.
func planningPublishAll(t *testing.T, client *http.Client, address string, eventID int64, commandID string) {
	t.Helper()
	page := getFrontendPage(t, client, address, planningPagePath(eventID))
	choices := frontendFormFields(frontendForm(t, page.body, `name="action" value="publish-preview"`))
	var changeIDs []int64
	for _, value := range choices["change_id"] {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			t.Fatalf("Publish Preview offers change %q: %v", value, err)
		}
		changeIDs = append(changeIDs, id)
	}
	planningPublish(t, client, address, eventID, commandID, changeIDs)
}

// planningStructureID returns the ID of the Draft Location, Lane or Track
// that a select of the Draft structure form names.
func planningStructureID(t *testing.T, body, field, name string) int64 {
	t.Helper()
	form := frontendForm(t, body, `id="draft-location-name"`)
	for _, match := range frontendSelectTag.FindAllStringSubmatch(form, -1) {
		if selectName, _ := frontendAttribute(match[1], "name"); selectName != field {
			continue
		}
		options := regexp.MustCompile(`<option\b([^>]*)>([^<]*)</option>`).FindAllStringSubmatch(match[2], -1)
		for _, option := range options {
			if html.UnescapeString(option[2]) != name {
				continue
			}
			value, _ := frontendAttribute(option[1], "value")
			id, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				t.Fatalf("%s option %q has ID %q", field, name, value)
			}
			return id
		}
	}
	t.Fatalf("Planning page has no %s option %q", field, name)
	return 0
}

// planningFirstStructureID returns the ID of the first Draft Location,
// Lane or Track of Event 1 that a select of the Draft structure form
// offers.
func planningFirstStructureID(t *testing.T, client *http.Client, address, field string) int64 {
	t.Helper()
	form := frontendForm(t, getFrontendPage(t, client, address, planningPagePath(1)).body, `id="draft-location-name"`)
	for _, match := range frontendSelectTag.FindAllStringSubmatch(form, -1) {
		if selectName, _ := frontendAttribute(match[1], "name"); selectName != field {
			continue
		}
		for _, option := range frontendOptionTag.FindAllStringSubmatch(match[2], -1) {
			if value, _ := frontendAttribute(option[1], "value"); value != "" {
				id, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					t.Fatalf("%s option has ID %q", field, value)
				}
				return id
			}
		}
	}
	t.Fatalf("Planning page offers no %s", field)
	return 0
}

// planningSessionIDs returns the Draft Session IDs of a Planning page by
// title.
func planningSessionIDs(t *testing.T, body string) map[string]int64 {
	t.Helper()
	ids := make(map[string]int64)
	for _, match := range regexp.MustCompile(`<span>Session #(\d+): ([^<]*)</span>`).FindAllStringSubmatch(body, -1) {
		id, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			t.Fatalf("parse Draft Session ID %q: %v", match[1], err)
		}
		ids[html.UnescapeString(match[2])] = id
	}
	return ids
}

// planningSessionID returns the ID of the Draft Session of Event 1 with
// the title.
func planningSessionID(t *testing.T, client *http.Client, address, title string) int64 {
	t.Helper()
	page := getFrontendPage(t, client, address, planningPagePath(1))
	id, ok := planningSessionIDs(t, page.body)[title]
	if !ok {
		t.Fatalf("Planning page lists no Session %q", title)
	}
	return id
}

// activationPreflight runs the Administration Activation Preflight of an
// Event and returns the page that shows its findings.
func activationPreflight(t *testing.T, client *http.Client, address string, eventID int64) frontendResponse {
	t.Helper()
	const path = "/backstage/administration"
	page := getFrontendPage(t, client, address, path)
	preflight := postFrontendForm(t, withoutRedirects(client), address, path, url.Values{
		"csrf_token": {requireFrontendCSRF(t, page)},
		"action":     {"preflight"},
		"event_id":   {strconv.FormatInt(eventID, 10)},
	})
	if preflight.status != http.StatusOK {
		t.Fatalf("Activation Preflight of Event %d = %d %q", eventID, preflight.status, preflight.body)
	}
	return preflight
}

// activateEvent activates an Event through the Administration preflight
// and activation forms. The page offers the activation form only for a
// Preflight without blockers.
func activateEvent(t *testing.T, client *http.Client, address string, eventID int64, commandID string) {
	t.Helper()
	preflight := activationPreflight(t, client, address, eventID)
	confirmation := frontendFormFields(frontendForm(t, preflight.body, `name="action" value="activate"`))
	confirmation.Set("command_id", commandID)
	postFrontendCommand(t, client, address, "/backstage/administration", "activation "+commandID, confirmation)
}

// planningPublishedSessions returns the Session titles of the Published
// Rundown section of a Planning page by Session ID.
func planningPublishedSessions(t *testing.T, body string) map[int64]string {
	t.Helper()
	start := strings.Index(body, "<h2>Published Rundown</h2>")
	if start == -1 {
		t.Fatalf("Planning page has no Published Rundown: %q", body)
	}
	section, _, _ := strings.Cut(body[start:], "</ul>")
	titles := make(map[int64]string)
	for _, match := range regexp.MustCompile(`<li>Session #(\d+): ([^<]*)</li>`).FindAllStringSubmatch(section, -1) {
		id, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			t.Fatalf("parse Published Session ID %q: %v", match[1], err)
		}
		titles[id] = html.UnescapeString(match[2])
	}
	return titles
}
