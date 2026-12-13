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

// frontendForm returns the one form of the page that contains every
// marker. It fails the test when no form or more than one form matches, so
// a helper cannot post a form that it did not mean.
func frontendForm(t *testing.T, body string, markers ...string) string {
	t.Helper()
	switch forms := frontendFormsWith(body, markers...); len(forms) {
	case 0:
		t.Fatalf("page has no form with %q: %q", markers, body)
	case 1:
		return forms[0]
	default:
		t.Fatalf("page has %d forms with %q, want one: %q", len(forms), markers, forms)
	}
	return ""
}

// frontendFormsWith returns each form of the page that contains every
// marker.
func frontendFormsWith(body string, markers ...string) []string {
	var forms []string
	for _, form := range frontendFormTag.FindAllString(body, -1) {
		if !slices.ContainsFunc(markers, func(marker string) bool { return !strings.Contains(form, marker) }) {
			forms = append(forms, form)
		}
	}
	return forms
}

// frontendFormFields returns what a browser submits for a form: each named
// input, the checked boxes, the selected option of each select, and each
// textarea. Buttons and disabled controls are left out. A disabled
// fieldset is not read; the pages have none.
func frontendFormFields(form string) url.Values {
	values := make(url.Values)
	for _, tag := range frontendInputTag.FindAllString(form, -1) {
		name, named := frontendAttribute(tag, "name")
		if !named || frontendBooleanAttribute(tag, "disabled") {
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
		if name, named := frontendAttribute(match[1], "name"); named && !frontendBooleanAttribute(match[1], "disabled") {
			values.Add(name, html.UnescapeString(match[2]))
		}
	}
	for _, match := range frontendSelectTag.FindAllStringSubmatch(form, -1) {
		name, named := frontendAttribute(match[1], "name")
		if !named || frontendBooleanAttribute(match[1], "disabled") {
			continue
		}
		if option, chosen := frontendChosenOption(frontendOptionTag.FindAllStringSubmatch(match[2], -1)); chosen {
			value, _ := frontendAttribute(option, "value")
			values.Add(name, value)
		}
	}
	return values
}

// frontendChosenOption returns the option tag that a single select
// submits, as a browser chooses it: the last option marked selected, as
// the HTML selectedness algorithm keeps only the last; or, with none
// marked, the first option that is not disabled. A disabled chosen option
// submits nothing. The pages have no multiple select.
func frontendChosenOption(options [][]string) (string, bool) {
	chosen := ""
	for _, option := range options {
		if frontendBooleanAttribute(option[1], "selected") {
			chosen = option[1]
		}
	}
	if chosen == "" {
		for _, option := range options {
			if !frontendBooleanAttribute(option[1], "disabled") {
				return option[1], true
			}
		}
		return "", false
	}
	return chosen, !frontendBooleanAttribute(chosen, "disabled")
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
// answer is 303 See Other to the page of the form.
func postFrontendCommand(
	t *testing.T,
	client *http.Client,
	address, path, label string,
	values url.Values,
) {
	t.Helper()
	answer := postFrontendForm(t, withoutRedirects(client), address, path, values)
	requireFrontendCommandRedirect(t, label, answer, frontendCommandPage(path))
}

// frontendCommandPage returns the page that a command form redirects to
// after it commits: the route that it posts to, except the Live Detail
// Correction, which posts to its own route under the Operations page and
// returns to that page.
func frontendCommandPage(path string) string {
	if page, found := strings.CutSuffix(path, "/operations/live-details"); found {
		return page + "/operations"
	}
	return path
}

// requireFrontendCommandRedirect fails the test unless a command answers
// 303 See Other to the page. A command that fails without an error page
// must not pass as committed.
func requireFrontendCommandRedirect(t *testing.T, label string, answer frontendResponse, page string) {
	t.Helper()
	if answer.status != http.StatusSeeOther {
		t.Fatalf("%s = %d %q", label, answer.status, answer.body)
	}
	if location := answer.header.Get("Location"); location != page {
		t.Fatalf("%s redirected to %q, want %q", label, location, page)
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
	markers []string,
	fields url.Values,
) []int64 {
	t.Helper()
	path := planningPagePath(eventID)
	before := getFrontendPage(t, client, address, path)
	values := frontendFormFields(frontendForm(t, before.body, markers...))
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
	return planningSubmitDraft(t, client, address, eventID, commandID, []string{`id="draft-location-name"`}, fields)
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
		[]string{`name="action" value="draft"`, `name="session_id" value="` + strconv.FormatInt(sessionID, 10) + `"`},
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

// sessionOperationsPath is the Operations page of Event 1. Each Session
// command form of the page posts to it, except the Live Detail Correction.
const sessionOperationsPath = "/backstage/events/1/operations"

// sessionLiveDetailsPath is the route of the Live Detail Correction form.
const sessionLiveDetailsPath = sessionOperationsPath + "/live-details"

// operationAction marks the form of one Operations action.
func operationAction(action string) string {
	return `name="action" value="` + action + `"`
}

// sessionOperationForm returns what a browser submits for the first form
// in the row of the Session on the Operations page that contains every
// marker. The row gives the CSRF token and the live state revision.
func sessionOperationForm(t *testing.T, client *http.Client, address string, sessionID int64, markers ...string) url.Values {
	t.Helper()
	page := getFrontendPage(t, client, address, sessionOperationsPath)
	if page.status != http.StatusOK {
		t.Fatalf("Operations page = %d %q", page.status, page.body)
	}
	return frontendFormFields(frontendForm(t, frontendSessionArticle(t, page.body, sessionID), markers...))
}

// postSessionOperation posts an Operations form and returns the answer
// without following a redirect.
func postSessionOperation(t *testing.T, client *http.Client, address, path string, values url.Values) frontendResponse {
	t.Helper()
	return postFrontendForm(t, withoutRedirects(client), address, path, values)
}

// startSessionThroughOperations starts a Scheduled Session with the Start
// form of its Operations row. It returns the posted values, so a caller
// can post them again as an exact retry.
func startSessionThroughOperations(t *testing.T, client *http.Client, address string, sessionID int64, commandID string) url.Values {
	t.Helper()
	values := sessionOperationForm(t, client, address, sessionID, operationAction("start-session"))
	values.Set("command_id", commandID)
	postFrontendCommand(t, client, address, sessionOperationsPath, "Start Session "+commandID, values)
	requireSessionRowState(t, client, address, sessionID, "live")
	return values
}

// endSessionThroughOperations ends a Live Session with the End form of its
// Operations row, at the live state revision that the row shows.
func endSessionThroughOperations(t *testing.T, client *http.Client, address string, sessionID int64, commandID string) {
	t.Helper()
	values := sessionOperationForm(t, client, address, sessionID, operationAction("end-session"))
	values.Set("command_id", commandID)
	postFrontendCommand(t, client, address, sessionOperationsPath, "End Session "+commandID, values)
	requireSessionRowState(t, client, address, sessionID, "ended")
}

// cancelSessionThroughOperations confirms the Cancel form of the Session
// row with the public message and the Crew notes. It returns the posted
// values, so a caller can post them again as an exact retry.
func cancelSessionThroughOperations(
	t *testing.T, client *http.Client, address string, sessionID int64, commandID, message, notes string,
) url.Values {
	t.Helper()
	values := sessionOperationForm(t, client, address, sessionID, operationAction("cancel-session"))
	values.Set("command_id", commandID)
	values.Set("public_cancellation_message", message)
	values.Set("crew_notes", notes)
	values.Set("confirmed", "true")
	postFrontendCommand(t, client, address, sessionOperationsPath, "Cancel Session "+commandID, values)
	requireSessionRowState(t, client, address, sessionID, "canceled")
	return values
}

// requireSessionRowState fails the test unless the row of the Session on
// the Operations page shows the lifecycle state.
func requireSessionRowState(t *testing.T, client *http.Client, address string, sessionID int64, state string) {
	t.Helper()
	page := getFrontendPage(t, client, address, sessionOperationsPath)
	if article := frontendSessionArticle(t, page.body, sessionID); !strings.Contains(article, `data-row-state="`+state+`"`) {
		t.Fatalf("Operations row of Session #%d = %q, want state %s", sessionID, article, state)
	}
}

// correctLiveDetailsThroughOperations confirms the Live Detail Correction
// form of the Session row with the corrected fields. It returns the posted
// values, so a caller can post them again as an exact retry.
func correctLiveDetailsThroughOperations(
	t *testing.T, client *http.Client, address string, sessionID int64, commandID string, fields url.Values,
) url.Values {
	t.Helper()
	values := sessionOperationForm(t, client, address, sessionID, operationAction("correct-live-details"))
	values.Set("command_id", commandID)
	values.Set("confirmed", "true")
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		values.Set(name, fields.Get(name))
		values.Add("update_fields", name)
	}
	postFrontendCommand(t, client, address, sessionLiveDetailsPath, "Correct live details "+commandID, values)
	return values
}

// previewAdjustTargetThroughOperations posts the Adjust Target preview of
// a Live Session: the preset button of the adjustment, or the custom form
// with the adjustment.
func previewAdjustTargetThroughOperations(
	t *testing.T, client *http.Client, address string, sessionID int64, adjustment string, preset bool,
) frontendResponse {
	t.Helper()
	if preset {
		values := sessionOperationForm(t, client, address, sessionID,
			operationAction("preview-adjust-target"), `name="adjustment" value="`+adjustment+`"`, `name="preset" value="true"`)
		return postSessionOperation(t, client, address, sessionOperationsPath, values)
	}
	values := sessionOperationForm(t, client, address, sessionID,
		operationAction("preview-adjust-target"), "Preview Adjust Target</button>")
	values.Set("adjustment", adjustment)
	return postSessionOperation(t, client, address, sessionOperationsPath, values)
}

// previewPullForwardThroughOperations posts the Pull Forward preview of an
// Ended Session.
func previewPullForwardThroughOperations(t *testing.T, client *http.Client, address string, sessionID int64) frontendResponse {
	t.Helper()
	values := sessionOperationForm(t, client, address, sessionID, operationAction("preview-pull-forward"))
	return postSessionOperation(t, client, address, sessionOperationsPath, values)
}

// previewReinstateThroughOperations posts the Reinstate preview of a
// Canceled Session for a new Forecast Start and placement. The form takes
// the Forecast Start as an Event-local minute.
func previewReinstateThroughOperations(
	t *testing.T, client *http.Client, address string, sessionID int64,
	forecastStart time.Time, laneIDs, locationIDs []int64,
) frontendResponse {
	t.Helper()
	values := sessionOperationForm(t, client, address, sessionID, operationAction("preview-reinstate"))
	values.Set("forecast_start", eventLocalMinute(t, forecastStart, "Europe/Berlin"))
	values.Del("lane_ids")
	for _, id := range laneIDs {
		values.Add("lane_ids", strconv.FormatInt(id, 10))
	}
	values.Del("location_ids")
	for _, id := range locationIDs {
		values.Add("location_ids", strconv.FormatInt(id, 10))
	}
	return postSessionOperation(t, client, address, sessionOperationsPath, values)
}

// timingConfirmation returns what the confirmation form of a timing
// preview submits, with the Command ID set. Its confirmation boxes stay
// unchecked.
func timingConfirmation(t *testing.T, preview frontendResponse, action, commandID string) url.Values {
	t.Helper()
	if preview.status != http.StatusOK {
		t.Fatalf("%s preview = %d %q", action, preview.status, frontendAlerts(preview.body))
	}
	values := frontendFormFields(frontendForm(t, preview.body, operationAction(action)))
	values.Set("command_id", commandID)
	return values
}

var (
	frontendTimingEffect = regexp.MustCompile(`(?s)<li>\s*Session #(\d+):(.*?)</li>`)
	frontendLiveRevision = regexp.MustCompile(`revision <code>(\d+)</code>`)
	frontendRunID        = regexp.MustCompile(`data-run-id="(\d+)"`)
)

// timingEffect is one Session that a timing preview moves, with its
// current and proposed Forecast Start and End as RFC 3339 instants.
type timingEffect struct {
	sessionID int64
	times     []string
}

// timingEffects returns the timing effects that a preview page lists.
func timingEffects(t *testing.T, body string) []timingEffect {
	t.Helper()
	var effects []timingEffect
	for _, match := range frontendTimingEffect.FindAllStringSubmatch(body, -1) {
		id, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			t.Fatalf("parse timing effect Session %q: %v", match[1], err)
		}
		effect := timingEffect{sessionID: id}
		for _, instant := range frontendDateTime.FindAllStringSubmatch(match[2], -1) {
			effect.times = append(effect.times, instant[1])
		}
		if len(effect.times) != 4 {
			t.Fatalf("timing effect of Session #%d has %d times: %q", id, len(effect.times), match[2])
		}
		effects = append(effects, effect)
	}
	return effects
}

// sessionLiveRevision returns the live state revision that the row of the
// Session on the Operations page shows.
func sessionLiveRevision(t *testing.T, client *http.Client, address string, sessionID int64) int {
	t.Helper()
	page := getFrontendPage(t, client, address, sessionOperationsPath)
	match := frontendLiveRevision.FindStringSubmatch(frontendSessionArticle(t, page.body, sessionID))
	if len(match) != 2 {
		t.Fatalf("Operations row of Session #%d shows no revision", sessionID)
	}
	revision, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatalf("parse revision of Session #%d: %v", sessionID, err)
	}
	return revision
}

var frontendForecastEnd = regexp.MustCompile(`(?s)<p data-forecast-end>.*?datetime="([^"]+)"`)

// sessionForecastEnd returns the Forecast End of a Live Session that its
// row on the Operations page shows, at full precision.
func sessionForecastEnd(t *testing.T, client *http.Client, address string, sessionID int64) time.Time {
	t.Helper()
	page := getFrontendPage(t, client, address, sessionOperationsPath)
	match := frontendForecastEnd.FindStringSubmatch(frontendSessionArticle(t, page.body, sessionID))
	if len(match) != 2 {
		t.Fatalf("Operations row of Session #%d shows no Forecast End", sessionID)
	}
	forecastEnd, err := time.Parse(time.RFC3339Nano, match[1])
	if err != nil {
		t.Fatalf("parse Forecast End of Session #%d: %v", sessionID, err)
	}
	return forecastEnd
}

var frontendActiveEvent = regexp.MustCompile(`<p>\s*Active Event #(\d+),\s*generation (\d+) ·`)

// requireActiveEvent fails the test unless the Administration page answers
// 200 and its one activation paragraph names the Event and the activation
// generation.
func requireActiveEvent(t *testing.T, client *http.Client, address string, eventID int64, generation int) {
	t.Helper()
	page := getFrontendPage(t, client, address, "/backstage/administration")
	matches := frontendActiveEvent.FindAllStringSubmatch(page.body, -1)
	want := []string{strconv.FormatInt(eventID, 10), strconv.Itoa(generation)}
	if page.status != http.StatusOK || len(matches) != 1 || !slices.Equal(matches[0][1:], want) {
		t.Fatalf("Administration page = %d, activation %q, want Event %d generation %d",
			page.status, matches, eventID, generation)
	}
}

// sessionRunHistory returns the Run history panel of the Session on the
// Sessions page.
func sessionRunHistory(t *testing.T, client *http.Client, address string, sessionID int64) string {
	t.Helper()
	page := getFrontendPage(t, client, address,
		"/backstage/events/1/sessions?history="+strconv.FormatInt(sessionID, 10))
	if page.status != http.StatusOK {
		t.Fatalf("Run history of Session #%d = %d", sessionID, page.status)
	}
	return sessionHistoryPanel(t, page.body, sessionID)
}

// runHistoryIDs returns the Run IDs of a Run history panel.
func runHistoryIDs(t *testing.T, panel string) []int64 {
	t.Helper()
	var ids []int64
	for _, match := range frontendRunID.FindAllStringSubmatch(panel, -1) {
		id, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			t.Fatalf("parse Run ID %q: %v", match[1], err)
		}
		ids = append(ids, id)
	}
	return ids
}

// runHistoryTime returns the instant of a labeled time row of the first
// Run in a Run history panel, such as Actual Start, and false when the row
// shows no time.
func runHistoryTime(t *testing.T, panel, label string) (time.Time, bool) {
	t.Helper()
	row := regexp.MustCompile(`(?s)<dt>` + regexp.QuoteMeta(label) + `</dt>\s*<dd>(.*?)</dd>`).FindStringSubmatch(panel)
	if len(row) != 2 {
		t.Fatalf("Run history panel has no %s row: %q", label, panel)
	}
	match := frontendDateTime.FindStringSubmatch(row[1])
	if len(match) != 2 {
		return time.Time{}, false
	}
	instant, err := time.Parse(time.RFC3339, match[1])
	if err != nil {
		t.Fatalf("parse %s %q: %v", label, match[1], err)
	}
	return instant, true
}

// sessionAudits counts the Audit Entries of one Session command for the
// Session. A Succeeded entry counts under "Succeeded", and a Rejected
// entry under "Rejected:" and its reason.
func sessionAudits(t *testing.T, administrator *http.Client, address, action string, sessionID int64) map[string]int {
	t.Helper()
	entries, _ := readAuditHistory(t, administrator, address)
	counts := make(map[string]int)
	for _, entry := range entries {
		if entry.Action != action || entry.TargetType != "Session" || entry.TargetID != strconv.FormatInt(sessionID, 10) {
			continue
		}
		key := entry.Outcome
		if entry.Outcome == "Rejected" {
			key += ":" + entry.Reason
		}
		counts[key]++
	}
	return counts
}

// frontendAlertsContain reports whether an alert of the page contains the
// text.
func frontendAlertsContain(body, text string) bool {
	return slices.ContainsFunc(frontendAlerts(body), func(alert string) bool { return strings.Contains(alert, text) })
}

var frontendTargetPreview = regexp.MustCompile(
	`(?s)Current target </span>\s*<time\b[^>]*\bdatetime="([^"]+)".*?proposed target </span>\s*<time\b[^>]*\bdatetime="([^"]+)"`)

// targetPreviewTimes returns the current and the proposed target of an
// Adjust Target preview page.
func targetPreviewTimes(t *testing.T, preview frontendResponse) (current, proposed time.Time) {
	t.Helper()
	match := frontendTargetPreview.FindStringSubmatch(preview.body)
	if len(match) != 3 {
		t.Fatalf("Adjust Target preview = %d %q, want the current and the proposed target", preview.status, frontendAlerts(preview.body))
	}
	current, currentErr := time.Parse(time.RFC3339, match[1])
	proposed, proposedErr := time.Parse(time.RFC3339, match[2])
	if err := errors.Join(currentErr, proposedErr); err != nil {
		t.Fatalf("parse Adjust Target preview targets: %v", err)
	}
	return current, proposed
}

// entriesBlocker is one Start preflight blocker that the Entries page
// shows. EntryID is 0 for a blocker of the whole Competition.
type entriesBlocker struct {
	EntryID int64
	Code    string
}

var (
	entriesBlockerText = regexp.MustCompile(`(?s)<p class="error" role="alert">\s*(?:Entry #(\d+):\s*)?([a-z_]+):`)
	entriesDisposition = regexp.MustCompile(`<span class="badge" data-tone="[^"]*">(Pending|Included|Rejected)</span>`)
	entriesOrderText   = regexp.MustCompile(`(?s)Policy: ([^.]*)\.\s*Canonical order:\s*([^<]*?)\s*</p>`)
)

// competitionEntriesPath is the Entries page of a Competition of Event 1.
func competitionEntriesPath(sessionID int64) string {
	return "/backstage/events/1/competitions/" + strconv.FormatInt(sessionID, 10) + "/entries"
}

// competitionEntriesPage loads the Entries page of a Competition and fails
// unless it answers 200.
func competitionEntriesPage(t *testing.T, client *http.Client, address string, sessionID int64) frontendResponse {
	t.Helper()
	page := getFrontendPage(t, client, address, competitionEntriesPath(sessionID))
	if page.status != http.StatusOK {
		t.Fatalf("Competition Entries page = %d %q", page.status, page.body)
	}
	return page
}

// entriesForm returns what a browser submits for the first form of the
// Entries page that contains every marker. With an Entry ID, it reads only
// the article of that Entry. The page gives the CSRF token and the
// revisions.
func entriesForm(
	t *testing.T,
	client *http.Client,
	address string,
	sessionID, entryID int64,
	markers ...string,
) url.Values {
	t.Helper()
	body := competitionEntriesPage(t, client, address, sessionID).body
	if entryID > 0 {
		body = frontendEntryArticle(t, body, int(entryID))
	}
	return frontendFormFields(frontendForm(t, body, markers...))
}

// postEntries posts an Entries form and returns the answer without
// following a redirect.
func postEntries(t *testing.T, client *http.Client, address string, sessionID int64, values url.Values) frontendResponse {
	t.Helper()
	return postFrontendForm(t, withoutRedirects(client), address, competitionEntriesPath(sessionID), values)
}

var entriesReleaseHold = regexp.MustCompile(
	`(?s)<p class="cluster">\s*<span>Presentation: [^<]*</span>\s*<span>Result: [^<]*</span>(.*?)</p>`)

// entryReleaseHeld reports whether the status line of an Entry article
// shows the Entry Release Hold. The badge of an Attachment Version hold has
// the same text, so the article as a whole does not tell them apart.
func entryReleaseHeld(t *testing.T, article string) bool {
	t.Helper()
	matches := entriesReleaseHold.FindAllStringSubmatch(article, -1)
	if len(matches) != 1 {
		t.Fatalf("Entry article has %d status lines, want one: %q", len(matches), article)
	}
	return strings.Contains(matches[0][1], "Release Held")
}

// entriesCommand posts an Entries form and fails unless it answers 303 to
// the Entries page.
func entriesCommand(t *testing.T, client *http.Client, address string, sessionID int64, label string, values url.Values) {
	t.Helper()
	answer := postEntries(t, client, address, sessionID, values)
	if answer.status != http.StatusSeeOther {
		t.Fatalf("%s = %d %q", label, answer.status, frontendAlerts(answer.body))
	}
	requireFrontendCommandRedirect(t, label, answer, competitionEntriesPath(sessionID))
}

// createEntryThroughEntries creates an Entry with the Create Entry form
// and returns its ID. The name must be unique in the Competition.
func createEntryThroughEntries(
	t *testing.T,
	client *http.Client,
	address string,
	sessionID int64,
	commandID, name string,
) int64 {
	t.Helper()
	values := entriesForm(t, client, address, sessionID, 0, operationAction("create-entry"))
	values.Set("command_id", commandID)
	values.Set("entry_name", name)
	entriesCommand(t, client, address, sessionID, "create Entry "+name, values)
	return entryIDByName(t, competitionEntriesPage(t, client, address, sessionID).body, name)
}

// entryIDByName reads the ID of the one Entry article with the name.
func entryIDByName(t *testing.T, body, name string) int64 {
	t.Helper()
	matches := regexp.MustCompile(
		`<article id="entry-(\d+)">\s*<h3>`+regexp.QuoteMeta(html.EscapeString(name))+`</h3>`,
	).FindAllStringSubmatch(body, -1)
	if len(matches) != 1 {
		t.Fatalf("Entries page has %d Entries named %q: %q", len(matches), name, body)
	}
	id, err := strconv.ParseInt(matches[0][1], 10, 64)
	if err != nil {
		t.Fatalf("parse Entry ID %q: %v", matches[0][1], err)
	}
	return id
}

// entryRevision reads the revision of an Entry from the Entries page.
func entryRevision(t *testing.T, client *http.Client, address string, sessionID, entryID int64) int64 {
	t.Helper()
	body := competitionEntriesPage(t, client, address, sessionID).body
	revision, err := strconv.ParseInt(frontendEntryRevision(t, body, int(entryID)), 10, 64)
	if err != nil {
		t.Fatalf("parse Entry #%d revision: %v", entryID, err)
	}
	return revision
}

// entryDisposition reads the disposition badge of an Entry article.
func entryDisposition(t *testing.T, body string, entryID int64) string {
	t.Helper()
	match := entriesDisposition.FindStringSubmatch(frontendEntryArticle(t, body, int(entryID)))
	if match == nil {
		t.Fatalf("Entry #%d has no disposition badge: %q", entryID, body)
	}
	return match[1]
}

// entriesPreflight reads the Start preflight section of the Entries page:
// whether it says the Competition is ready, and its blockers in order.
func entriesPreflight(t *testing.T, body string) (bool, []entriesBlocker) {
	t.Helper()
	start := strings.Index(body, `id="start-preflight"`)
	if start == -1 {
		t.Fatalf("Entries page has no Start preflight: %q", body)
	}
	section, _, _ := strings.Cut(body[start:], "</section>")
	var blockers []entriesBlocker
	for _, match := range entriesBlockerText.FindAllStringSubmatch(section, -1) {
		blocker := entriesBlocker{Code: match[2]}
		if match[1] != "" {
			id, err := strconv.ParseInt(match[1], 10, 64)
			if err != nil {
				t.Fatalf("parse blocker Entry ID %q: %v", match[1], err)
			}
			blocker.EntryID = id
		}
		blockers = append(blockers, blocker)
	}
	return strings.Contains(section, "Ready to start."), blockers
}

// entriesBlockerCodes reads the codes of the Start preflight blockers.
func entriesBlockerCodes(t *testing.T, client *http.Client, address string, sessionID int64) []string {
	t.Helper()
	ready, blockers := entriesPreflight(t, competitionEntriesPage(t, client, address, sessionID).body)
	codes := make([]string, 0, len(blockers))
	for _, blocker := range blockers {
		codes = append(codes, blocker.Code)
	}
	if ready == (len(codes) > 0) {
		t.Fatalf("Start preflight says ready %t with blockers %v", ready, codes)
	}
	return codes
}

// entriesOrder reads the Entry order section: the policy text and the
// canonical Entry IDs.
func entriesOrder(t *testing.T, body string) (string, []int64) {
	t.Helper()
	match := entriesOrderText.FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("Entries page has no Entry order: %q", body)
	}
	var ids []int64
	if text := strings.TrimSpace(match[2]); text != "none" {
		for field := range strings.SplitSeq(text, ",") {
			id, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
			if err != nil {
				t.Fatalf("parse canonical Entry ID %q: %v", field, err)
			}
			ids = append(ids, id)
		}
	}
	return strings.TrimSpace(match[1]), ids
}

// attachmentReadinessForm returns the Final and Primary form of an
// Attachment Version on the Entries page.
func attachmentReadinessForm(
	t *testing.T,
	client *http.Client,
	address string,
	sessionID, entryID, versionID int64,
) url.Values {
	t.Helper()
	// The Entry article ends at the first Version section, so the form is
	// found on the whole page by its Entry and Version.
	return entriesForm(t, client, address, sessionID, 0, operationAction("attachment-readiness"),
		`name="entry_id" value="`+strconv.FormatInt(entryID, 10)+`"`,
		`name="version_id" value="`+strconv.FormatInt(versionID, 10)+`"`)
}

// setAttachmentReadiness posts the Final and Primary form of an Attachment
// Version at its current readiness revision.
func setAttachmentReadiness(
	t *testing.T,
	client *http.Client,
	address string,
	sessionID, entryID, versionID int64,
	commandID string,
	final, primary bool,
) {
	t.Helper()
	values := attachmentReadinessForm(t, client, address, sessionID, entryID, versionID)
	values.Set("command_id", commandID)
	values.Del("final")
	values.Del("primary")
	if final {
		values.Set("final", "true")
	}
	if primary {
		values.Set("primary", "true")
	}
	entriesCommand(t, client, address, sessionID, "set Attachment readiness "+commandID, values)
}

// configureReadinessThroughEntries posts the readiness form at its
// current revision.
func configureReadinessThroughEntries(
	t *testing.T,
	client *http.Client,
	address string,
	sessionID int64,
	commandID string,
	review, delivery bool,
) {
	t.Helper()
	values := entriesForm(t, client, address, sessionID, 0, operationAction("configure-readiness"))
	values.Set("command_id", commandID)
	values.Del("require_entry_review")
	values.Del("file_delivery_required")
	if review {
		values.Set("require_entry_review", "true")
	}
	if delivery {
		values.Set("file_delivery_required", "true")
	}
	entriesCommand(t, client, address, sessionID, "configure readiness "+commandID, values)
}

// TestFrontendFormReaderFollowsBrowserSubmission pins the form reader of
// the acceptance helpers to what a browser submits, and to one form per
// lookup.
func TestFrontendFormReaderFollowsBrowserSubmission(t *testing.T) {
	form := `<form method="post">` +
		`<input type="hidden" name="action" value="draft">` +
		`<input type="text" name="title" value="Kept">` +
		`<input type="text" name="frozen" value="Skipped" disabled>` +
		`<input type="checkbox" name="hold" value="true" checked>` +
		`<input type="checkbox" name="final" value="true">` +
		`<textarea name="notes">Line</textarea>` +
		`<textarea name="locked" disabled>Skipped</textarea>` +
		`<select name="type"><option value="A" selected>A</option><option value="B" selected>B</option></select>` +
		`<select name="lane"><option value="1" disabled>1</option><option value="2">2</option></select>` +
		`<select name="track"><option value="3" selected disabled>3</option><option value="4">4</option></select>` +
		`<select name="off" disabled><option value="5">5</option></select>` +
		`<button type="submit" name="go" value="1">Go</button>` +
		`</form>`
	want := url.Values{
		"action": {"draft"}, "title": {"Kept"}, "hold": {"true"}, "notes": {"Line"},
		"type": {"B"}, "lane": {"2"},
	}
	if got := frontendFormFields(form); !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("form fields = %v, want %v", got, want)
	}
	page := form + `<form method="post"><input type="hidden" name="action" value="draft"></form>`
	if forms := frontendFormsWith(page, `name="action" value="draft"`); len(forms) != 2 {
		t.Errorf("forms with the Draft action = %d, want both", len(forms))
	}
	if forms := frontendFormsWith(page, `name="action" value="draft"`, `name="title"`); len(forms) != 1 || forms[0] != form {
		t.Errorf("forms with the Draft action and the title = %q, want the first form alone", forms)
	}
}
