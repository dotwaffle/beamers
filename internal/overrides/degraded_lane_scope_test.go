package overrides

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestDegradedLaneEmergencyNeedsEveryLaneInItsLocation proves that the
// degraded Emergency Alert path judges a Lane target as the durable path
// does: the actor needs a grant on every Lane that the Displays it reaches
// show.
func TestDegradedLaneEmergencyNeedsEveryLaneInItsLocation(t *testing.T) {
	t.Parallel()
	const (
		eventID   = 7
		talks     = 11
		workshops = 12
		annex     = 13
	)
	service := &Service{displaySnapshots: map[string]store.DisplaySnapshotState{
		"hall": {
			ActiveEventID: eventID, LocationID: 1, ViewKey: "location-signage",
			TargetLaneIDs: []int{talks, workshops},
		},
		"annex": {
			ActiveEventID: eventID, LocationID: 2, ViewKey: "location-signage",
			TargetLaneIDs: []int{annex},
		},
	}}
	operator := func(laneIDs ...int) auth.Account {
		scope := viewer.EventScope{
			LaneIDs:      make(map[int]struct{}, len(laneIDs)),
			Capabilities: map[viewer.Capability]struct{}{viewer.EmergencyAlert: {}},
		}
		for _, laneID := range laneIDs {
			scope.LaneIDs[laneID] = struct{}{}
		}
		return auth.Account{
			ID: 2, EventRoles: map[int]viewer.Role{eventID: viewer.Operator},
			EventScopes: map[int]viewer.EventScope{eventID: scope},
		}
	}
	lane := func(laneID int) Target {
		return Target{Type: store.DisplayOverrideTargetLane, ID: laneID}
	}
	for _, test := range []struct {
		name   string
		actor  auth.Account
		target Target
		want   bool
	}{
		{"a grant on one of two Lanes", operator(talks), lane(talks), false},
		{"a grant on both Lanes", operator(talks, workshops), lane(talks), true},
		{"the only Lane in a Location", operator(annex), lane(annex), true},
		{"a Lane that is not granted", operator(annex), lane(talks), false},
		{"a Lane that no Display shows", operator(99), lane(99), true},
	} {
		if got := service.canOperateDegradedEmergencyLocked(test.actor, eventID, test.target); got != test.want {
			t.Errorf("%s: allowed = %t, want %t", test.name, got, test.want)
		}
	}
}

// TestDegradedLaneEmergencyRefusalNamesTheLocation runs the degraded
// Emergency Alert commands as an Operator who holds one of the two Lanes in
// a Location. Preview, activation, and Clear refuse with the Location of the
// Displays, and the receipts that recovery writes keep that message. An
// Operator who does not hold the target Lane gets the plain refusal.
func TestDegradedLaneEmergencyRefusalNamesTheLocation(t *testing.T) {
	const (
		talks     = 11
		workshops = 12
		annex     = 13
		location  = `Hall "A"`
	)
	now := time.Date(2026, time.July, 24, 13, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	hostContext := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	if err := store.Initialize(hostContext, dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(hostContext, dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	authentication, err := auth.New(storage, auth.DefaultConfig())
	if err != nil {
		t.Fatalf("create authentication service: %v", err)
	}
	bootstrap, err := authentication.Accounts().IssueBootstrap(t.Context())
	if err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	session, err := authentication.Accounts().BootstrapAdministrator(
		t.Context(), bootstrap, "Ada Admin", "correct horse battery staple", auth.CrewSession,
	)
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	eventService, err := events.New(storage, func() time.Time { return now }, nil, nil)
	if err != nil {
		t.Fatalf("create Event service: %v", err)
	}
	event, err := eventService.Create(t.Context(), session.Account, events.CreateInput{
		Name: "Degraded Lane Event", PlannedStartDate: "2026-08-21",
		PlannedEndDate: "2026-08-23", Timezone: "Europe/Berlin",
		EventLocale: "de-DE", EventDayBoundary: "06:00",
		CommandID: "create-degraded-lane-event",
	})
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	producer := session.Account
	producer.EventRoles = map[int]viewer.Role{event.ID: viewer.Producer}
	operator := func(laneIDs ...int) auth.Account {
		actor := session.Account
		actor.Administrator = false
		actor.EventRoles = map[int]viewer.Role{event.ID: viewer.Operator}
		scope := viewer.EventScope{
			LaneIDs:      make(map[int]struct{}, len(laneIDs)),
			Capabilities: map[viewer.Capability]struct{}{viewer.EmergencyAlert: {}},
		}
		for _, laneID := range laneIDs {
			scope.LaneIDs[laneID] = struct{}{}
		}
		actor.EventScopes = map[int]viewer.EventScope{event.ID: scope}
		return actor
	}
	partial, outsider := operator(talks), operator(annex)
	service, err := New(t.Context(), storage, func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Override service: %v", err)
	}
	if _, err = service.ProjectDisplaySnapshot("hall-display", store.DisplaySnapshotState{
		Display:       store.Display{ID: 9, Name: "Hall Display"},
		ActiveEventID: event.ID, LocationID: 4, LocationName: location,
		ViewKey: "location-signage", TargetLaneIDs: []int{talks, workshops},
	}, nil, now); err != nil {
		t.Fatalf("cache Display: %v", err)
	}
	if err = storage.Close(); err != nil {
		t.Fatalf("fail storage: %v", err)
	}
	wantLocation := func(name string, err error) {
		t.Helper()
		var refusal *store.DisplayOverrideLocationScopeError
		if !errors.As(err, &refusal) || refusal.LocationName != location ||
			!errors.Is(err, ErrScopeDenied) {
			t.Fatalf("%s = %v, want the refusal for Location %s", name, err, location)
		}
	}
	input := PriorityInput{
		EventID: event.ID, Target: Target{Type: store.DisplayOverrideTargetLane, ID: talks},
		Text: "Evacuate using marked exits",
	}
	preview, err := service.PreviewEmergencyAlert(t.Context(), producer, input)
	if err != nil || !preview.Nondurable {
		t.Fatalf("Producer degraded preview = %+v, %v", preview, err)
	}
	_, err = service.PreviewEmergencyAlert(t.Context(), partial, input)
	wantLocation("degraded preview", err)
	_, err = service.PreviewEmergencyAlert(t.Context(), outsider, input)
	var refusal *store.DisplayOverrideLocationScopeError
	if !errors.Is(err, ErrScopeDenied) || errors.As(err, &refusal) {
		t.Fatalf("degraded preview without the target Lane = %v, want the plain refusal", err)
	}

	input.PreviewFingerprint = preview.ConfirmationFingerprint
	input.Confirmed, input.ConfirmationMethod = true, "Keyboard"
	refused := input
	refused.CommandID = "degraded-lane-refused"
	_, err = service.ActivateEmergencyAlert(t.Context(), partial, refused)
	wantLocation("degraded activation", err)
	input.CommandID = "degraded-lane-activate"
	activated, err := service.ActivateEmergencyAlert(t.Context(), producer, input)
	if err != nil || !activated.Nondurable {
		t.Fatalf("Producer degraded activation = %+v, %v", activated, err)
	}
	_, err = service.Clear(t.Context(), partial, ClearInput{
		EventID: event.ID, OverrideID: activated.ID, ExpectedRevision: activated.Revision,
		CommandID: "degraded-lane-clear-refused", Confirmed: true, ConfirmationMethod: "Keyboard",
	})
	wantLocation("degraded Clear", err)

	recoveredStorage, err := store.Open(hostContext, dataDir)
	if err != nil {
		t.Fatalf("reopen storage: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := recoveredStorage.Close(); closeErr != nil {
			t.Errorf("close recovered storage: %v", closeErr)
		}
	})
	service.storage = recoveredStorage
	if recovered, recoverErr := service.Recover(t.Context()); !recovered || recoverErr != nil {
		t.Fatalf("recover = %t, %v", recovered, recoverErr)
	}
	for _, commandID := range []string{"degraded-lane-refused", "degraded-lane-clear-refused"} {
		rejection := recoveredRejection(t, filepath.Join(dataDir, "beamers.db"), commandID)
		if rejection == nil || rejection.Code != "override_scope_denied" ||
			!strings.Contains(rejection.Message, `Location "`+location+`"`) {
			t.Errorf("recovered receipt %s = %+v, want the refusal for Location %s", commandID, rejection, location)
		}
	}
}

// recoveredRejection returns the rejection that the Command Receipt of
// commandID records, or nil when it records a success.
func recoveredRejection(t *testing.T, path, commandID string) *store.CommandRejection {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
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
