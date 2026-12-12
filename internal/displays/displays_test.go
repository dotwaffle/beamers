package displays

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"errors"
	"image/png"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/dotwaffle/beamers/ent/runtime"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/eventthemes"
	"github.com/dotwaffle/beamers/internal/publictime"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/themes"
	"github.com/dotwaffle/beamers/internal/themevalue"
	"github.com/dotwaffle/beamers/internal/viewer"
)

func TestDisplaySessionUsesSharedPublicTimePresentation(t *testing.T) {
	forecastStart := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	forecastEnd := forecastStart.Add(time.Hour)
	communicatedStart := forecastStart.Add(4 * time.Minute)
	actualStart := forecastStart.Add(5 * time.Minute)
	found := store.DisplaySessionState{
		ID: 11, Title: "Live Session", AudienceVisibility: "Public",
		Lifecycle: "Live", ForecastStart: forecastStart, ForecastEnd: forecastEnd,
		PublicTime: publictime.Facts{
			Lifecycle: publictime.Live,
			Forecast:  publictime.Range{Start: forecastStart, End: forecastEnd},
			Actual:    publictime.OptionalRange{Start: &actualStart},
			Communicated: publictime.OptionalRange{
				Start: &communicatedStart,
			},
			RunDuration: time.Hour,
		},
	}

	session, selected, err := displaySession(
		store.DisplaySnapshotState{ViewKey: displayviews.EventOverview},
		found,
		forecastStart,
		time.UTC,
	)
	if err != nil {
		t.Fatalf("present Display Session: %v", err)
	}
	if !selected || session.PresentedStartLabel != publictime.LabelActualStart ||
		!session.PresentedStart.Equal(communicatedStart) ||
		session.PresentedEndLabel != publictime.LabelForecastEnd ||
		!session.orderAt.Equal(forecastStart) {
		t.Fatalf("Display Session = %+v, want normalized Actual Start and Forecast End", session)
	}
}

func TestDisplaySessionRejectsImpossiblePublicTimeState(t *testing.T) {
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	_, selected, err := displaySession(
		store.DisplaySnapshotState{ViewKey: displayviews.EventOverview},
		store.DisplaySessionState{
			ID: 12, AudienceVisibility: "Public", Lifecycle: "Live",
			ForecastStart: start, ForecastEnd: start.Add(time.Hour),
			PublicTime: publictime.Facts{
				Lifecycle:   publictime.Live,
				Forecast:    publictime.Range{Start: start, End: start.Add(time.Hour)},
				RunDuration: time.Hour,
			},
		},
		start,
		time.UTC,
	)
	if !errors.Is(err, publictime.ErrImpossibleState) || selected {
		t.Fatalf("impossible Display Session = selected %v, error %v", selected, err)
	}
}

func TestEnrollmentForBrowserPersistsAndReusesPendingMaterial(t *testing.T) {
	dataDir := t.TempDir()
	if err := store.Initialize(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close storage: %v", closeErr)
		}
	})
	now := time.Date(2026, 7, 23, 1, 0, 0, 0, time.UTC)
	service, err := New(storage, Config{
		Now: func() time.Time { return now }, Random: bytes.NewReader(make([]byte, enrollmentCodeBytes+displayTokenBytes)),
		EnrollmentTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}

	issued, err := service.EnrollmentForBrowser(t.Context(), "", "")
	if err != nil {
		t.Fatalf("issue Display Enrollment: %v", err)
	}
	if issued.Code != "AAAA-AAAA" || issued.Credential == "" || issued.ExpiresAt != now.Add(10*time.Minute) {
		t.Fatalf("issued Display Enrollment = %+v", issued)
	}
	reused, err := service.EnrollmentForBrowser(t.Context(), issued.Code, issued.Credential)
	if err != nil {
		t.Fatalf("reuse Display Enrollment: %v", err)
	}
	if reused.Code != issued.Code || reused.Credential != issued.Credential || reused.ExpiresAt != issued.ExpiresAt {
		t.Errorf("reused Display Enrollment = %+v; want %+v", reused, issued)
	}
}

func TestDisplayEnrollmentExpiresAndClaimIsSingleUse(t *testing.T) {
	dataDir := t.TempDir()
	if err := store.Initialize(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close storage: %v", closeErr)
		}
	})
	now := time.Date(2026, 7, 23, 1, 0, 0, 0, time.UTC)
	bootstrapHash := strings.Repeat("b", 64)
	if issueErr := storage.IssueBootstrap(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), bootstrapHash, now, now.Add(time.Hour)); issueErr != nil {
		t.Fatalf("issue bootstrap: %v", issueErr)
	}
	created, err := storage.BootstrapAdministrator(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), store.BootstrapAdministratorParams{
		BootstrapHash: bootstrapHash, Name: "Administrator", NormalizedName: "administrator",
		PasswordHash: "test-password-hash", SessionHash: strings.Repeat("s", 64),
		Now: now, SessionExpiry: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	administrator := auth.Account{ID: created.ID, Name: created.Name, Administrator: true}
	random := append(bytes.Repeat([]byte{1}, enrollmentCodeBytes+displayTokenBytes),
		bytes.Repeat([]byte{2}, enrollmentCodeBytes+displayTokenBytes)...)
	clock := now
	clockStep := time.Duration(0)
	notifications := 0
	service, err := New(storage, Config{
		Now: func() time.Time {
			current := clock
			clock = clock.Add(clockStep)
			return current
		},
		Random: bytes.NewReader(random), EnrollmentTTL: 10 * time.Minute,
		NotifyDisplays: func() { notifications++ },
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}

	expiring, err := service.EnrollmentForBrowser(t.Context(), "", "")
	if err != nil {
		t.Fatalf("issue expiring Enrollment: %v", err)
	}
	if _, currentErr := service.Current(t.Context(), expiring.Credential); !errors.Is(currentErr, ErrDisplayAuthentication) {
		t.Errorf("pending Display credential error = %v", currentErr)
	}
	nonAdministrator := administrator
	nonAdministrator.Administrator = false
	if _, claimErr := service.ClaimEnrollment(t.Context(), nonAdministrator, ClaimInput{
		Code: expiring.Code, Name: "Unauthorized", CommandID: "reject-unauthorized-display",
	}); !errors.Is(claimErr, ErrAdministratorRequired) {
		t.Errorf("unauthorized Display claim error = %v", claimErr)
	}
	clock = now.Add(11 * time.Minute)
	if _, claimErr := service.ClaimEnrollment(t.Context(), administrator, ClaimInput{
		Code: expiring.Code, Name: "Expired", CommandID: "reject-expired-display",
	}); !errors.Is(claimErr, ErrEnrollmentUnavailable) {
		t.Errorf("expired Display claim error = %v", claimErr)
	}
	if notifications != 0 {
		t.Fatalf("rejected Display claim notifications = %d, want 0", notifications)
	}

	issued, err := service.EnrollmentForBrowser(t.Context(), "", "")
	if err != nil {
		t.Fatalf("issue claimable Enrollment: %v", err)
	}
	input := ClaimInput{Code: issued.Code, Name: "Stage Right", CommandID: "claim-stage-right"}
	claimed, err := service.ClaimEnrollment(t.Context(), administrator, input)
	if err != nil {
		t.Fatalf("claim Display: %v", err)
	}
	replayed, err := service.ClaimEnrollment(t.Context(), nonAdministrator, input)
	if err != nil || replayed != claimed {
		t.Errorf("exact Display claim retry = %+v, %v; want %+v", replayed, err, claimed)
	}
	if notifications != 2 {
		t.Fatalf("successful Display claim notifications = %d, want 2", notifications)
	}
	if _, claimErr := service.ClaimEnrollment(t.Context(), administrator, ClaimInput{
		Code: issued.Code, Name: "Reused", CommandID: "reuse-stage-right-code",
	}); !errors.Is(claimErr, ErrEnrollmentUnavailable) {
		t.Errorf("reused Display code error = %v", claimErr)
	}
	if notifications != 2 {
		t.Fatalf("rejected Display reuse notifications = %d, want 2", notifications)
	}
	clockStep = 100 * time.Millisecond
	currentStarted := clock
	current, err := service.Current(t.Context(), issued.Credential)
	if err != nil || current.Display != claimed || !current.Standby {
		t.Errorf("claimed Display current state = %+v, %v", current, err)
	}
	if err = service.Authenticate(t.Context(), issued.Credential); err != nil {
		t.Errorf("authenticate claimed Display: %v", err)
	}
	if want := currentStarted.Add(clockStep / 2); !current.ServerTime.Equal(want) {
		t.Errorf("Display server time = %s, want request midpoint %s", current.ServerTime, want)
	}
}

func TestDisplayReenrollmentPreservesExistingIdentity(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	dataDir := t.TempDir()
	if err := store.Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	bootstrapHash := strings.Repeat("b", 64)
	if err = storage.IssueBootstrap(ctx, bootstrapHash, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	account, err := storage.BootstrapAdministrator(ctx, store.BootstrapAdministratorParams{
		BootstrapHash: bootstrapHash, Name: "Administrator", NormalizedName: "administrator",
		PasswordHash: "test-password-hash", SessionHash: strings.Repeat("s", 64),
		Now: now, SessionExpiry: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	administrator := auth.Account{ID: account.ID, Name: account.Name, Administrator: true}
	service, err := New(storage, Config{
		Now: func() time.Time { return now },
		Random: bytes.NewReader(bytes.Repeat(
			[]byte{1},
			enrollmentCodeBytes+displayTokenBytes,
		)),
		EnrollmentTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}
	first, err := service.EnrollmentForBrowser(ctx, "", "")
	if err != nil {
		t.Fatalf("issue first Enrollment: %v", err)
	}
	original, err := service.ClaimEnrollment(ctx, administrator, ClaimInput{
		Code: first.Code, Name: "Stage", CommandID: "claim-stage",
	})
	if err != nil {
		t.Fatalf("claim original Display: %v", err)
	}
	if err = storage.Close(); err != nil {
		t.Fatalf("close storage: %v", err)
	}
	database, err := sql.Open("sqlite", filepath.Join(dataDir, "beamers.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if _, err = database.ExecContext(ctx, "DELETE FROM display_credentials"); err != nil {
		_ = database.Close()
		t.Fatalf("strip Display credentials: %v", err)
	}
	if err = database.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}
	storage, err = store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("reopen storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close restored storage: %v", closeErr)
		}
	})
	service, err = New(storage, Config{
		Now: func() time.Time { return now.Add(time.Minute) },
		Random: bytes.NewReader(bytes.Repeat(
			[]byte{2},
			enrollmentCodeBytes+displayTokenBytes,
		)),
		EnrollmentTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create restored Display service: %v", err)
	}
	if err = service.Authenticate(ctx, first.Credential); !errors.Is(err, ErrDisplayAuthentication) {
		t.Fatalf("authenticate removed Display credential: %v", err)
	}
	recovery, err := service.EnrollmentForBrowser(ctx, "", "")
	if err != nil {
		t.Fatalf("issue recovery Enrollment: %v", err)
	}
	reenrolled, err := service.ClaimEnrollment(ctx, administrator, ClaimInput{
		Code: recovery.Code, DisplayID: original.ID, CommandID: "reenroll-stage",
	})
	if err != nil {
		t.Fatalf("re-Enroll Display: %v", err)
	}
	if reenrolled != original {
		t.Fatalf("re-Enrolled Display = %+v, want preserved %+v", reenrolled, original)
	}
	current, err := service.Current(ctx, recovery.Credential)
	if err != nil || current.Display != original {
		t.Fatalf("re-Enrolled current Display = %+v, %v", current.Display, err)
	}
}

func TestEnrollmentQRCodeDataURLContainsPNG(t *testing.T) {
	dataURL, err := EnrollmentQRCodeDataURL("https://beamers.example/admin/displays/enroll?code=ABCD-EFGH")
	if err != nil {
		t.Fatalf("render Enrollment QR code: %v", err)
	}
	encoded, found := strings.CutPrefix(dataURL, "data:image/png;base64,")
	if !found {
		t.Fatalf("Enrollment QR data URL = %q", dataURL)
	}
	contents, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode Enrollment QR data URL: %v", err)
	}
	image, err := png.Decode(bytes.NewReader(contents))
	if err != nil {
		t.Fatalf("decode Enrollment QR PNG: %v", err)
	}
	if image.Bounds().Dx() < 200 || image.Bounds().Dx() != image.Bounds().Dy() {
		t.Errorf("Enrollment QR dimensions = %v", image.Bounds())
	}
}

// TestCrewOnlySessionsReachCrewOverviewInFull separates the audience-facing Views
// from the crew one. ADR 0022's worked example is a Published, Crew Only
// soundcheck going Live without appearing on public Views, and the crew still has
// to be able to see it. Every other View reports only that the span is taken.
func TestCrewOnlySessionsReachCrewOverviewInFull(t *testing.T) {
	forecastStart := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	forecastEnd := forecastStart.Add(time.Hour)
	actualStart := forecastStart.Add(2 * time.Minute)
	found := store.DisplaySessionState{
		ID: 21, Title: "Private Soundcheck", AudienceVisibility: "CrewOnly",
		Lifecycle: "Live", ForecastStart: forecastStart, ForecastEnd: forecastEnd,
		LocationIDs: []int{7},
		PublicTime: publictime.Facts{
			Lifecycle:   publictime.Live,
			Forecast:    publictime.Range{Start: forecastStart, End: forecastEnd},
			Actual:      publictime.OptionalRange{Start: &actualStart},
			RunDuration: time.Hour,
		},
	}

	crew, selected, err := displaySession(
		store.DisplaySnapshotState{
			ViewKey:    displayviews.CrewOverview,
			LocationID: 7,
		},
		found,
		forecastStart,
		time.UTC,
	)
	if err != nil {
		t.Fatalf("present Crew Overview Session: %v", err)
	}
	if !selected || crew.Unavailable || crew.Title != "Private Soundcheck" {
		t.Errorf("Crew Overview Session = %+v, want the Crew Only Session in full", crew)
	}

	// Timeline is audience-facing, so the same Session becomes an opaque span.
	timeline, selected, err := displaySession(
		store.DisplaySnapshotState{ViewKey: displayviews.Timeline},
		found,
		forecastStart,
		time.UTC,
	)
	if err != nil {
		t.Fatalf("present Timeline Session: %v", err)
	}
	if !selected || !timeline.Unavailable {
		t.Errorf("Timeline Session = %+v, want an unavailable span", timeline)
	}
	if timeline.Title != "" {
		t.Errorf("Timeline leaked the Crew Only title %q", timeline.Title)
	}
	// The span still needs its edges, or a suppressed block has no width.
	if !timeline.ForecastStart.Equal(forecastStart) || !timeline.ForecastEnd.Equal(forecastEnd) {
		t.Errorf("Timeline span = %+v, want the Session's edges", timeline)
	}
	// The Session's real ID stays redacted like its title: SessionRotationKey,
	// not ID, is what a rotation-widget View uses to keep a suppressed span
	// distinct from every other Session's without exposing it.
	if timeline.ID != 0 {
		t.Errorf("suppressed Timeline Session ID = %d, want 0 (redacted)", timeline.ID)
	}
}

// TestSuppressedSessionsKeepDistinctRotationKeys guards the rotation-carry-
// over mechanism against every suppressed Session in a rotation collapsing
// to the same key (their real, and redacted, ID is always the zero value),
// which would always reopen the first suppressed page after a snapshot
// re-render regardless of which one a viewer had rotated to. Location
// Signage is a rotation-widget View that, unlike Event Overview, does not
// exclude a Crew Only Session outright, so it reaches the suppression
// branch this guards.
func TestSuppressedSessionsKeepDistinctRotationKeys(t *testing.T) {
	forecastStart := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	forecastEnd := forecastStart.Add(time.Hour)
	first := store.DisplaySessionState{
		ID: 21, AudienceVisibility: "CrewOnly", Lifecycle: "Scheduled",
		ForecastStart: forecastStart, ForecastEnd: forecastEnd, LocationIDs: []int{7},
	}
	second := store.DisplaySessionState{
		ID: 22, AudienceVisibility: "CrewOnly", Lifecycle: "Scheduled",
		ForecastStart: forecastEnd, ForecastEnd: forecastEnd.Add(time.Hour), LocationIDs: []int{7},
	}
	snapshot := store.DisplaySnapshotState{ViewKey: displayviews.LocationSignage, LocationID: 7}

	firstSession, selected, err := displaySession(snapshot, first, forecastStart, time.UTC)
	if err != nil || !selected || !firstSession.Unavailable {
		t.Fatalf(
			"present first suppressed Session: selected=%v, unavailable=%v, err=%v",
			selected, firstSession.Unavailable, err,
		)
	}
	secondSession, selected, err := displaySession(snapshot, second, forecastStart, time.UTC)
	if err != nil || !selected || !secondSession.Unavailable {
		t.Fatalf(
			"present second suppressed Session: selected=%v, unavailable=%v, err=%v",
			selected, secondSession.Unavailable, err,
		)
	}
	if firstSession.ID != 0 || secondSession.ID != 0 {
		t.Fatalf(
			"suppressed Session IDs = %d, %d, want both redacted to 0",
			firstSession.ID, secondSession.ID,
		)
	}
	firstKey := SessionRotationKey(firstSession)
	secondKey := SessionRotationKey(secondSession)
	if firstKey == secondKey {
		t.Errorf("suppressed Sessions share rotation key %q, want distinct keys", firstKey)
	}
	if firstKey == "0" || secondKey == "0" {
		t.Errorf(
			"suppressed rotation key = %q / %q, want distinct from a redacted ID's key",
			firstKey, secondKey,
		)
	}
}

func TestTimelineRetainsEndedSessionsForTheWholeEventDay(t *testing.T) {
	forecastStart := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	forecastEnd := forecastStart.Add(time.Hour)
	actualStart := forecastStart.Add(2 * time.Minute)
	actualEnd := forecastEnd.Add(3 * time.Minute)
	found := store.DisplaySessionState{
		ID: 22, Title: "Opening Keynote", AudienceVisibility: "Public",
		Lifecycle: "Ended", ForecastStart: forecastStart, ForecastEnd: forecastEnd,
		PublicTime: publictime.Facts{
			Lifecycle: publictime.Ended,
			Forecast:  publictime.Range{Start: forecastStart, End: forecastEnd},
			Actual: publictime.OptionalRange{
				Start: &actualStart,
				End:   &actualEnd,
			},
			RunDuration: time.Hour,
		},
	}
	now := forecastEnd.Add(4 * time.Hour)

	timeline, selected, err := displaySession(
		store.DisplaySnapshotState{ViewKey: displayviews.Timeline},
		found,
		now,
		time.UTC,
	)
	if err != nil {
		t.Fatalf("present ended Timeline Session: %v", err)
	}
	if !selected || timeline.Title != found.Title || timeline.Lifecycle != "Ended" {
		t.Fatalf("ended Timeline Session = %+v, selected %v", timeline, selected)
	}

	_, selected, err = displaySession(
		store.DisplaySnapshotState{ViewKey: displayviews.EventOverview},
		found,
		now,
		time.UTC,
	)
	if err != nil || selected {
		t.Fatalf("ended Event Overview Session selected = %v, error %v", selected, err)
	}
}

func TestCrewOverviewSessionsFollowTheAssignedLocation(t *testing.T) {
	forecastStart := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	forecastEnd := forecastStart.Add(time.Hour)
	found := store.DisplaySessionState{
		ID: 23, Title: "Soundcheck", AudienceVisibility: "CrewOnly",
		Lifecycle: "Scheduled", ForecastStart: forecastStart, ForecastEnd: forecastEnd,
		LocationIDs: []int{8},
		PublicTime: publictime.Facts{
			Lifecycle: publictime.Scheduled,
			Forecast:  publictime.Range{Start: forecastStart, End: forecastEnd},
		},
	}

	_, selected, err := displaySession(
		store.DisplaySnapshotState{
			ViewKey:    displayviews.CrewOverview,
			LocationID: 7,
		},
		found,
		forecastStart,
		time.UTC,
	)
	if err != nil || selected {
		t.Fatalf("off-Location Crew Session selected = %v, error %v", selected, err)
	}

	session, selected, err := displaySession(
		store.DisplaySnapshotState{
			ViewKey:    displayviews.CrewOverview,
			LocationID: 8,
		},
		found,
		forecastStart,
		time.UTC,
	)
	if err != nil || !selected || session.Title != found.Title {
		t.Fatalf("assigned Crew Session = %+v, selected %v, error %v", session, selected, err)
	}
}

// TestStageTimerProjectionFollowsTheLayout pins the Stage Timer projection to the
// Layout rather than to one View key. Crew Overview carries a Stage Timer Region
// beside its other Regions, and naming the Stage Timer View directly left that
// Region reporting that no Session was live however the Event was running.
func TestStageTimerProjectionFollowsTheLayout(t *testing.T) {
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	state := func(viewKey string) store.DisplaySnapshotState {
		return store.DisplaySnapshotState{
			ViewKey:    viewKey,
			LocationID: 7,
			Sessions: []store.DisplaySessionState{{
				ID: 31, Title: "Tracked Music", Lifecycle: "Live",
				AudienceVisibility: "Public", LocationIDs: []int{7},
				ForecastStart: start, ForecastEnd: start.Add(time.Hour),
				ActualStart:     start,
				RunPlannedStart: start,
				RunPlannedEnd:   start.Add(time.Hour),
				TimingPolicy:    string(rundown.TimingFixedEnd),
			}},
		}
	}

	for _, viewKey := range []string{displayviews.StageTimer, displayviews.CrewOverview} {
		timer, ok, err := projectStageTimer(state(viewKey), displayviews.DefaultConfiguration())
		if err != nil {
			t.Fatalf("project Stage Timer for %q: %v", viewKey, err)
		}
		if !ok || timer.SessionID != 31 {
			t.Errorf("View %q Stage Timer = %+v (present %t), want the live Session", viewKey, timer, ok)
		}
	}

	// A View without a Stage Timer Region still gets nothing to render.
	if _, ok, err := projectStageTimer(
		state(displayviews.EventOverview),
		displayviews.DefaultConfiguration(),
	); err != nil || ok {
		t.Errorf("Event Overview Stage Timer present = %t, error = %v; want absent", ok, err)
	}
}

// TestActiveEventThemeNamesTheRevisionPair pins the effective Theme identity of
// a Display frame. An Installation Theme activation changes the resolved
// Event Theme as well, so the pair holds both Revision IDs.
func TestActiveEventThemeNamesTheRevisionPair(t *testing.T) {
	storage, producer, eventID := openDisplayThemeTest(t)
	now := time.Date(2026, 7, 28, 2, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	installationThemes, err := themes.New(storage, clock, nil)
	if err != nil {
		t.Fatalf("create Installation Theme service: %v", err)
	}
	eventThemes, err := eventthemes.New(storage, installationThemes, clock, nil)
	if err != nil {
		t.Fatalf("create Event Theme service: %v", err)
	}
	service, err := New(storage, Config{
		Now: clock, Random: bytes.NewReader(nil), EnrollmentTTL: time.Minute,
		EventThemes: eventThemes,
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}

	inherited, err := service.activeEventTheme(t.Context(), eventID, "")
	if err != nil || inherited.revisions != (ThemeRevisions{}) {
		t.Fatalf("inherited Theme pair = %+v, %v; want zero", inherited.revisions, err)
	}

	eventRevision, err := eventThemes.CreateDraft(t.Context(), producer, eventID, eventthemes.CreateDraftInput{
		Config:    themevalue.EventConfig{Overrides: themevalue.Config{AccentColor: "#ffdf6e"}},
		CommandID: "create-display-event-theme",
	})
	if err != nil {
		t.Fatalf("create Event Theme: %v", err)
	}
	if _, err = eventThemes.Activate(t.Context(), producer, eventID, eventthemes.ActivateInput{
		RevisionID: eventRevision.ID, CommandID: "activate-display-event-theme",
	}); err != nil {
		t.Fatalf("activate Event Theme: %v", err)
	}
	service.InvalidateThemeCache()
	active, err := service.activeEventTheme(t.Context(), eventID, "")
	if err != nil || active.revisions != (ThemeRevisions{Event: eventRevision.ID}) {
		t.Fatalf("Event Theme pair = %+v, %v; want Event Revision %d", active.revisions, err, eventRevision.ID)
	}

	installation := themevalue.DefaultConfig()
	installation.BackgroundColor = "#112233"
	installationRevision, err := installationThemes.CreateDraft(
		t.Context(),
		producer,
		themes.CreateDraftInput{Config: installation, CommandID: "create-display-installation-theme"},
	)
	if err != nil {
		t.Fatalf("create Installation Theme: %v", err)
	}
	if _, err = installationThemes.Activate(t.Context(), producer, themes.ActivateInput{
		RevisionID: installationRevision.ID, CommandID: "activate-display-installation-theme",
	}); err != nil {
		t.Fatalf("activate Installation Theme: %v", err)
	}
	service.InvalidateThemeCache()
	active, err = service.activeEventTheme(t.Context(), eventID, "")
	want := ThemeRevisions{Installation: installationRevision.ID, Event: eventRevision.ID}
	if err != nil || active.revisions != want {
		t.Fatalf("Theme pair after Installation activation = %+v, %v; want %+v", active.revisions, err, want)
	}
	if active.config.BackgroundColor != "#112233" {
		t.Fatalf("resolved background = %q, want the Installation Theme value", active.config.BackgroundColor)
	}
}

func openDisplayThemeTest(t *testing.T) (*store.SQLite, auth.Account, int) {
	t.Helper()

	dataDir := t.TempDir()
	maintenance := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(maintenance, dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(maintenance, dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close storage: %v", closeErr)
		}
	})
	now := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	bootstrapHash := strings.Repeat("b", 64)
	if err = storage.IssueBootstrap(maintenance, bootstrapHash, now, now.Add(time.Hour)); err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	created, err := storage.BootstrapAdministrator(maintenance, store.BootstrapAdministratorParams{
		BootstrapHash: bootstrapHash, Name: "Producer", NormalizedName: "producer",
		PasswordHash: "test-password-hash", SessionHash: strings.Repeat("s", 64),
		Now: now, SessionExpiry: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("bootstrap Producer: %v", err)
	}
	producer := auth.Account{ID: created.ID, Name: created.Name, Administrator: true}
	eventService, err := events.New(storage, func() time.Time { return now }, nil, nil)
	if err != nil {
		t.Fatalf("create Event service: %v", err)
	}
	event, err := eventService.Create(t.Context(), producer, events.CreateInput{
		Name: "Theme Event", PlannedStartDate: "2026-07-28", PlannedEndDate: "2026-07-29",
		Timezone: "UTC", EventLocale: "en-GB", EventDayBoundary: "06:00",
		CommandID: "create-display-theme-event",
	})
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	producer.EventRoles = map[int]viewer.Role{event.ID: viewer.Producer}
	return storage, producer, event.ID
}

func scheduledDisplaySession(id int, title string, start, end time.Time, locationID int) store.DisplaySessionState {
	return store.DisplaySessionState{
		ID: id, Title: title, AudienceVisibility: "Public", Lifecycle: "Scheduled",
		ForecastStart: start, ForecastEnd: end, LocationIDs: []int{locationID},
		PublicTime: publictime.Facts{
			Lifecycle: publictime.Scheduled,
			Forecast:  publictime.Range{Start: start, End: end},
		},
	}
}

// TestProjectSelectsAtTheProjectionInstant pins every time-dependent
// selection to one projection instant. Two projections of one captured state
// differ only by that instant, and the server time used for clock
// synchronization does not select content.
func TestProjectSelectsAtTheProjectionInstant(t *testing.T) {
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	captured := capturedState{found: store.DisplaySnapshotState{
		Display:       store.Display{ID: 3, Name: "Hall"},
		ActiveEventID: 1, EventName: "Event", EventTimezone: "UTC", EventDayBoundary: "06:00",
		LocationID: 7, LocationName: "Main Hall", ViewKey: displayviews.LocationSignage,
		Sessions: []store.DisplaySessionState{scheduledDisplaySession(41, "Opening", start, end, 7)},
	}}

	before, err := project(captured, end.Add(-time.Minute))
	if err != nil {
		t.Fatalf("project before Forecast End: %v", err)
	}
	if len(before.Sessions) != 1 || !before.At.Equal(end.Add(-time.Minute)) {
		t.Fatalf("Sessions before Forecast End = %d at %v, want 1", len(before.Sessions), before.At)
	}
	after, err := project(captured, end)
	if err != nil {
		t.Fatalf("project at Forecast End: %v", err)
	}
	if len(after.Sessions) != 0 {
		t.Fatalf("Sessions at Forecast End = %d, want 0", len(after.Sessions))
	}

	// The server time can lie after the projection instant, because it is the
	// midpoint of the request. Now / Next still follows the projection instant.
	before.ServerTime = end.Add(time.Hour)
	var rendered strings.Builder
	if renderErr := DisplayPage(before).Render(t.Context(), &rendered); renderErr != nil {
		t.Fatalf("render Display: %v", renderErr)
	}
	if !strings.Contains(rendered.String(), `data-slot="now"`) {
		t.Errorf("Now / Next followed the server time, not the projection instant: %s", rendered.String())
	}

	timeline := captured
	timeline.found.ViewKey = displayviews.Timeline
	inside, err := project(timeline, start)
	if err != nil {
		t.Fatalf("project Timeline inside its Event day: %v", err)
	}
	if len(inside.Sessions) != 1 || inside.Sessions[0].Timeline.NowOffset == nil {
		t.Fatalf("Timeline inside its Event day = %+v, want a now-line", inside.Sessions)
	}
	outside, err := project(timeline, start.AddDate(0, 0, 2))
	if err != nil {
		t.Fatalf("project Timeline after its Event day: %v", err)
	}
	if len(outside.Sessions) != 1 || outside.Sessions[0].Timeline.NowOffset != nil {
		t.Fatalf("Timeline after its Event day = %+v, want no now-line", outside.Sessions)
	}
}

// fakeEmergencyProjector serves a fixed cached state whatever the load
// returned, as the Override service does during degraded storage.
type fakeEmergencyProjector struct {
	cached store.DisplaySnapshotState
	err    error
}

func (projector fakeEmergencyProjector) ProjectDisplaySnapshot(
	string,
	store.DisplaySnapshotState,
	error,
	time.Time,
) (store.DisplaySnapshotState, error) {
	return projector.cached, projector.err
}

// TestDegradedFrameRendersWithoutTheme pins a Theme cache miss during a
// storage failure. The load fails, so the state comes from the degraded
// cache, and no frame is refused for its Theme. Without a last good Theme
// the Display gets the built-in Theme.
func TestDegradedFrameRendersWithoutTheme(t *testing.T) {
	storage, _, eventID := openDisplayThemeTest(t)
	now := time.Date(2026, 7, 28, 2, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	installationThemes, err := themes.New(storage, clock, nil)
	if err != nil {
		t.Fatalf("create Installation Theme service: %v", err)
	}
	eventThemes, err := eventthemes.New(storage, installationThemes, clock, nil)
	if err != nil {
		t.Fatalf("create Event Theme service: %v", err)
	}
	cached := store.DisplaySnapshotState{
		Display: store.Display{ID: 4, Name: "Hall"}, ActiveEventID: eventID,
		LocationID: 2, LocationName: "Hall", ViewKey: displayviews.EventOverview,
	}
	withAlert := cached
	withAlert.EmergencyAlert = &store.DisplayOverride{
		ID: 9, Revision: 1, Kind: store.DisplayOverrideEmergencyAlert,
		Text: "Evacuate", UntilCleared: true,
	}
	newService := func(projector fakeEmergencyProjector) *Service {
		t.Helper()
		service, serviceErr := New(storage, Config{
			Now: clock, Random: bytes.NewReader(nil), EnrollmentTTL: time.Minute,
			EventThemes: eventThemes, Emergency: projector,
		})
		if serviceErr != nil {
			t.Fatalf("create Display service: %v", serviceErr)
		}
		return service
	}
	alertService := newService(fakeEmergencyProjector{cached: withAlert})
	plainService := newService(fakeEmergencyProjector{cached: cached})
	if closeErr := storage.Close(); closeErr != nil {
		t.Fatalf("fail Display storage: %v", closeErr)
	}
	credential := base64.RawURLEncoding.EncodeToString(make([]byte, displayTokenBytes))

	snapshot, err := alertService.Current(t.Context(), credential)
	if err != nil || snapshot.EmergencyAlert == nil || snapshot.Theme != (ThemeRevisions{}) {
		t.Fatalf("degraded Emergency Alert = %+v, %v; want it without a Theme", snapshot.EmergencyAlert, err)
	}
	snapshot, err = plainService.Current(t.Context(), credential)
	if err != nil || snapshot.Theme != (ThemeRevisions{}) {
		t.Fatalf("degraded frame without a Theme = %+v, %v; want the built-in Theme", snapshot.Theme, err)
	}
}

// TestLastGoodThemeIsForOneDisplayEventAndVariant guards the fallback Theme
// of a degraded frame. It applies only to the Display, the Event and the
// variant that it was resolved for.
func TestLastGoodThemeIsForOneDisplayEventAndVariant(t *testing.T) {
	t.Parallel()
	service := &Service{}
	key := eventThemeCacheKey{eventID: 1, variant: "timeline"}
	service.rememberTheme("display", key, resolvedTheme{revisions: ThemeRevisions{Installation: 2, Event: 3}})
	if got := service.lastGoodTheme("display", key); got == nil || got.revisions != (ThemeRevisions{Installation: 2, Event: 3}) {
		t.Fatalf("last good Theme = %+v, want the remembered one", got)
	}
	for _, other := range []eventThemeCacheKey{{eventID: 2, variant: "timeline"}, {eventID: 1, variant: "standby"}} {
		if got := service.lastGoodTheme("display", other); got != nil {
			t.Errorf("last good Theme for %+v = %+v, want none", other, got.revisions)
		}
	}
	if got := service.lastGoodTheme("other-display", key); got != nil {
		t.Errorf("last good Theme of another Display = %+v, want none", got.revisions)
	}
}
