package displays

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/publictime"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

var updateFrameFixtures = flag.Bool("update", false, "rewrite the golden Display frame fixtures")

// bindingContractDigests pins each binding contract file. A contract file
// for a version is never rewritten: a change to a bind attribute needs a new
// MarkupContractVersion, a new file, and a new entry here.
var bindingContractDigests = map[string]string{
	"beamers.display.markup.v1": "720c24bea91ffa17ee3d9b259e3854cb47bca09f6be2aaa26bba29c9e502a4ac",
}

// frameFixtureAt is the projection instant of every golden frame fixture.
var frameFixtureAt = time.Date(2026, 8, 21, 9, 30, 0, 0, time.UTC)

type frameFixtureState struct {
	name     string
	captured capturedState
}

// liveDisplaySession is a Live Session in Location 7, the Location of the
// fixture Displays.
func liveDisplaySession(id int, title string, start, end time.Time) store.DisplaySessionState {
	session := scheduledDisplaySession(id, title, start, end, 7)
	session.Lifecycle = "Live"
	session.LiveStateRevision = 4
	session.ActualStart = start
	session.TimingPolicy = "FixedEnd"
	session.RunPlannedStart = start
	session.RunPlannedEnd = end.Add(-15 * time.Minute)
	session.PublicTime = publictime.Facts{
		Lifecycle:   publictime.Live,
		Forecast:    publictime.Range{Start: start, End: end},
		Actual:      publictime.OptionalRange{Start: &start},
		RunDuration: end.Sub(start) - 15*time.Minute,
	}
	return session
}

// frameFixtureStates are the captured states of the golden frame fixtures.
// Together they carry every row of the binding contract.
func frameFixtureStates() []frameFixtureState {
	at := frameFixtureAt
	live := liveDisplaySession(41, "Opening Keynote", at.Add(-30*time.Minute), at.Add(45*time.Minute))
	live.TimerTitle = "Keynote"
	live.TargetAdjustmentSeconds = 300
	live.TargetAdjustedAt = at.Add(-2 * time.Second)
	workshop := scheduledDisplaySession(42, "Workshop", at.Add(time.Hour), at.Add(2*time.Hour), 7)
	soundcheck := scheduledDisplaySession(43, "Soundcheck", at.Add(150*time.Minute), at.Add(3*time.Hour), 7)
	soundcheck.AudienceVisibility = "CrewOnly"
	side := scheduledDisplaySession(44, "Side Talk", at.Add(-30*time.Minute), at.Add(15*time.Minute), 8)
	sessions := []store.DisplaySessionState{live, workshop, soundcheck, side}

	base := store.DisplaySnapshotState{
		Display:       store.Display{ID: 3, Name: "Main Hall Left"},
		ActiveEventID: 1, EventName: "Beamers Conference", EventTimezone: "Europe/Berlin",
		EventDayBoundary: "06:00", ActivationGeneration: 2, PublishedRevision: 5,
		LocationID: 7, LocationName: "Main Hall", ViewKey: displayviews.LocationSignage,
		Sessions: sessions,
	}
	view := func(viewKey string) store.DisplaySnapshotState {
		state := base
		state.ViewKey = viewKey
		state.Sessions = slices.Clone(sessions)
		return state
	}
	elapsed := view(displayviews.StageTimer)
	elapsed.Sessions[0].TimingPolicy = "ManualEnd"
	// Lanes in one Location share it, so during an overrun a second Session
	// there is Live as well. It started later, so its timer comes second.
	overrun := liveDisplaySession(45, "Lightning Talks", at.Add(-10*time.Minute), at.Add(20*time.Minute))
	overrun.TimerTitle = "Lightning Talks"
	overrun.LaneNames = []string{"Side Stage"}
	// Its adjustment is later than the one of the first Session, so the two
	// adjustment notices expire at different instants.
	overrun.TargetAdjustmentSeconds = 60
	overrun.TargetAdjustedAt = at
	twoLive := view(displayviews.StageTimer)
	twoLive.Sessions = append(twoLive.Sessions, overrun)
	twoLive.Sessions[0].LaneNames = []string{"Main Stage"}
	crewTwoLive := twoLive
	crewTwoLive.ViewKey = displayviews.CrewOverview
	program := view(displayviews.CompetitionOutput)
	program.ProgramChannelID = 2
	program.ProgramOutputRevision = 9
	program.ProgramOutput = store.ProgramItem{Kind: "Entry", EntryID: 12, Title: "Demo One"}
	standby := view(displayviews.LocationSignage)
	standby.Standby = true
	standby.LocationID, standby.LocationName, standby.ViewKey = 0, "", ""
	standby.Sessions = nil
	alert := view(displayviews.LocationSignage)
	alert.EmergencyAlert = &store.DisplayOverride{
		ID: 21, Revision: 1, Kind: store.DisplayOverrideEmergencyAlert,
		Text: "Leave the building", ExpiresAt: at.Add(10 * time.Minute),
	}
	replace := view(displayviews.LocationSignage)
	replace.UrgentNotice = &store.DisplayOverride{
		ID: 22, Revision: 2, Kind: store.DisplayOverrideUrgentNotice,
		Presentation: "Replace", Text: "Doors close soon", UntilCleared: true,
	}
	difficulties := view(displayviews.Timeline)
	difficulties.TechnicalDifficulties = &store.DisplayOverride{
		ID: 23, Revision: 1, Kind: store.DisplayOverrideTechnicalDifficulties,
		Text: "Please stand by", ExpiresAt: at.Add(5 * time.Minute),
	}
	overlays := view(displayviews.LocationSignage)
	overlays.StageMessage = &store.DisplayOverride{
		ID: 24, Revision: 1, Kind: store.DisplayOverrideStageMessage,
		Emphasis: "urgent", Text: "Wrap up", ExpiresAt: at.Add(20 * time.Minute),
	}
	overlays.UrgentNotice = &store.DisplayOverride{
		ID: 25, Revision: 1, Kind: store.DisplayOverrideUrgentNotice,
		Presentation: "Overlay", Text: "Lunch moved", UntilCleared: true,
	}
	return []frameFixtureState{
		{name: "location-signage", captured: capturedState{found: view(displayviews.LocationSignage)}},
		{name: "event-overview", captured: capturedState{found: view(displayviews.EventOverview)}},
		{name: "timeline", captured: capturedState{found: view(displayviews.Timeline)}},
		{name: "stage-timer", captured: capturedState{found: view(displayviews.StageTimer)}},
		{name: "stage-timer-elapsed", captured: capturedState{found: elapsed}},
		{name: "crew-overview", captured: capturedState{found: view(displayviews.CrewOverview)}},
		{name: "competition-output", captured: capturedState{found: program}},
		{name: "standby", captured: capturedState{found: standby}},
		{name: "emergency-alert", captured: capturedState{found: alert}},
		{name: "urgent-notice-replace", captured: capturedState{found: replace}},
		{name: "technical-difficulties", captured: capturedState{found: difficulties}},
		{name: "overlays", captured: capturedState{found: overlays}},
		{name: "stage-timer-two-live", captured: capturedState{found: twoLive}},
		{name: "crew-overview-two-live", captured: capturedState{found: crewTwoLive}},
	}
}

func renderFixtureFrame(t *testing.T, captured capturedState, at time.Time) Frame {
	t.Helper()
	snapshot, err := project(captured, at)
	if err != nil {
		t.Fatalf("project frame at %s: %v", at.Format(time.RFC3339), err)
	}
	frame, err := renderFrame(t.Context(), snapshot)
	if err != nil {
		t.Fatalf("render frame at %s: %v", at.Format(time.RFC3339), err)
	}
	return frame
}

type frameFixture struct {
	Name          string    `json:"name"`
	At            time.Time `json:"at"`
	NextRefreshAt time.Time `json:"next_refresh_at"`
	Digest        string    `json:"digest"`
	Main          string    `json:"main"`
	Overlays      string    `json:"overlays"`
}

// TestFrameFixturesMatchTheRenderer pins the unbound markup of fixed states.
// Run with -update to rewrite the fixtures after a reviewed markup change.
// The binding contract is separate, so -update cannot change it.
func TestFrameFixturesMatchTheRenderer(t *testing.T) {
	for _, state := range frameFixtureStates() {
		frame := renderFixtureFrame(t, state.captured, frameFixtureAt)
		got := frameFixture{
			Name: state.name, At: frameFixtureAt, NextRefreshAt: frame.NextRefreshAt,
			Digest: frame.Digest, Main: frame.Main, Overlays: frame.Overlays,
		}
		path := filepath.Join("testdata", "frames", state.name+".json")
		if *updateFrameFixtures {
			encoded, err := json.MarshalIndent(got, "", "  ")
			if err != nil {
				t.Fatalf("encode fixture %s: %v", state.name, err)
			}
			if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
				t.Fatalf("write fixture %s: %v", state.name, err)
			}
			continue
		}
		encoded, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read fixture %s: %v", state.name, err)
		}
		var want frameFixture
		if err := json.Unmarshal(encoded, &want); err != nil {
			t.Fatalf("decode fixture %s: %v", state.name, err)
		}
		if got.Main != want.Main || got.Overlays != want.Overlays {
			t.Errorf("fixture %s: rendered markup differs from %s", state.name, path)
		}
		if got.Digest != want.Digest || !got.NextRefreshAt.Equal(want.NextRefreshAt) {
			t.Errorf("fixture %s: digest or next refresh differs from %s", state.name, path)
		}
		if frameDigest(want.Main, want.Overlays) != want.Digest {
			t.Errorf("fixture %s: digest does not match its markup", state.name)
		}
	}
}

// TestFrameNextRefreshNamesTheNearestRenderedBoundary checks the boundary of
// each fixture against the inputs that its View renders.
func TestFrameNextRefreshNamesTheNearestRenderedBoundary(t *testing.T) {
	at := frameFixtureAt
	// Event Day Boundary 06:00 in Berlin on the next day is 04:00 UTC.
	nextDay := time.Date(2026, 8, 22, 4, 0, 0, 0, time.UTC)
	want := map[string]time.Time{
		// The Side Talk is in another Location and ends sooner. It must not
		// set the refresh of Main Hall.
		"location-signage": at.Add(45 * time.Minute),
		// Event Overview shows every Location, but suppresses Crew Only.
		"event-overview": at.Add(15 * time.Minute),
		"timeline":       at.Add(15 * time.Minute),
		// A Stage Timer has no Session widget, and its text is bound.
		"stage-timer":          {},
		"stage-timer-elapsed":  {},
		"stage-timer-two-live": {},
		// The overrunning Session at the Side Stage ends first.
		"crew-overview-two-live": at.Add(20 * time.Minute),
		"crew-overview":          at.Add(45 * time.Minute),
		"competition-output":     {},
		"standby":                {},
		"emergency-alert":        at.Add(10 * time.Minute),
		"urgent-notice-replace":  at.Add(45 * time.Minute),
		"technical-difficulties": at.Add(5 * time.Minute),
		"overlays":               at.Add(20 * time.Minute),
	}
	for _, state := range frameFixtureStates() {
		frame := renderFixtureFrame(t, state.captured, at)
		expected, ok := want[state.name]
		if !ok {
			t.Fatalf("fixture %s has no expected boundary", state.name)
		}
		if !frame.NextRefreshAt.Equal(expected) {
			t.Errorf("%s next refresh = %v, want %v", state.name, frame.NextRefreshAt, expected)
		}
	}

	// A Timeline without Sessions has no day section, so it has no boundary.
	// Its Event day boundary is then not read.
	empty := frameFixtureStates()[2].captured
	empty.found.Sessions = nil
	empty.found.EventDayBoundary = ""
	if frame := renderFixtureFrame(t, empty, at); !frame.NextRefreshAt.IsZero() {
		t.Errorf("empty Timeline next refresh = %v, want none", frame.NextRefreshAt)
	}

	// A Timeline without a nearer Session end refreshes at the next Event day.
	timeline := frameFixtureStates()[2].captured
	timeline.found.Sessions = []store.DisplaySessionState{
		scheduledDisplaySession(42, "Workshop", at.Add(-time.Hour), at.Add(-30*time.Minute), 7),
	}
	if frame := renderFixtureFrame(t, timeline, at); !frame.NextRefreshAt.Equal(nextDay) {
		t.Errorf("Timeline next refresh = %v, want the Event Day Boundary %v", frame.NextRefreshAt, nextDay)
	}
}

func TestNextEventDayBoundaryFollowsTheEventTimezone(t *testing.T) {
	cases := []struct {
		name     string
		at       time.Time
		timezone string
		boundary string
		want     time.Time
	}{
		{
			name: "after the boundary", at: time.Date(2026, 8, 21, 9, 30, 0, 0, time.UTC),
			timezone: "Europe/Berlin", boundary: "06:00",
			want: time.Date(2026, 8, 22, 4, 0, 0, 0, time.UTC),
		},
		{
			// 02:00 in Berlin is before 06:00, so the day ends at 06:00
			// local on the same date.
			name: "before the boundary", at: time.Date(2026, 8, 21, 0, 0, 0, 0, time.UTC),
			timezone: "Europe/Berlin", boundary: "06:00",
			want: time.Date(2026, 8, 21, 4, 0, 0, 0, time.UTC),
		},
		{
			name: "on the boundary", at: time.Date(2026, 8, 21, 4, 0, 0, 0, time.UTC),
			timezone: "Europe/Berlin", boundary: "06:00",
			want: time.Date(2026, 8, 22, 4, 0, 0, 0, time.UTC),
		},
		{
			// Berlin leaves summer time on 25 October 2026. The Event day
			// that starts on 25 October is 25 hours long.
			name: "daylight saving time ends", at: time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC),
			timezone: "Europe/Berlin", boundary: "06:00",
			want: time.Date(2026, 10, 26, 5, 0, 0, 0, time.UTC),
		},
		{
			// Berlin starts summer time on 29 March 2026 at 02:00, so a
			// 02:30 boundary falls in the gap.
			name: "boundary in the gap", at: time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC),
			timezone: "Europe/Berlin", boundary: "02:30",
			want: time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC),
		},
		{
			name: "no timezone", at: time.Date(2026, 8, 21, 9, 30, 0, 0, time.UTC),
			boundary: "00:00",
			want:     time.Date(2026, 8, 22, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, testCase := range cases {
		got, err := nextEventDayBoundary(testCase.at, testCase.timezone, testCase.boundary)
		if err != nil {
			t.Fatalf("%s: %v", testCase.name, err)
		}
		if !got.Equal(testCase.want) {
			t.Errorf("%s = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestLayoutWidgetsFindSessionWidgets(t *testing.T) {
	cases := []struct {
		widgets       []string
		sessionWidget bool
		timeline      bool
	}{
		{widgets: []string{displayviews.WidgetNowNext}, sessionWidget: true},
		{widgets: []string{displayviews.WidgetRotation}, sessionWidget: true},
		{widgets: []string{displayviews.WidgetTimeline}, sessionWidget: true, timeline: true},
		{widgets: []string{displayviews.WidgetClock, displayviews.WidgetStageTimer, displayviews.WidgetProgramOutput}},
	}
	for _, testCase := range cases {
		var layout displayviews.Layout
		for _, widget := range testCase.widgets {
			layout.Regions = append(layout.Regions, displayviews.Region{Name: widget, Widget: widget})
		}
		sessionWidget, timeline := layoutWidgets(layout)
		if sessionWidget != testCase.sessionWidget || timeline != testCase.timeline {
			t.Errorf("layoutWidgets(%v) = %t, %t", testCase.widgets, sessionWidget, timeline)
		}
	}
}

// TestFrameRedactedLiveSessionSetsItsForecastEnd covers a Live Crew Only
// Session on public Views. Its lifecycle is redacted, so Now / Next drops it
// at its Forecast End, which must be a boundary.
func TestFrameRedactedLiveSessionSetsItsForecastEnd(t *testing.T) {
	at := frameFixtureAt
	live := liveDisplaySession(41, "Rehearsal", at.Add(-30*time.Minute), at.Add(10*time.Minute))
	live.AudienceVisibility = "CrewOnly"
	for _, viewKey := range []string{displayviews.LocationSignage, displayviews.Timeline} {
		captured := capturedState{found: store.DisplaySnapshotState{
			Display: store.Display{ID: 3, Name: "Hall"}, ActiveEventID: 1,
			EventTimezone: "UTC", EventDayBoundary: "06:00",
			LocationID: 7, LocationName: "Main Hall", ViewKey: viewKey,
			Sessions: []store.DisplaySessionState{live},
		}}
		frame := renderFixtureFrame(t, captured, at)
		if strings.Contains(frame.Main, "Rehearsal") {
			t.Fatalf("%s frame shows the Crew Only title", viewKey)
		}
		if !frame.NextRefreshAt.Equal(live.ForecastEnd) {
			t.Errorf("%s next refresh = %v, want the redacted Forecast End %v",
				viewKey, frame.NextRefreshAt, live.ForecastEnd)
		}
	}
}

// TestFrameDigestIsConstantUntilTheNextRefresh is the property test of the
// boundary rule: between the projection instant and the next refresh, the
// unbound markup does not change. At the next refresh, the next boundary is
// strictly later.
func TestFrameDigestIsConstantUntilTheNextRefresh(t *testing.T) {
	random := rand.New(rand.NewPCG(20261212, 259))
	// The race detector makes each render slow, so the walk takes a small
	// random sample plus the two edges of each span.
	const samples = 40
	for _, state := range frameFixtureStates() {
		at := frameFixtureAt
		// Walk three boundaries of each fixture.
		for range 3 {
			first := renderFixtureFrame(t, state.captured, at)
			end := first.NextRefreshAt
			if end.IsZero() {
				end = at.Add(48 * time.Hour)
			}
			span := end.Sub(at)
			instants := []time.Time{at, end.Add(-time.Nanosecond)}
			for range samples {
				instants = append(instants, at.Add(time.Duration(random.Int64N(int64(span)))))
			}
			for _, instant := range instants {
				if sampled := renderFixtureFrame(t, state.captured, instant); sampled.Digest != first.Digest {
					t.Fatalf("%s: digest changed at %s before the next refresh %s",
						state.name, instant.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
				}
			}
			if first.NextRefreshAt.IsZero() {
				break
			}
			next := renderFixtureFrame(t, state.captured, first.NextRefreshAt)
			if !next.NextRefreshAt.IsZero() && !next.NextRefreshAt.After(first.NextRefreshAt) {
				t.Fatalf("%s: next refresh at the boundary %s is %s, want later",
					state.name, first.NextRefreshAt, next.NextRefreshAt)
			}
			at = first.NextRefreshAt
		}
	}
}

func TestFrameDigestSeparatesMainAndOverlays(t *testing.T) {
	if frameDigest("ab", "c") == frameDigest("a", "bc") {
		t.Fatal("frame digest does not separate the main markup from the overlays")
	}
	sum := sha256.Sum256([]byte("main\x00overlay"))
	if frameDigest("main", "overlay") != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatal("frame digest is not base64url SHA-256 of main, a zero byte and overlays")
	}
}

// TestFrameProofBindsTheFrame checks the proof state of a frame, including
// its validity bound.
func TestFrameProofBindsTheFrame(t *testing.T) {
	at := frameFixtureAt
	states := frameFixtureStates()
	overlays := renderFixtureFrame(t, states[11].captured, at)
	overlays.Ticket = displaystream.FrameTicket{
		Cursor: displaystream.Cursor{StreamID: "stream", Position: 41}, Sequence: 812,
	}
	overlays.Snapshot.Theme = ThemeRevisions{Installation: 3, Event: 7}
	proof := frameProof(overlays)
	want := displaystream.ProofState{
		DisplayID: 3, MarkupVersion: MarkupContractVersion, StreamID: "stream",
		StreamPosition: 41, FrameSequence: 812, FrameDigest: overlays.Digest,
		InstallationThemeRevision: 3, EventThemeRevision: 7,
		ActiveEventID: 1, ActivationGeneration: 2, PublishedRevision: 5,
		StageMessageID: 24, StageMessageRevision: 1, UrgentNoticeID: 25, UrgentNoticeRevision: 1,
		// The next refresh is 20 minutes away, so the lifetime bounds it.
		IssuedAt: at, ValidUntil: at.Add(proofLifetime),
		// The proof carries the content boundary for the delivery ledger.
		NextRefreshAt: at.Add(20 * time.Minute),
	}
	if proof != want {
		t.Fatalf("frame proof = %+v, want %+v", proof, want)
	}
	alert := renderFixtureFrame(t, states[8].captured, at)
	alert.NextRefreshAt = at.Add(10 * time.Second)
	alertProof := frameProof(alert)
	if alertProof.EmergencyAlertID != 21 || !alertProof.ValidUntil.Equal(at.Add(10*time.Second)) {
		t.Fatalf("proof before a near boundary = %d valid until %v, want 21 until the boundary",
			alertProof.EmergencyAlertID, alertProof.ValidUntil)
	}
	standby := renderFixtureFrame(t, states[7].captured, at)
	if !frameProof(standby).Standby {
		t.Fatal("Standby frame proof does not bind Standby")
	}
}

// frameProjector serves the state that a store read at the instant at would
// return. It stands in for the degraded projector, so the test needs no
// Display rows.
type frameProjector func(at time.Time) store.DisplaySnapshotState

func (projector frameProjector) ProjectDisplaySnapshot(
	_ string,
	_ store.DisplaySnapshotState,
	_ error,
	at time.Time,
) (store.DisplaySnapshotState, error) {
	return projector(at), nil
}

type fakeTickets struct {
	mu       sync.Mutex
	sequence uint64
}

func (tickets *fakeTickets) FrameTicket() displaystream.FrameTicket {
	tickets.mu.Lock()
	defer tickets.mu.Unlock()
	tickets.sequence++
	return displaystream.FrameTicket{
		Cursor: displaystream.Cursor{StreamID: "test-stream", Position: 1}, Sequence: tickets.sequence,
	}
}

func newFrameTestService(t *testing.T, clock func() time.Time, projector EmergencySnapshotProjector) *Service {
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
	service, err := New(storage, Config{
		Now: clock, Random: bytes.NewReader(nil), EnrollmentTTL: time.Minute, Emergency: projector,
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}
	return service
}

func testDisplayCredential() string {
	return base64.RawURLEncoding.EncodeToString(make([]byte, displayTokenBytes))
}

// TestFrameRequestThatSpansABoundaryUsesOneInstant passes the Forecast End
// during the request. The frame follows the projection instant, names that
// Forecast End as its next refresh, and its server time is the midpoint.
func TestFrameRequestThatSpansABoundaryUsesOneInstant(t *testing.T) {
	start := frameFixtureAt.Add(-time.Hour)
	end := frameFixtureAt.Add(time.Millisecond)
	var calls atomic.Int64
	clock := func() time.Time {
		// The first read is the projection instant. Later reads are after
		// the Forecast End.
		if calls.Add(1) == 1 {
			return frameFixtureAt
		}
		return end.Add(time.Second)
	}
	projector := frameProjector(func(at time.Time) store.DisplaySnapshotState {
		return store.DisplaySnapshotState{
			Display: store.Display{ID: 3, Name: "Hall"}, ActiveEventID: 1,
			EventTimezone: "UTC", EventDayBoundary: "06:00",
			LocationID: 7, LocationName: "Main Hall", ViewKey: displayviews.LocationSignage,
			Sessions: []store.DisplaySessionState{scheduledDisplaySession(41, "Opening", start, end, 7)},
		}
	})
	service := newFrameTestService(t, clock, projector)
	frame, err := service.Frame(t.Context(), testDisplayCredential(), &fakeTickets{})
	if err != nil {
		t.Fatalf("Frame: %v", err)
	}
	if !frame.Snapshot.At.Equal(frameFixtureAt) || !strings.Contains(frame.Main, "Opening") {
		t.Fatalf("frame at %v does not show the Session before its Forecast End", frame.Snapshot.At)
	}
	if !frame.NextRefreshAt.Equal(end) {
		t.Fatalf("next refresh = %v, want the Forecast End %v", frame.NextRefreshAt, end)
	}
	if want := frameFixtureAt.Add(end.Add(time.Second).Sub(frameFixtureAt) / 2); !frame.Snapshot.ServerTime.Equal(want) {
		t.Fatalf("server time = %v, want the request midpoint %v", frame.Snapshot.ServerTime, want)
	}
	if frame.Ticket.Sequence != 1 || frame.Proof.FrameSequence != 1 || frame.Proof.DisplayID != 3 {
		t.Fatalf("frame ticket %+v or proof does not name the capture", frame.Ticket)
	}
	if !frame.Proof.ValidUntil.Equal(end) {
		t.Fatalf("proof valid until %v, want the next refresh %v", frame.Proof.ValidUntil, end)
	}
}

func TestFrameRefusesAMissingTicketSourceAndABadCredential(t *testing.T) {
	service := newFrameTestService(t, func() time.Time { return frameFixtureAt }, nil)
	if _, err := service.Frame(t.Context(), testDisplayCredential(), nil); err == nil {
		t.Fatal("Frame without a ticket source succeeded")
	}
	if _, err := service.Frame(t.Context(), "short", &fakeTickets{}); !errors.Is(err, ErrDisplayAuthentication) {
		t.Fatalf("Frame with a malformed credential error = %v", err)
	}
	if _, err := service.Frame(t.Context(), testDisplayCredential(), &fakeTickets{}); !errors.Is(err, ErrDisplayAuthentication) {
		t.Fatalf("Frame with an unknown credential error = %v", err)
	}
}

type captureLabel struct{}

// TestFrameCapturesOfOneDisplayAreSerialized runs two frame requests of one
// Display around an Override expiry. Request A takes sequence 1 and pauses
// before it reads the clock. Request B must wait for A's capture. If B could
// pass, the test lets it read the clock first, so B with sequence 2 would
// show the older Override. Run it with -race -count=20.
func TestFrameCapturesOfOneDisplayAreSerialized(t *testing.T) {
	expiry := frameFixtureAt.Add(time.Second)
	var reads atomic.Int64
	clock := func() time.Time {
		if reads.Add(1) == 1 {
			return frameFixtureAt
		}
		return expiry
	}
	projector := frameProjector(func(at time.Time) store.DisplaySnapshotState {
		state := store.DisplaySnapshotState{
			Display: store.Display{ID: 3, Name: "Hall"}, ActiveEventID: 1,
			EventTimezone: "UTC", EventDayBoundary: "06:00",
			LocationID: 7, LocationName: "Main Hall", ViewKey: displayviews.LocationSignage,
		}
		// The store filters Overrides at the instant at.
		if at.Before(expiry) {
			state.UrgentNotice = &store.DisplayOverride{
				ID: 5, Revision: 1, Kind: store.DisplayOverrideUrgentNotice,
				Presentation: "Replace", Text: "Doors close", ExpiresAt: expiry,
			}
		}
		return state
	})
	service := newFrameTestService(t, clock, projector)
	queued := map[string]chan struct{}{"A": make(chan struct{}, 1), "B": make(chan struct{}, 1)}
	contended := map[string]chan struct{}{"A": make(chan struct{}, 1), "B": make(chan struct{}, 1)}
	ticketed := map[string]chan struct{}{"A": make(chan struct{}, 1), "B": make(chan struct{}, 1)}
	release := map[string]chan struct{}{"A": make(chan struct{}), "B": make(chan struct{})}
	service.frameHook = func(ctx context.Context, point string) {
		label, _ := ctx.Value(captureLabel{}).(string)
		switch point {
		case frameSeamQueued:
			queued[label] <- struct{}{}
		case frameSeamContended:
			contended[label] <- struct{}{}
		case frameSeamTicketed:
			ticketed[label] <- struct{}{}
			<-release[label]
		}
	}
	tickets := &fakeTickets{}
	type result struct {
		frame Frame
		err   error
	}
	results := map[string]chan result{"A": make(chan result, 1), "B": make(chan result, 1)}
	request := func(label string) {
		ctx := context.WithValue(t.Context(), captureLabel{}, label)
		frame, err := service.Frame(ctx, testDisplayCredential(), tickets)
		results[label] <- result{frame: frame, err: err}
	}
	go request("A")
	<-queued["A"]
	<-ticketed["A"]
	go request("B")
	<-queued["B"]
	frames := map[string]result{}
	select {
	case <-ticketed["B"]:
		// B passed the capture lock while A held it. Let B read first.
		close(release["B"])
		frames["B"] = <-results["B"]
		close(release["A"])
		frames["A"] = <-results["A"]
	case <-contended["B"]:
		// B found the capture lock held by A, and waits for it.
		close(release["A"])
		<-ticketed["B"]
		close(release["B"])
		frames["A"], frames["B"] = <-results["A"], <-results["B"]
	}
	for label, found := range frames {
		if found.err != nil {
			t.Fatalf("request %s: %v", label, found.err)
		}
	}
	newer, older := frames["A"].frame, frames["B"].frame
	if older.Ticket.Sequence > newer.Ticket.Sequence {
		newer, older = older, newer
	}
	if newer.Snapshot.UrgentNotice != nil && older.Snapshot.UrgentNotice == nil {
		t.Fatalf("sequence %d shows the expired Override after sequence %d removed it",
			newer.Ticket.Sequence, older.Ticket.Sequence)
	}
	if newer.Snapshot.At.Before(older.Snapshot.At) {
		t.Fatalf("sequence %d has an earlier projection instant than sequence %d",
			newer.Ticket.Sequence, older.Ticket.Sequence)
	}
}

func TestFrameCaptureHonorsCancellation(t *testing.T) {
	projector := frameProjector(func(time.Time) store.DisplaySnapshotState {
		return store.DisplaySnapshotState{Display: store.Display{ID: 3}, Standby: true}
	})
	service := newFrameTestService(t, func() time.Time { return frameFixtureAt }, projector)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	queuedSecond := make(chan struct{}, 1)
	service.frameHook = func(ctx context.Context, point string) {
		label, _ := ctx.Value(captureLabel{}).(string)
		switch {
		case label == "A" && point == frameSeamTicketed:
			entered <- struct{}{}
			<-release
		case label == "B" && point == frameSeamQueued:
			queuedSecond <- struct{}{}
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := service.Frame(context.WithValue(t.Context(), captureLabel{}, "A"), testDisplayCredential(), &fakeTickets{})
		done <- err
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), captureLabel{}, "B"))
	waiting := make(chan error, 1)
	go func() {
		_, err := service.Frame(ctx, testDisplayCredential(), &fakeTickets{})
		waiting <- err
	}()
	<-queuedSecond
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled capture error = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first capture: %v", err)
	}
}

// bindingRow is one row of the binding contract: an element selector and
// the required attributes with their value grammar.
type bindingRow struct {
	line       string
	tag        string
	attribute  string
	value      string
	class      string
	attributes map[string]string
}

func readBindingContract(t *testing.T, version string) []bindingRow {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", "binding-contract", version+".txt"))
	if err != nil {
		t.Fatalf("open binding contract %s: %v", version, err)
	}
	defer func() { _ = file.Close() }()
	var rows []bindingRow
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		row := bindingRow{line: line, attributes: make(map[string]string)}
		selector := fields[0]
		switch {
		case strings.Contains(selector, "["):
			tag, rest, _ := strings.Cut(selector, "[")
			condition := strings.TrimSuffix(rest, "]")
			row.tag = tag
			row.attribute, row.value, _ = strings.Cut(condition, "=")
		case strings.Contains(selector, "."):
			row.tag, row.class, _ = strings.Cut(selector, ".")
		default:
			t.Fatalf("binding contract row without a condition: %s", line)
		}
		for _, field := range fields[1:] {
			name, grammar, ok := strings.Cut(field, "=")
			if !ok {
				t.Fatalf("binding contract attribute without a grammar: %s", line)
			}
			row.attributes[name] = grammar
		}
		rows = append(rows, row)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read binding contract: %v", err)
	}
	return rows
}

type markupElement struct {
	tag        string
	attributes map[string]string
}

func (element markupElement) hasClass(class string) bool {
	return slices.Contains(strings.Fields(element.attributes["class"]), class)
}

func (row bindingRow) matches(element markupElement) bool {
	if element.tag != row.tag {
		return false
	}
	if row.class != "" {
		return element.hasClass(row.class)
	}
	value, ok := element.attributes[row.attribute]
	return ok && (row.value == "" || value == row.value)
}

// parseMarkupElements lists the elements of frame markup. It uses the
// lenient HTML mode of encoding/xml, which accepts bare attributes.
func parseMarkupElements(markup string) ([]markupElement, error) {
	decoder := xml.NewDecoder(strings.NewReader("<root>" + markup + "</root>"))
	decoder.Strict = false
	decoder.AutoClose = xml.HTMLAutoClose
	decoder.Entity = xml.HTMLEntity
	var elements []markupElement
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return elements, nil
		}
		if err != nil {
			return nil, err
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local == "root" {
			continue
		}
		element := markupElement{tag: start.Name.Local, attributes: make(map[string]string)}
		for _, attribute := range start.Attr {
			element.attributes[attribute.Name.Local] = attribute.Value
		}
		elements = append(elements, element)
	}
}

func checkBindingGrammar(grammar, value string) error {
	switch {
	case grammar == "time":
		parsed, err := time.Parse(bindTimeLayout, value)
		if err != nil || parsed.Format(bindTimeLayout) != value {
			return fmt.Errorf("value %q is not a bind time", value)
		}
	case grammar == "zone":
		if value == "" {
			return errors.New("empty time zone")
		}
		if _, err := time.LoadLocation(value); err != nil {
			return fmt.Errorf("value %q is not a time zone", value)
		}
	case grammar == "positive":
		parsed, err := strconv.ParseUint(value, 10, 32)
		if err != nil || parsed == 0 {
			return fmt.Errorf("value %q is not a positive integer", value)
		}
	case grammar == "key":
		if value == "" || strings.Trim(value, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return fmt.Errorf("value %q is not a key", value)
		}
	case strings.HasPrefix(grammar, "enum:"):
		if !slices.Contains(strings.Split(strings.TrimPrefix(grammar, "enum:"), "|"), value) {
			return fmt.Errorf("value %q is not in %s", value, grammar)
		}
	default:
		return fmt.Errorf("unknown grammar %q", grammar)
	}
	return nil
}

// checkBindingContract checks each element that carries a bind attribute
// against the contract rows, and marks the rows that matched.
func checkBindingContract(markup string, rows []bindingRow, seen map[string]bool) error {
	elements, err := parseMarkupElements(markup)
	if err != nil {
		return fmt.Errorf("parse frame markup: %w", err)
	}
	bindAttributes := make(map[string]bool)
	for _, row := range rows {
		if row.attribute != "" && row.value == "" {
			bindAttributes[row.attribute] = true
		}
		for name := range row.attributes {
			bindAttributes[name] = true
		}
	}
	for _, element := range elements {
		matched := false
		for _, row := range rows {
			if !row.matches(element) {
				continue
			}
			matched = true
			seen[row.line] = true
			for name, grammar := range row.attributes {
				value, ok := element.attributes[name]
				if !ok {
					return fmt.Errorf("<%s> for row %q lacks %s", element.tag, row.line, name)
				}
				if err := checkBindingGrammar(grammar, value); err != nil {
					return fmt.Errorf("<%s> %s for row %q: %w", element.tag, name, row.line, err)
				}
			}
		}
		if matched {
			continue
		}
		for name := range element.attributes {
			if bindAttributes[name] {
				return fmt.Errorf("<%s> carries bind attribute %s and matches no contract row", element.tag, name)
			}
		}
	}
	return nil
}

// TestBindingContractIsNeverRewritten pins each contract file. Changing a
// bind attribute needs a new MarkupContractVersion and a new file.
func TestBindingContractIsNeverRewritten(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("testdata", "binding-contract"))
	if err != nil {
		t.Fatalf("read binding contracts: %v", err)
	}
	found := make(map[string]bool)
	for _, entry := range entries {
		version, ok := strings.CutSuffix(entry.Name(), ".txt")
		if !ok {
			t.Fatalf("unexpected file %s in the binding contracts", entry.Name())
		}
		content, err := os.ReadFile(filepath.Join("testdata", "binding-contract", entry.Name()))
		if err != nil {
			t.Fatalf("read binding contract %s: %v", version, err)
		}
		sum := sha256.Sum256(content)
		pinned, ok := bindingContractDigests[version]
		if !ok {
			t.Fatalf("binding contract %s has no pinned digest", version)
		}
		if pinned != hex.EncodeToString(sum[:]) {
			t.Fatalf("binding contract %s changed. Add a new version instead", version)
		}
		found[version] = true
	}
	if !found[MarkupContractVersion] {
		t.Fatalf("no binding contract for %s", MarkupContractVersion)
	}
}

// TestFramesMatchTheBindingContract checks the fixtures and a matrix of
// sampled states, unbound and bound, against the contract of the current
// version. Every row must occur in the fixtures.
func TestFramesMatchTheBindingContract(t *testing.T) {
	rows := readBindingContract(t, MarkupContractVersion)
	seen := make(map[string]bool)
	for _, state := range frameFixtureStates() {
		for _, offset := range []time.Duration{0, time.Minute, 20 * time.Minute, 3 * time.Hour} {
			at := frameFixtureAt.Add(offset)
			snapshot, err := project(state.captured, at)
			if err != nil {
				t.Fatalf("project %s: %v", state.name, err)
			}
			frame, err := renderFrame(t.Context(), snapshot)
			if err != nil {
				t.Fatalf("render %s: %v", state.name, err)
			}
			var bound strings.Builder
			if err := FrameMain(snapshot, at).Render(t.Context(), &bound); err != nil {
				t.Fatalf("render bound %s: %v", state.name, err)
			}
			for _, markup := range []string{frame.Main, frame.Overlays, bound.String()} {
				if err := checkBindingContract(markup, rows, seen); err != nil {
					t.Fatalf("%s at %s: %v", state.name, at.Format(time.RFC3339), err)
				}
			}
		}
	}
	for _, row := range rows {
		if !seen[row.line] {
			t.Errorf("binding contract row %q occurs in no frame", row.line)
		}
	}
}

// TestBindingContractRefusesChangedAttributes feeds the checker markup with
// a missing and a renamed bind attribute.
func TestBindingContractRefusesChangedAttributes(t *testing.T) {
	rows := readBindingContract(t, MarkupContractVersion)
	for name, markup := range map[string]string{
		"missing": `<time data-stage-timer-clock data-timer-mode="countdown"></time>`,
		"renamed": `<span hidden data-threshold-at="2026-08-21T09:30:00.000Z" data-threshold-level="urgent"></span>`,
		"stray":   `<div data-progress-start="2026-08-21T09:30:00.000Z" data-progress-end="2026-08-21T09:30:00.000Z"></div>`,
		"grammar": `<li class="display-timeline-now" data-day-start="2026-08-21T09:30:00Z" data-day-end="2026-08-21T09:30:00.000Z"></li>`,
	} {
		if err := checkBindingContract(markup, rows, map[string]bool{}); err == nil {
			t.Errorf("%s bind attribute passed the binding contract", name)
		}
	}
}
