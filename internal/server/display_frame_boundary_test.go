package server

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/overrides"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store"
)

// boundaryClock is the injected clock of a real-store boundary test.
type boundaryClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *boundaryClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *boundaryClock) set(now time.Time) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = now
}

// boundaryFixture is an active Event with one Display in the Main Hall, on
// real storage, with an injected clock.
type boundaryFixture struct {
	installation *operations.Installation
	actor        auth.Account
	clock        *boundaryClock
	tickets      *displaystream.Hub
	eventID      int
	displayID    int
	locationID   int
	credential   string
	dataDir      string
}

var boundaryFixtureStart = time.Date(2026, 8, 21, 9, 30, 0, 0, time.UTC)

// newBoundaryFixture publishes and activates an Event with two Main Hall
// Sessions, 10:00 to 11:00 and 11:00 to 12:00 UTC, and assigns a Display to
// the Main Hall with viewKey and the Display Group "stage".
func newBoundaryFixture(t *testing.T, viewKey string) *boundaryFixture {
	t.Helper()
	clock := &boundaryClock{now: boundaryFixtureStart}
	dataDir := t.TempDir()
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	installation, err := operations.OpenInstallationWithConfig(t.Context(), operations.OpenConfig{
		DataDir: dataDir, Now: clock.Now,
	})
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := installation.Close(); closeErr != nil {
			t.Errorf("close installation: %v", closeErr)
		}
	})
	tickets, err := displaystream.NewProcess(displaySubscriberQueueCapacity)
	if err != nil {
		t.Fatalf("create Display stream: %v", err)
	}
	bootstrap, err := installation.Authentication().Accounts().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	session, err := installation.Authentication().Accounts().BootstrapAdministrator(
		t.Context(), bootstrap, "Administrator", "correct horse battery staple", auth.CrewSession,
	)
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	event, err := installation.Events().Create(t.Context(), session.Account, events.CreateInput{
		Name: "Boundary Event", PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-22",
		Timezone: "UTC", EventLocale: "en-GB", ContentLanguage: "en",
		EventDayBoundary: "06:00", EntryDefaultDisposition: "Included",
		CommandID: "boundary-create-event",
	})
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	if _, err = installation.Events().GrantEventAccess(
		t.Context(), session.Account, event.ID, session.Account.ID, "Producer", "boundary-grant-producer",
	); err != nil {
		t.Fatalf("grant Producer: %v", err)
	}
	actor, err := installation.Authentication().Sessions().Authenticate(t.Context(), session.Token)
	if err != nil {
		t.Fatalf("refresh authorization: %v", err)
	}
	publishBoundaryRundown(t, installation, actor, event.ID)
	preflight, err := installation.Activation().Preflight(t.Context(), actor, event.ID)
	if err != nil || len(preflight.Blockers) != 0 {
		t.Fatalf("preflight Event = %+v, %v", preflight.Blockers, err)
	}
	if _, err = installation.Activation().Activate(t.Context(), actor, activation.ActivateInput{
		EventID: event.ID, CommandID: "boundary-activate-event", Confirmation: preflight.Confirmation,
	}); err != nil {
		t.Fatalf("activate Event: %v", err)
	}
	published, err := installation.RundownQueries().CrewRundown(t.Context(), actor, event.ID)
	if err != nil || len(published.Locations) != 1 {
		t.Fatalf("load published Rundown = %+v, %v", published.Locations, err)
	}

	enrollment, err := installation.Displays().EnrollmentForBrowser(t.Context(), "", "")
	if err != nil {
		t.Fatalf("issue Display Enrollment: %v", err)
	}
	claimed, err := installation.Displays().ClaimEnrollment(t.Context(), actor, displays.ClaimInput{
		Code: enrollment.Code, Name: "Main Hall", CommandID: "boundary-claim",
	})
	if err != nil {
		t.Fatalf("claim Display: %v", err)
	}
	fixture := &boundaryFixture{
		installation: installation, actor: actor, clock: clock, tickets: tickets,
		eventID: event.ID, displayID: claimed.ID, locationID: published.Locations[0].ID,
		credential: enrollment.Credential, dataDir: dataDir,
	}
	fixture.assign(t, viewKey, "boundary-assign")
	return fixture
}

func publishBoundaryRundown(t *testing.T, installation *operations.Installation, actor auth.Account, eventID int) {
	t.Helper()
	session := func(ref, title string, start time.Time) rundown.SessionDraftInput {
		return rundown.SessionDraftInput{
			Ref: ref, Title: title, Type: rundown.SessionPresentation,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       start, PlannedEnd: start.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedDuration, MinimumDuration: time.Minute,
			StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
			Lanes:     []rundown.TargetRef{{Ref: "main-lane"}},
			Locations: []rundown.TargetRef{{Ref: "main"}},
			Tracks:    []rundown.TargetRef{{Ref: "general"}},
		}
	}
	if _, err := installation.RundownCommands().EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "boundary-edit-rundown",
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"},
		}},
		Tracks: []rundown.TrackDraftInput{{Ref: "general", Name: "General"}},
		Sessions: []rundown.SessionDraftInput{
			session("keynote", "Opening Keynote", time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)),
			session("workshop", "Workshop", time.Date(2026, 8, 21, 11, 0, 0, 0, time.UTC)),
		},
	}); err != nil {
		t.Fatalf("stage Rundown: %v", err)
	}
	preview, err := installation.RundownQueries().PublishPreview(
		t.Context(), actor, rundown.PublishPreviewInput{EventID: eventID},
	)
	if err != nil || len(preview.ValidationFailures) != 0 {
		t.Fatalf("preview Rundown = %v, %v", preview.ValidationFailures, err)
	}
	if _, err = installation.RundownCommands().Publish(t.Context(), actor, rundown.PublishInput{
		EventID: eventID, CommandID: "boundary-publish-rundown",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish Rundown: %v", err)
	}
}

func (fixture *boundaryFixture) assign(t *testing.T, viewKey, commandID string) {
	t.Helper()
	if _, err := fixture.installation.Displays().Assign(t.Context(), fixture.actor, displays.AssignInput{
		DisplayID: fixture.displayID, EventID: fixture.eventID, LocationID: fixture.locationID,
		ViewKey: viewKey, DisplayGroupKeys: []string{"stage"}, CommandID: commandID,
	}); err != nil {
		t.Fatalf("assign Display to %s: %v", viewKey, err)
	}
}

// frameAt reads the frame of the Display at the instant at, through the
// real store.
func (fixture *boundaryFixture) frameAt(t *testing.T, at time.Time) displays.Frame {
	t.Helper()
	fixture.clock.set(at)
	frame, err := fixture.installation.Displays().Frame(t.Context(), fixture.credential, fixture.tickets)
	if err != nil {
		t.Fatalf("Display frame at %s: %v", at.Format(time.RFC3339), err)
	}
	return frame
}

// crossBoundary reads the frame at at, checks that it names want as its
// next refresh, that the digest holds just before want, and returns the
// frame at want.
func (fixture *boundaryFixture) crossBoundary(t *testing.T, at, want time.Time) (before, after displays.Frame) {
	t.Helper()
	before = fixture.frameAt(t, at)
	if !before.NextRefreshAt.Equal(want) {
		t.Fatalf("next refresh at %s = %v, want %v", at.Format(time.RFC3339), before.NextRefreshAt, want)
	}
	if just := fixture.frameAt(t, want.Add(-time.Millisecond)); just.Digest != before.Digest {
		t.Fatalf("frame changed before its next refresh %v", want)
	}
	after = fixture.frameAt(t, want)
	if after.Digest == before.Digest {
		t.Fatalf("frame at its next refresh %v did not change", want)
	}
	if !after.NextRefreshAt.IsZero() && !after.NextRefreshAt.After(want) {
		t.Fatalf("next refresh after %v = %v, want later", want, after.NextRefreshAt)
	}
	return before, after
}

// TestRealStoreFrameCrossesAForecastEnd moves a Location Signage Display
// across the Forecast End of the first Session.
func TestRealStoreFrameCrossesAForecastEnd(t *testing.T) {
	t.Parallel()
	fixture := newBoundaryFixture(t, "location-signage")
	forecastEnd := time.Date(2026, 8, 21, 11, 0, 0, 0, time.UTC)
	before, after := fixture.crossBoundary(t, boundaryFixtureStart, forecastEnd)
	if !strings.Contains(before.Main, "Opening Keynote") {
		t.Errorf("frame before the Forecast End does not show the first Session")
	}
	if strings.Contains(after.Main, "Opening Keynote") || !strings.Contains(after.Main, "Workshop") {
		t.Errorf("frame after the Forecast End does not move to the second Session")
	}
}

// TestRealStoreFrameCrossesAnEventDayBoundary moves a Timeline Display
// across the Event Day Boundary after every Session ended. The day stays on
// the Timeline, and its now-line leaves it.
func TestRealStoreFrameCrossesAnEventDayBoundary(t *testing.T) {
	t.Parallel()
	fixture := newBoundaryFixture(t, "timeline")
	at := time.Date(2026, 8, 22, 5, 0, 0, 0, time.UTC)
	dayBoundary := time.Date(2026, 8, 22, 6, 0, 0, 0, time.UTC)
	before, after := fixture.crossBoundary(t, at, dayBoundary)
	if !strings.Contains(before.Main, "Workshop") || !strings.Contains(before.Main, "display-timeline-now") {
		t.Errorf("Timeline before the Event Day Boundary does not show the day with its now-line")
	}
	if strings.Contains(after.Main, "display-timeline-now") {
		t.Errorf("Timeline after the Event Day Boundary keeps the now-line in the previous day")
	}
}

// TestRealStoreFrameCrossesAnOverrideExpiry moves a Display across the
// expiry of a timed Override, first with nothing beneath it, then with a
// lower Override that takes the screen.
func TestRealStoreFrameCrossesAnOverrideExpiry(t *testing.T) {
	t.Parallel()
	fixture := newBoundaryFixture(t, "location-signage")
	overrideService := fixture.installation.Overrides()
	fixture.clock.set(boundaryFixtureStart)
	if _, err := overrideService.ActivateTechnicalDifficulties(t.Context(), fixture.actor,
		overrides.TechnicalDifficultiesInput{
			EventID: fixture.eventID, TargetGroupKey: "stage", Text: "Please stand by",
			DurationSeconds: 300, CommandID: "boundary-timed-difficulties",
		}); err != nil {
		t.Fatalf("activate timed Technical Difficulties: %v", err)
	}
	expiry := boundaryFixtureStart.Add(5 * time.Minute)
	before, after := fixture.crossBoundary(t, boundaryFixtureStart, expiry)
	if !strings.Contains(before.Main, `data-override-kind="TechnicalDifficulties"`) {
		t.Error("frame before the expiry does not show Technical Difficulties")
	}
	if strings.Contains(after.Main, "data-override-kind") || !strings.Contains(after.Main, "Opening Keynote") {
		t.Error("frame after the expiry does not show the View")
	}

	replaced := boundaryFixtureStart.Add(10 * time.Minute)
	fixture.clock.set(replaced)
	if _, err := overrideService.ActivateTechnicalDifficulties(t.Context(), fixture.actor,
		overrides.TechnicalDifficultiesInput{
			EventID: fixture.eventID, TargetGroupKey: "stage", Text: "Please stand by",
			UntilCleared: true, CommandID: "boundary-lasting-difficulties",
		}); err != nil {
		t.Fatalf("activate lasting Technical Difficulties: %v", err)
	}
	if _, err := overrideService.ActivateUrgentNotice(t.Context(), fixture.actor, overrides.PriorityInput{
		EventID: fixture.eventID, Target: overrides.Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Doors close soon", Presentation: "Replace", DurationSeconds: 300,
		CommandID: "boundary-timed-urgent-notice",
	}); err != nil {
		t.Fatalf("activate timed Urgent Notice: %v", err)
	}
	expiry = replaced.Add(5 * time.Minute)
	before, after = fixture.crossBoundary(t, replaced, expiry)
	if !strings.Contains(before.Main, `data-override-kind="UrgentNotice"`) {
		t.Error("frame before the expiry does not show the Urgent Notice")
	}
	if !strings.Contains(after.Main, `data-override-kind="TechnicalDifficulties"`) {
		t.Error("frame after the expiry does not show the lower Technical Difficulties")
	}
}
