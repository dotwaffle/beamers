package sessioncontrol_test

import (
	"crypto/rand"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/displays"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store"
)

// publishDisplayFixture is an active Event with the Session Control
// Rundown, a third Location "hall-c", and Displays that a test claims and
// assigns.
type publishDisplayFixture struct {
	t        *testing.T
	storage  *store.SQLite
	producer auth.Account
	eventID  int
	sessions map[string]int
	// places holds the Lane and Location IDs of sessionControlLanes and
	// "hall-c".
	places   map[string]int
	commands *rundown.Commands
	queries  *rundown.Queries
	displays *displays.Service
	service  *sessioncontrol.Service
}

// openPublishDisplayFixture publishes the Session Control Rundown and
// Location "hall-c". It does not activate the Event, so that a test can
// assign its Displays first.
func openPublishDisplayFixture(t *testing.T) *publishDisplayFixture {
	t.Helper()
	storage, producer, eventID := openSessionControlTest(t)
	fixture := &publishDisplayFixture{
		t: t, storage: storage, producer: producer, eventID: eventID,
		sessions: publishSessionControlRundown(t, storage, producer, eventID),
		places:   sessionControlLanes(t, storage, producer, eventID),
	}
	var err error
	if fixture.commands, err = rundown.NewCommands(storage, time.Now, nil, nil); err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
	if fixture.queries, err = rundown.NewQueries(storage, nil); err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	// The Displays see the day before the Event, so that each Session of
	// the Event is still ahead.
	if fixture.displays, err = displays.New(storage, displays.Config{
		Now:           func() time.Time { return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC) },
		Random:        rand.Reader,
		EnrollmentTTL: 10 * time.Minute,
	}); err != nil {
		t.Fatalf("create Display service: %v", err)
	}
	fixture.service = newSessionControlService(t, storage)
	fixture.publish("publish-hall-c", fixture.preview(fixture.edit("create-hall-c", rundown.EditDraftInput{
		Locations: []rundown.LocationDraftInput{{Ref: "hall-c", Name: "Hall C"}},
	})))
	crew, err := fixture.queries.CrewRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read the Published Rundown: %v", err)
	}
	for _, found := range crew.Locations {
		if found.Name == "Hall C" {
			fixture.places["hall-c"] = found.ID
		}
	}
	if fixture.places["hall-c"] == 0 {
		t.Fatalf("Published Locations = %+v, want Hall C", crew.Locations)
	}
	return fixture
}

// edit saves one Draft edit and returns the IDs of its changes.
func (fixture *publishDisplayFixture) edit(commandID string, input rundown.EditDraftInput) []int {
	fixture.t.Helper()
	draft, err := fixture.queries.DraftRundown(fixture.t.Context(), fixture.producer, fixture.eventID)
	if err != nil {
		fixture.t.Fatalf("%s: read the Draft: %v", commandID, err)
	}
	input.EventID, input.CommandID, input.ExpectedDraftRevision = fixture.eventID, commandID, draft.DraftRevision
	edited, err := fixture.commands.EditDraft(fixture.t.Context(), fixture.producer, input)
	if err != nil || len(edited.Changes) == 0 {
		fixture.t.Fatalf("%s: edit the Draft = %+v, %v", commandID, edited, err)
	}
	ids := make([]int, 0, len(edited.Changes))
	for _, change := range edited.Changes {
		ids = append(ids, change.ID)
	}
	return ids
}

// preview previews the Publish of the changes.
func (fixture *publishDisplayFixture) preview(changeIDs []int) rundown.PublishPreview {
	fixture.t.Helper()
	preview, err := fixture.queries.PublishPreview(fixture.t.Context(), fixture.producer, rundown.PublishPreviewInput{
		EventID: fixture.eventID, ChangeIDs: changeIDs,
	})
	if err != nil || len(preview.ValidationFailures) != 0 {
		fixture.t.Fatalf("preview the Publish = %+v, %v", preview, err)
	}
	return preview
}

// confirm sends the Publish confirmation of a Preview.
func (fixture *publishDisplayFixture) confirm(commandID string, preview rundown.PublishPreview) error {
	_, err := fixture.commands.Publish(fixture.t.Context(), fixture.producer, rundown.PublishInput{
		EventID: fixture.eventID, CommandID: commandID,
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
			AffectedDisplayIDs: preview.AffectedDisplayIDs,
		},
	})
	return err
}

// publish confirms a Preview and requires the Publish to succeed.
func (fixture *publishDisplayFixture) publish(commandID string, preview rundown.PublishPreview) {
	fixture.t.Helper()
	if err := fixture.confirm(commandID, preview); err != nil {
		fixture.t.Fatalf("%s: publish: %v", commandID, err)
	}
}

// display claims a Display, assigns it to Location Signage in a Location,
// and returns its ID and credential.
func (fixture *publishDisplayFixture) display(name string, locationID int) (int, string) {
	fixture.t.Helper()
	ctx := fixture.t.Context()
	enrollment, err := fixture.displays.EnrollmentForBrowser(ctx, "", "")
	if err != nil {
		fixture.t.Fatalf("enroll Display %q: %v", name, err)
	}
	claimed, err := fixture.displays.ClaimEnrollment(ctx, fixture.producer, displays.ClaimInput{
		Code: enrollment.Code, Name: name, CommandID: "claim-" + strings.ReplaceAll(name, " ", "-"),
	})
	if err != nil {
		fixture.t.Fatalf("claim Display %q: %v", name, err)
	}
	fixture.assign(claimed.ID, "assign-"+strings.ReplaceAll(name, " ", "-"), locationID)
	return claimed.ID, enrollment.Credential
}

// assign assigns a Display to Location Signage in a Location. Location
// Signage shows only the Sessions of its Location, so a Display reaches
// the impact of a Session only through the Location.
func (fixture *publishDisplayFixture) assign(displayID int, commandID string, locationID int) {
	fixture.t.Helper()
	if _, err := fixture.displays.Assign(fixture.t.Context(), fixture.producer, displays.AssignInput{
		DisplayID: displayID, EventID: fixture.eventID, LocationID: locationID,
		ViewKey: displayviews.LocationSignage, CommandID: commandID,
	}); err != nil {
		fixture.t.Fatalf("%s: assign Display %d: %v", commandID, displayID, err)
	}
}

// shows reports whether the Display Snapshot of a credential shows the
// Session.
func (fixture *publishDisplayFixture) shows(credential string, sessionID int) bool {
	fixture.t.Helper()
	snapshot, err := fixture.displays.Current(fixture.t.Context(), credential)
	if err != nil {
		fixture.t.Fatalf("read the Display Snapshot: %v", err)
	}
	return slices.ContainsFunc(snapshot.Sessions, func(found displays.Session) bool {
		return found.ID == sessionID
	})
}

// lanesOf returns the Lane IDs that the Display Snapshot of a credential
// gives the Session, or nil when it does not show the Session.
func (fixture *publishDisplayFixture) lanesOf(credential string, sessionID int) []int {
	fixture.t.Helper()
	snapshot, err := fixture.displays.Current(fixture.t.Context(), credential)
	if err != nil {
		fixture.t.Fatalf("read the Display Snapshot: %v", err)
	}
	for _, found := range snapshot.Sessions {
		if found.ID == sessionID {
			return found.LaneIDs
		}
	}
	return nil
}

// reinstate cancels a Scheduled Session and reinstates it in Lane "B" and
// Location "hall-b".
func (fixture *publishDisplayFixture) reinstate(name string) {
	fixture.t.Helper()
	fixture.reinstateCanceled(name, fixture.cancel(name))
}

// cancel cancels a Scheduled Session and returns its live state revision.
func (fixture *publishDisplayFixture) cancel(name string) int {
	fixture.t.Helper()
	canceled, err := fixture.service.Cancel(fixture.t.Context(), fixture.producer, sessioncontrol.CancelInput{
		EventID: fixture.eventID, SessionID: fixture.sessions[name], CommandID: "cancel-" + name, Confirmed: true,
	})
	if err != nil {
		fixture.t.Fatalf("cancel %s: %v", name, err)
	}
	return canceled.LiveStateRevision
}

// reinstateCanceled reinstates a Canceled Session in Lane "B" and
// Location "hall-b".
func (fixture *publishDisplayFixture) reinstateCanceled(name string, liveStateRevision int) {
	fixture.t.Helper()
	ctx, sessionID := fixture.t.Context(), fixture.sessions[name]
	input := sessioncontrol.ReinstateInput{
		EventID: fixture.eventID, SessionID: sessionID, CommandID: "reinstate-" + name,
		ExpectedLiveStateRevision: liveStateRevision,
		ForecastStart:             time.Date(2026, 8, 21, 20, 0, 0, 0, time.UTC),
		LaneIDs:                   []int{fixture.places["B"]},
		LocationIDs:               []int{fixture.places["hall-b"]},
		Confirmed:                 true,
	}
	preview, err := fixture.service.PreviewReinstate(ctx, fixture.producer, sessioncontrol.PreviewReinstateInput{
		EventID: fixture.eventID, SessionID: sessionID, ForecastStart: input.ForecastStart,
		LaneIDs: input.LaneIDs, LocationIDs: input.LocationIDs,
	})
	if err != nil {
		fixture.t.Fatalf("preview the Reinstate of %s: %v", name, err)
	}
	input.PreviewFingerprint = preview.Fingerprint
	input.HardBoundaryConfirmed = preview.RequiresHardBoundaryConfirmation
	if _, err = fixture.service.Reinstate(ctx, fixture.producer, input); err != nil {
		fixture.t.Fatalf("reinstate %s: %v", name, err)
	}
}

// TestPublishOfALocationChangeMovesAReinstatedSession pins that a Publish
// that changes the Locations of a reinstated Session clears its forecast
// Locations. The Session leaves the Location of its Reinstate, B, and the
// Displays show it at its new Published Location, C, and its Published
// Lane, A, because the Publish clears the forecast Lanes too. The Publish
// impact names the Displays of both Locations. A Publish that keeps the
// Lanes and Locations keeps the forecast placement.
func TestPublishOfALocationChangeMovesAReinstatedSession(t *testing.T) {
	fixture := openPublishDisplayFixture(t)
	hallB, hallBCredential := fixture.display("Hall B Signage", fixture.places["hall-b"])
	hallC, hallCCredential := fixture.display("Hall C Signage", fixture.places["hall-c"])
	activateSessionControlEvent(t, fixture.storage, fixture.producer, fixture.eventID)
	fixture.reinstate("cancelable")
	moved := fixture.sessions["cancelable"]
	if !fixture.shows(hallBCredential, moved) || fixture.shows(hallCCredential, moved) {
		t.Fatalf("before the Publish, want the reinstated Session in Hall B only")
	}
	// A Publish that keeps the Locations keeps the forecast placement.
	fixture.publish("publish-retitle", fixture.preview(fixture.edit("retitle", rundown.EditDraftInput{
		Sessions: []rundown.SessionDraftInput{{ID: moved, Title: "Retitled", UpdateFields: []string{"title"}}},
	})))
	if !fixture.shows(hallBCredential, moved) || fixture.shows(hallCCredential, moved) {
		t.Fatalf("after a title Publish, want the reinstated Session in Hall B only")
	}
	if got := fixture.lanesOf(hallBCredential, moved); !slices.Equal(got, []int{fixture.places["B"]}) {
		t.Fatalf("after a title Publish, Lanes = %v, want the forecast Lane %d", got, fixture.places["B"])
	}

	preview := fixture.preview(fixture.edit("move-to-hall-c", rundown.EditDraftInput{
		Sessions: []rundown.SessionDraftInput{{
			ID:              moved,
			AddLocations:    []rundown.TargetRef{{ID: fixture.places["hall-c"]}},
			RemoveLocations: []rundown.TargetRef{{ID: fixture.places["hall-a"]}},
			UpdateFields:    []string{"add_locations", "remove_locations"},
		}},
	}))
	for _, want := range []string{
		"Display #" + strconv.Itoa(hallB) + " Hall B Signage",
		"Display #" + strconv.Itoa(hallC) + " Hall C Signage",
	} {
		if !slices.Contains(preview.AffectedDisplays, want) {
			t.Errorf("Publish impact = %v, want %q", preview.AffectedDisplays, want)
		}
	}
	fixture.publish("publish-move-to-hall-c", preview)

	if fixture.shows(hallBCredential, moved) {
		t.Errorf("after the Publish, the Display in Hall B shows the Session")
	}
	if !fixture.shows(hallCCredential, moved) {
		t.Errorf("after the Publish, the Display in Hall C does not show the Session")
	}
	if got := fixture.lanesOf(hallCCredential, moved); !slices.Equal(got, []int{fixture.places["A"]}) {
		t.Errorf("after the Publish, Lanes = %v, want the Published Lane %d", got, fixture.places["A"])
	}
}

// TestPublishOfALaneChangeClearsTheForecastPlacementOfAReinstatedSession
// pins that a Publish that changes only the Lanes of a reinstated Session
// clears both forecast lists. The Session leaves Hall B, where its Reinstate
// put it, and the Displays show it at its Published Location, Hall A, in
// its new Published Lane, A2. The Publish impact names the Displays of
// both Locations.
func TestPublishOfALaneChangeClearsTheForecastPlacementOfAReinstatedSession(t *testing.T) {
	fixture := openPublishDisplayFixture(t)
	fixture.publish("publish-lane-a2", fixture.preview(fixture.edit("create-lane-a2", rundown.EditDraftInput{
		Lanes: []rundown.LaneDraftInput{{Ref: "lane-a2", Name: "Lane A2", Location: rundown.TargetRef{ID: fixture.places["hall-a"]}}},
	})))
	crew, err := fixture.queries.CrewRundown(t.Context(), fixture.producer, fixture.eventID)
	if err != nil {
		t.Fatalf("read the Published Rundown: %v", err)
	}
	laneA2 := 0
	for _, found := range crew.Lanes {
		if found.Name == "Lane A2" {
			laneA2 = found.ID
		}
	}
	if laneA2 == 0 {
		t.Fatalf("Published Lanes = %+v, want Lane A2", crew.Lanes)
	}
	hallA, hallACredential := fixture.display("Hall A Signage", fixture.places["hall-a"])
	hallB, hallBCredential := fixture.display("Hall B Signage", fixture.places["hall-b"])
	activateSessionControlEvent(t, fixture.storage, fixture.producer, fixture.eventID)
	fixture.reinstate("cancelable")
	moved := fixture.sessions["cancelable"]
	if !fixture.shows(hallBCredential, moved) || fixture.shows(hallACredential, moved) {
		t.Fatalf("before the Publish, want the reinstated Session in Hall B only")
	}

	preview := fixture.preview(fixture.edit("swap-lane", rundown.EditDraftInput{
		Sessions: []rundown.SessionDraftInput{{
			ID:           moved,
			AddLanes:     []rundown.TargetRef{{ID: laneA2}},
			RemoveLanes:  []rundown.TargetRef{{ID: fixture.places["A"]}},
			UpdateFields: []string{"add_lanes", "remove_lanes"},
		}},
	}))
	for _, id := range []int{hallA, hallB} {
		if !affects(preview, id) {
			t.Errorf("Publish impact = %v, want Display %d", preview.AffectedDisplayIDs, id)
		}
	}
	fixture.publish("publish-swap-lane", preview)

	if fixture.shows(hallBCredential, moved) {
		t.Errorf("after the Publish, the Display in Hall B shows the Session")
	}
	if !fixture.shows(hallACredential, moved) {
		t.Fatalf("after the Publish, the Display in Hall A does not show the Session")
	}
	if got := fixture.lanesOf(hallACredential, moved); !slices.Equal(got, []int{laneA2}) {
		t.Errorf("after the Publish, Lanes = %v, want the Published Lane %d", got, laneA2)
	}
}

// affects reports whether the Publish impact of a Preview names the
// Display.
func affects(preview rundown.PublishPreview, displayID int) bool {
	return slices.Contains(preview.AffectedDisplayIDs, displayID)
}

// retitle previews the Publish of a new title for the "cancelable"
// Session, which is in Hall A.
func (fixture *publishDisplayFixture) retitle() rundown.PublishPreview {
	fixture.t.Helper()
	return fixture.preview(fixture.edit("retitle-cancelable", rundown.EditDraftInput{
		Sessions: []rundown.SessionDraftInput{{
			ID: fixture.sessions["cancelable"], Title: "Retitled", UpdateFields: []string{"title"},
		}},
	}))
}

// TestPublishRefusesAPreviewThatAReinstateOutgrew pins that a Reinstate
// after the Preview, which shows the Session in another Location, makes
// the confirmation stale. The Reinstate changes neither Rundown revision,
// but the impact of the Publish now names a Display that the Preview did
// not name. A new Preview names it and can be confirmed.
func TestPublishRefusesAPreviewThatAReinstateOutgrew(t *testing.T) {
	fixture := openPublishDisplayFixture(t)
	hallB, _ := fixture.display("Hall B Signage", fixture.places["hall-b"])
	activateSessionControlEvent(t, fixture.storage, fixture.producer, fixture.eventID)
	revision := fixture.cancel("cancelable")
	preview := fixture.retitle()
	if affects(preview, hallB) {
		t.Fatalf("Publish impact before the Reinstate = %v, want no Display in Hall B", preview.AffectedDisplays)
	}
	fixture.reinstateCanceled("cancelable", revision)

	if err := fixture.confirm("publish-outgrown", preview); !errors.Is(err, rundown.ErrStalePreview) {
		t.Fatalf("Publish after the Reinstate = %v, want %v", err, rundown.ErrStalePreview)
	}
	current := fixture.preview(preview.ChangeIDs)
	if !affects(current, hallB) {
		t.Fatalf("Publish impact after the Reinstate = %v, want the Display in Hall B", current.AffectedDisplays)
	}
	fixture.publish("publish-current", current)
}

// TestPublishRefusesAPreviewThatADisplayReassignmentOutgrew pins that a
// Display that joins an affected Location after the Preview makes the
// confirmation stale. The reassignment changes neither Rundown revision.
func TestPublishRefusesAPreviewThatADisplayReassignmentOutgrew(t *testing.T) {
	fixture := openPublishDisplayFixture(t)
	moved, _ := fixture.display("Roaming Signage", fixture.places["hall-b"])
	preview := fixture.retitle()
	if affects(preview, moved) {
		t.Fatalf("Publish impact in Hall B = %v, want no Display", preview.AffectedDisplays)
	}
	fixture.assign(moved, "move-to-hall-a", fixture.places["hall-a"])

	if err := fixture.confirm("publish-outgrown", preview); !errors.Is(err, rundown.ErrStalePreview) {
		t.Fatalf("Publish after the reassignment = %v, want %v", err, rundown.ErrStalePreview)
	}
}

// TestPublishAcceptsAPreviewWhoseImpactShrank pins that a Display that
// leaves the affected Locations after the Preview does not make the
// confirmation stale. The Publish then changes fewer Displays than the
// Producer confirmed, and none that the Producer did not confirm.
func TestPublishAcceptsAPreviewWhoseImpactShrank(t *testing.T) {
	fixture := openPublishDisplayFixture(t)
	moved, _ := fixture.display("Roaming Signage", fixture.places["hall-a"])
	preview := fixture.retitle()
	if !affects(preview, moved) {
		t.Fatalf("Publish impact in Hall A = %v, want the Display", preview.AffectedDisplays)
	}
	fixture.assign(moved, "move-to-hall-b", fixture.places["hall-b"])

	fixture.publish("publish-shrunk", preview)
}

// TestPublishRefusesAPreviewWhoseDisplaysWereSwapped pins that the
// confirmation covers which Displays change, not only how many. Display A
// is in the affected Location and Display B is not. After the Preview the
// two swap their Locations, so the impact names B in place of A. The
// Publish is stale, and it leaves the Published revision and the Draft
// change as they were.
func TestPublishRefusesAPreviewWhoseDisplaysWereSwapped(t *testing.T) {
	fixture := openPublishDisplayFixture(t)
	first, _ := fixture.display("Display A", fixture.places["hall-a"])
	second, _ := fixture.display("Display B", fixture.places["hall-b"])
	preview := fixture.retitle()
	if !affects(preview, first) || affects(preview, second) {
		t.Fatalf("Publish impact = %v, want Display A and not Display B", preview.AffectedDisplays)
	}
	fixture.assign(first, "swap-a-to-hall-b", fixture.places["hall-b"])
	fixture.assign(second, "swap-b-to-hall-a", fixture.places["hall-a"])

	if err := fixture.confirm("publish-swapped", preview); !errors.Is(err, rundown.ErrStalePreview) {
		t.Fatalf("Publish after the swap = %v, want %v", err, rundown.ErrStalePreview)
	}
	// The change is still Effective: a Preview of it again selects it at
	// the same revisions.
	current := fixture.preview(preview.ChangeIDs)
	if current.DraftRevision != preview.DraftRevision ||
		current.PublishedRevision != preview.PublishedRevision ||
		!slices.Equal(current.ChangeIDs, preview.ChangeIDs) {
		t.Errorf("Preview after the refusal = revisions %d/%d, changes %v; want %d/%d, %v",
			current.DraftRevision, current.PublishedRevision, current.ChangeIDs,
			preview.DraftRevision, preview.PublishedRevision, preview.ChangeIDs)
	}
}
