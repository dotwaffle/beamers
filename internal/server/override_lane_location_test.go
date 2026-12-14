package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/overrides"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/store/storetest"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// laneLocationFixture is an active Event with three Locations:
//
//   - `Main "Hall"` holds the Lanes "Talks" and "Workshops";
//   - "Annex" holds only the Lane "Annex Stage";
//   - "Studio" holds the Lane "Studio Stage" and the retired Lane "Legacy".
//
// Each Location has one Display.
type laneLocationFixture struct {
	application  *application
	installation *operations.Installation
	producer     auth.Account
	eventID      int
	laneIDs      map[string]int
	displayIDs   map[string]int
	database     string
}

// mainHall is the name of the Location with two Lanes. It holds quotation
// marks, which a refusal shows as written.
const mainHall = `Main "Hall"`

func newLaneLocationFixture(t *testing.T) *laneLocationFixture {
	t.Helper()
	application, token, installation, _ := newDiagnosticsTestApplication(
		t, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080},
	)
	producer, err := installation.Authentication().Sessions().Authenticate(t.Context(), token)
	if err != nil {
		t.Fatalf("authenticate Administrator: %v", err)
	}
	now := time.Now().UTC()
	event, err := installation.Events().Create(t.Context(), producer, events.CreateInput{
		Name: "Lane Location Event", PlannedStartDate: now.Format(time.DateOnly),
		PlannedEndDate: now.AddDate(0, 0, 1).Format(time.DateOnly),
		Timezone:       "UTC", EventLocale: "en-US", ContentLanguage: "en",
		EventDayBoundary: "06:00", EntryDefaultDisposition: "Included",
		CommandID: "lane-location-create-event",
	})
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	if _, err = installation.Events().GrantEventAccess(
		t.Context(), producer, event.ID, producer.ID, "Producer", "lane-location-grant-producer",
	); err != nil {
		t.Fatalf("grant Producer: %v", err)
	}
	if producer, err = installation.Authentication().Sessions().Authenticate(t.Context(), token); err != nil {
		t.Fatalf("refresh Producer: %v", err)
	}
	start := now.Add(2 * time.Hour).Truncate(time.Minute)
	if _, err = installation.RundownCommands().EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: event.ID, CommandID: "lane-location-edit-draft",
		Locations: []rundown.LocationDraftInput{
			{Ref: "hall", Name: mainHall},
			{Ref: "annex", Name: "Annex"},
			{Ref: "studio", Name: "Studio"},
		},
		Lanes: []rundown.LaneDraftInput{
			{Ref: "talks", Name: "Talks", Location: rundown.TargetRef{Ref: "hall"}},
			{Ref: "workshops", Name: "Workshops", Location: rundown.TargetRef{Ref: "hall"}},
			{Ref: "annex-stage", Name: "Annex Stage", Location: rundown.TargetRef{Ref: "annex"}},
			{Ref: "studio-stage", Name: "Studio Stage", Location: rundown.TargetRef{Ref: "studio"}},
			{Ref: "legacy", Name: "Legacy", Location: rundown.TargetRef{Ref: "studio"}},
		},
		Sessions: []rundown.SessionDraftInput{{
			Ref: "talk", Title: "Talk", Type: rundown.SessionPresentation,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       start, PlannedEnd: start.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 10 * time.Minute,
			StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
			Lanes: []rundown.TargetRef{{Ref: "talks"}},
		}},
	}); err != nil {
		t.Fatalf("stage Rundown: %v", err)
	}
	preview, err := installation.RundownQueries().PublishPreview(
		t.Context(), producer, rundown.PublishPreviewInput{EventID: event.ID},
	)
	if err != nil || len(preview.ValidationFailures) != 0 {
		t.Fatalf("preview Rundown = %+v, %v", preview.ValidationFailures, err)
	}
	if _, err = installation.RundownCommands().Publish(t.Context(), producer, rundown.PublishInput{
		EventID: event.ID, CommandID: "lane-location-publish",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish Rundown: %v", err)
	}
	preflight, err := installation.Activation().Preflight(t.Context(), producer, event.ID)
	if err != nil || len(preflight.Blockers) != 0 {
		t.Fatalf("preflight Event = %+v, %v", preflight.Blockers, err)
	}
	if _, err = installation.Activation().Activate(t.Context(), producer, activation.ActivateInput{
		EventID: event.ID, CommandID: "lane-location-activate", Confirmation: preflight.Confirmation,
	}); err != nil {
		t.Fatalf("activate Event: %v", err)
	}
	published, err := installation.RundownQueries().CrewRundown(t.Context(), producer, event.ID)
	if err != nil {
		t.Fatalf("load Published Rundown: %v", err)
	}
	fixture := &laneLocationFixture{
		application: application, installation: installation, producer: producer,
		eventID: event.ID, laneIDs: make(map[string]int), displayIDs: make(map[string]int),
		database: filepath.Join(application.config.DataDir, "beamers.db"),
	}
	for _, lane := range published.Lanes {
		fixture.laneIDs[lane.Name] = lane.ID
	}
	if len(fixture.laneIDs) != 5 {
		t.Fatalf("Published Lanes = %+v, want five", published.Lanes)
	}
	for _, location := range published.Locations {
		enrollment, enrollErr := installation.Displays().EnrollmentForBrowser(t.Context(), "", "")
		if enrollErr != nil {
			t.Fatalf("issue Display Enrollment: %v", enrollErr)
		}
		claimed, claimErr := installation.Displays().ClaimEnrollment(t.Context(), producer, displays.ClaimInput{
			Code: enrollment.Code, Name: location.Name + " Display",
			CommandID: "lane-location-claim-" + strconv.Itoa(location.ID),
		})
		if claimErr != nil {
			t.Fatalf("claim Display: %v", claimErr)
		}
		if _, assignErr := installation.Displays().Assign(t.Context(), producer, displays.AssignInput{
			DisplayID: claimed.ID, EventID: event.ID, LocationID: location.ID,
			ViewKey: "location-signage", CommandID: "lane-location-assign-" + strconv.Itoa(location.ID),
		}); assignErr != nil {
			t.Fatalf("assign Display to %s: %v", location.Name, assignErr)
		}
		fixture.displayIDs[location.Name] = claimed.ID
	}
	if err = storetest.RetireLatestPublishedVersion(
		t.Context(), fixture.database, "Lane", fixture.laneIDs["Legacy"],
	); err != nil {
		t.Fatalf("retire the Legacy Lane: %v", err)
	}
	return fixture
}

// operator returns the Producer as an Operator who holds only the named
// Lanes.
func (fixture *laneLocationFixture) operator(laneNames ...string) auth.Account {
	operator := fixture.producer
	operator.Administrator = false
	operator.EventRoles = map[int]viewer.Role{fixture.eventID: viewer.Operator}
	laneIDs := make(map[int]struct{}, len(laneNames))
	for _, name := range laneNames {
		laneIDs[fixture.laneIDs[name]] = struct{}{}
	}
	operator.EventScopes = map[int]viewer.EventScope{fixture.eventID: {LaneIDs: laneIDs}}
	return operator
}

func (fixture *laneLocationFixture) laneNotice(laneID int, commandID string) overrides.PriorityInput {
	return overrides.PriorityInput{
		EventID: fixture.eventID, Target: overrides.Target{Type: store.DisplayOverrideTargetLane, ID: laneID},
		Text: "Doors close soon", Presentation: "Overlay", UntilCleared: true, CommandID: commandID,
	}
}

// activeDisplayIDs returns the Displays of every active Override, as the
// Producer sees them.
func (fixture *laneLocationFixture) activeDisplayIDs(t *testing.T) [][]int {
	t.Helper()
	active, err := fixture.installation.Overrides().ListActive(t.Context(), fixture.producer, fixture.eventID)
	if err != nil {
		t.Fatalf("list active Overrides: %v", err)
	}
	result := make([][]int, 0, len(active))
	for _, item := range active {
		ids := make([]int, 0, len(item.Displays))
		for _, display := range item.Displays {
			ids = append(ids, display.ID)
		}
		result = append(result, ids)
	}
	return result
}

// receiptRejection returns the rejection that the Command Receipt of
// commandID records, or nil when it records a success.
func (fixture *laneLocationFixture) receiptRejection(t *testing.T, commandID string) *store.CommandRejection {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+fixture.database+"?mode=ro")
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close database: %v", closeErr)
		}
	}()
	var outcome string
	if err = database.QueryRowContext(
		t.Context(), "SELECT outcome_json FROM command_receipts WHERE command_id = ?", commandID,
	).Scan(&outcome); err != nil {
		t.Fatalf("read Command Receipt %s: %v", commandID, err)
	}
	var envelope struct {
		Rejected *store.CommandRejection `json:"rejected"`
	}
	if err = json.Unmarshal([]byte(outcome), &envelope); err != nil {
		t.Fatalf("decode Command Receipt %s: %v", commandID, err)
	}
	return envelope.Rejected
}

// TestLaneOverrideNeedsEveryLaneInItsLocation proves that a Lane-targeted
// Override needs a grant on every non-retired Lane in the Location of the
// Lane. The Override reaches every Display in that Location, and those
// Displays also show the other Lanes there. The subtests share one Event and
// count its active Overrides, so they run in sequence.
func TestLaneOverrideNeedsEveryLaneInItsLocation(t *testing.T) {
	fixture := newLaneLocationFixture(t)
	service := fixture.installation.Overrides()
	talks := fixture.laneIDs["Talks"]

	t.Run("a grant on one of two Lanes is refused", func(t *testing.T) {
		operator := fixture.operator("Talks", "Annex Stage", "Studio Stage")
		preview, err := service.PreviewUrgentNotice(t.Context(), operator, fixture.laneNotice(talks, ""))
		var refusal *store.DisplayOverrideLocationScopeError
		if !errors.As(err, &refusal) || refusal.LocationName != mainHall {
			t.Fatalf("preview = %+v, %v; want the Location refusal", preview, err)
		}
		_, err = service.ActivateUrgentNotice(t.Context(), operator, fixture.laneNotice(talks, "lane-one-of-two"))
		if !errors.As(err, &refusal) || !errors.Is(err, overrides.ErrScopeDenied) {
			t.Fatalf("activate = %v, want the Location refusal", err)
		}
		if active := fixture.activeDisplayIDs(t); len(active) != 0 {
			t.Fatalf("active Overrides after the refusal = %v, want none", active)
		}
		rejection := fixture.receiptRejection(t, "lane-one-of-two")
		if rejection == nil || rejection.Code != "override_scope_denied" ||
			!strings.Contains(rejection.Message, `Location "`+mainHall+`"`) ||
			!strings.Contains(rejection.Message, "every Lane") ||
			strings.Contains(rejection.Message, "Workshops") {
			t.Fatalf("receipt rejection = %+v, want the Location refusal", rejection)
		}
		// A replay restores the refusal from its code, so it returns the
		// plain sentinel, not the Location refusal.
		_, err = service.ActivateUrgentNotice(t.Context(), operator, fixture.laneNotice(talks, "lane-one-of-two"))
		if !errors.Is(err, overrides.ErrScopeDenied) || errors.As(err, &refusal) ||
			err.Error() != store.ErrDisplayOverrideScope.Error() {
			t.Fatalf("replay = %v, want the plain %v", err, overrides.ErrScopeDenied)
		}
	})

	t.Run("a refusal of a Lane that is not granted stays the same", func(t *testing.T) {
		operator := fixture.operator("Annex Stage")
		for _, test := range []struct{ name, commandID string }{
			{"Talks", "lane-not-granted"},
			{"missing", "lane-missing"},
		} {
			laneID := fixture.laneIDs[test.name]
			if laneID == 0 {
				laneID = 1_000_000
			}
			_, err := service.ActivateUrgentNotice(t.Context(), operator, fixture.laneNotice(laneID, test.commandID))
			var refusal *store.DisplayOverrideLocationScopeError
			if !errors.Is(err, overrides.ErrScopeDenied) || errors.As(err, &refusal) {
				t.Fatalf("activate %s = %v, want the plain scope refusal", test.name, err)
			}
			rejection := fixture.receiptRejection(t, test.commandID)
			if rejection == nil || rejection.Code != "override_scope_denied" ||
				rejection.Message != store.ErrDisplayOverrideScope.Error() {
				t.Fatalf("receipt rejection of %s = %+v, want the plain scope refusal", test.name, rejection)
			}
		}
	})

	t.Run("a retired Lane in the Location does not block", func(t *testing.T) {
		operator := fixture.operator("Studio Stage")
		activated, err := service.ActivateUrgentNotice(
			t.Context(), operator, fixture.laneNotice(fixture.laneIDs["Studio Stage"], "lane-retired-sibling"),
		)
		if err != nil {
			t.Fatalf("activate with a retired sibling Lane: %v", err)
		}
		clearOverride(t, service, operator, activated, "clear-retired-sibling")
	})

	t.Run("one Lane in its own Location is allowed", func(t *testing.T) {
		operator := fixture.operator("Annex Stage")
		activated, err := service.ActivateUrgentNotice(
			t.Context(), operator, fixture.laneNotice(fixture.laneIDs["Annex Stage"], "lane-alone"),
		)
		if err != nil {
			t.Fatalf("activate the only Lane in a Location: %v", err)
		}
		if active := fixture.activeDisplayIDs(t); len(active) != 1 ||
			len(active[0]) != 1 || active[0][0] != fixture.displayIDs["Annex"] {
			t.Fatalf("active Override Displays = %v, want the Annex Display", active)
		}
		clearOverride(t, service, operator, activated, "clear-lane-alone")
	})

	t.Run("a grant on both Lanes is allowed", func(t *testing.T) {
		operator := fixture.operator("Talks", "Workshops")
		activated, err := service.ActivateUrgentNotice(t.Context(), operator, fixture.laneNotice(talks, "lane-both"))
		if err != nil {
			t.Fatalf("activate with both Lanes: %v", err)
		}
		if active := fixture.activeDisplayIDs(t); len(active) != 1 ||
			len(active[0]) != 1 || active[0][0] != fixture.displayIDs[mainHall] {
			t.Fatalf("active Override Displays = %v, want the Display of the hall", active)
		}
		partial := fixture.operator("Talks")
		listed, err := service.ListActive(t.Context(), partial, fixture.eventID)
		if err != nil || len(listed) != 0 {
			t.Fatalf("active Overrides for one of two Lanes = %+v, %v; want none", listed, err)
		}
		_, err = service.Clear(t.Context(), partial, overrides.ClearInput{
			EventID: fixture.eventID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
			CommandID: "clear-lane-partial",
		})
		var refusal *store.DisplayOverrideLocationScopeError
		if !errors.As(err, &refusal) || refusal.LocationName != mainHall ||
			!errors.Is(err, overrides.ErrScopeDenied) {
			t.Fatalf("clear with one of two Lanes = %v, want the Location refusal", err)
		}
		rejection := fixture.receiptRejection(t, "clear-lane-partial")
		if rejection == nil || rejection.Code != "override_scope_denied" ||
			!strings.Contains(rejection.Message, `Location "`+mainHall+`"`) {
			t.Fatalf("Clear receipt rejection = %+v, want the Location refusal", rejection)
		}
		clearOverride(t, service, operator, activated, "clear-lane-both")
	})
}

func clearOverride(
	t *testing.T,
	service *overrides.Service,
	actor auth.Account,
	activated overrides.Override,
	commandID string,
) {
	t.Helper()
	if _, err := service.Clear(t.Context(), actor, overrides.ClearInput{
		EventID: activated.EventID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
		CommandID: commandID,
	}); err != nil {
		t.Fatalf("clear Override %d: %v", activated.ID, err)
	}
}

// TestLaneOverrideRouteNamesTheLocation sends a Lane-targeted Urgent Notice
// through the crew JSON routes (activation and preview) and the Backstage
// control form. The actor is an Operator with a grant on one of the two
// Lanes in the Location. Each route refuses and names the Location.
func TestLaneOverrideRouteNamesTheLocation(t *testing.T) {
	t.Parallel()
	fixture := newLaneLocationFixture(t)
	const password = "operator correct horse battery staple"
	account, err := fixture.installation.Authentication().Accounts().CreateAccountWithDisplayName(
		t.Context(), fixture.producer, "talks-operator", "Talks Operator", password, "lane-route-create-operator",
	)
	if err != nil {
		t.Fatalf("create Operator: %v", err)
	}
	if _, err = fixture.installation.Events().GrantScopedEventAccess(
		t.Context(), fixture.producer, fixture.eventID, events.GrantInput{
			AccountID: account.ID, Role: "Operator", LaneIDs: []int{fixture.laneIDs["Talks"]},
			CommandID: "lane-route-grant-operator",
		},
	); err != nil {
		t.Fatalf("grant Operator: %v", err)
	}
	session, err := fixture.installation.Authentication().Sessions().SignIn(
		t.Context(), account.Handle, password, auth.CrewSession,
	)
	if err != nil {
		t.Fatalf("sign in Operator: %v", err)
	}
	beamers := httptestServer(t, fixture.application)
	client := submissionBrowserClient(t, beamers.URL, session.Token)
	const want = `This Override reaches every Display in Location "` + mainHall + `". It needs a grant on every Lane there.`

	body, err := json.Marshal(map[string]any{
		"target":       map[string]any{"type": "Lane", "id": fixture.laneIDs["Talks"]},
		"text":         "Doors close soon",
		"presentation": "Overlay", "until_cleared": true, "command_id": "lane-route-json",
	})
	if err != nil {
		t.Fatalf("encode Urgent Notice: %v", err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		beamers.URL+"/crew/events/"+strconv.Itoa(fixture.eventID)+"/urgent-notices", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("create Urgent Notice request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	status, text := readResponse(t, client, request)
	if status != http.StatusForbidden || strings.TrimSpace(text) != want {
		t.Fatalf("JSON route = %d %q, want %d %q", status, text, http.StatusForbidden, want)
	}
	request, err = http.NewRequestWithContext(t.Context(), http.MethodPost,
		beamers.URL+"/crew/events/"+strconv.Itoa(fixture.eventID)+"/urgent-notices/preview", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("create Urgent Notice preview request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	status, text = readResponse(t, client, request)
	if status != http.StatusForbidden || strings.TrimSpace(text) != want {
		t.Fatalf("JSON preview route = %d %q, want %d %q", status, text, http.StatusForbidden, want)
	}
	if rejection := fixture.receiptRejection(t, "lane-route-json"); rejection == nil ||
		rejection.Code != "override_scope_denied" {
		t.Fatalf("JSON route receipt rejection = %+v, want override_scope_denied", rejection)
	}

	form := url.Values{
		"csrf_token":    {submissionCSRF(t, client, beamers.URL)},
		"build_version": {"test"},
		"action":        {"activate-urgent-notice"}, "confirmed": {"true"},
		"command_id":  {"lane-route-form"},
		"target_type": {"Lane"}, "target_id": {strconv.Itoa(fixture.laneIDs["Talks"])},
		"text": {"Doors close soon"}, "presentation": {"Overlay"}, "until_cleared": {"true"},
	}
	request, err = http.NewRequestWithContext(t.Context(), http.MethodPost,
		beamers.URL+controlPath(fixture.eventID), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("create control form request: %v", err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, text = readResponse(t, client, request)
	if status != http.StatusForbidden ||
		!strings.Contains(text, "This Override reaches every Display in Location &#34;Main &#34;Hall&#34;&#34;.") {
		t.Fatalf("control form = %d, want %d and the Location refusal in:\n%s", status, http.StatusForbidden, text)
	}
	if rejection := fixture.receiptRejection(t, "lane-route-form"); rejection == nil ||
		rejection.Code != "override_scope_denied" {
		t.Fatalf("control form receipt rejection = %+v, want override_scope_denied", rejection)
	}
	if active := fixture.activeDisplayIDs(t); len(active) != 0 {
		t.Fatalf("active Overrides after the refusals = %v, want none", active)
	}
}

func readResponse(t *testing.T, client *http.Client, request *http.Request) (int, string) {
	t.Helper()
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("send %s: %v", request.URL.Path, err)
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if err = errors.Join(readErr, closeErr); err != nil {
		t.Fatalf("read %s: %v", request.URL.Path, err)
	}
	return response.StatusCode, string(body)
}
