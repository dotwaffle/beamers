package programcontrol_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// programFixture is one Competition Program Channel with one Included Entry
// over a real store.
type programFixture struct {
	storage   *store.SQLite
	dataDir   string
	producer  auth.Account
	eventID   int
	sessionID int
	entryID   int
	now       func() time.Time
}

func openProgramFixture(t *testing.T) programFixture {
	t.Helper()
	dataDir := t.TempDir()
	storage, producer, eventID := openProgramAuthorizationTestIn(t, dataDir)
	sessionID, _ := publishProgramCompetition(t, storage, producer, eventID)
	now := func() time.Time { return time.Date(2026, 8, 21, 12, 5, 0, 0, time.UTC) }
	// The Entry is created before the submission deadline.
	beforeDeadline := func() time.Time { return time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC) }
	entries, err := competition.New(storage, beforeDeadline, nil, nil)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}
	if _, err = entries.ConfigureReadiness(t.Context(), producer, competition.ConfigureReadinessInput{
		EventID: eventID, SessionID: sessionID, CommandID: "configure-program-readiness",
	}); err != nil {
		t.Fatalf("configure Competition readiness: %v", err)
	}
	entry, err := entries.CreateEntry(t.Context(), producer, competition.CreateEntryInput{
		EventID: eventID, SessionID: sessionID, CommandID: "create-program-entry", Name: "Aurora",
	})
	if err != nil {
		t.Fatalf("create Entry: %v", err)
	}
	return programFixture{
		storage: storage, dataDir: dataDir, producer: producer, eventID: eventID,
		sessionID: sessionID, entryID: entry.ID, now: now,
	}
}

// reopen closes the store and opens it again from the data directory, as a
// process restart does. The caller must use the new store only.
func (fixture programFixture) reopen(t *testing.T) *store.SQLite {
	t.Helper()
	if err := fixture.storage.Close(); err != nil {
		t.Fatalf("close Program storage: %v", err)
	}
	storage, err := store.Open(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), fixture.dataDir)
	if err != nil {
		t.Fatalf("open Program storage again: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			t.Errorf("close reopened Program storage: %v", closeErr)
		}
	})
	return storage
}

// newService starts one Program control service over the store, as one
// process start does.
func (fixture programFixture) newService(t *testing.T) *programcontrol.Service {
	t.Helper()
	publications, err := results.New(fixture.storage, fixture.now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	service, err := programcontrol.New(fixture.storage, publications, fixture.now, nil, nil, nil)
	if err != nil {
		t.Fatalf("create Program control: %v", err)
	}
	return service
}

func (fixture programFixture) activate(t *testing.T) {
	t.Helper()
	service, err := activation.New(fixture.storage, fixture.now, nil, nil)
	if err != nil {
		t.Fatalf("create Activation service: %v", err)
	}
	preflight, err := service.Preflight(t.Context(), fixture.producer, fixture.eventID)
	if err != nil {
		t.Fatalf("preflight Program Event: %v", err)
	}
	if _, err = service.Activate(t.Context(), fixture.producer, activation.ActivateInput{
		EventID: fixture.eventID, CommandID: "activate-program-event",
		Confirmation: preflight.Confirmation,
	}); err != nil {
		t.Fatalf("activate Program Event: %v", err)
	}
}

// start starts the Competition, so its Entry Order locks at the first Entry
// Take.
func (fixture programFixture) start(t *testing.T) {
	t.Helper()
	publications, err := results.New(fixture.storage, fixture.now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	service, err := sessioncontrol.New(fixture.storage, publications, fixture.now, nil, nil)
	if err != nil {
		t.Fatalf("create Session control: %v", err)
	}
	if _, err = service.Start(t.Context(), fixture.producer, sessioncontrol.StartInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID, CommandID: "start-program-competition",
	}); err != nil {
		t.Fatalf("start Competition: %v", err)
	}
}

func (fixture programFixture) entryOrderFingerprint(t *testing.T) string {
	t.Helper()
	_, fingerprint, err := fixture.storage.LoadCompetitionEntryOrder(
		fixture.producer.Context(t.Context()), fixture.eventID, fixture.sessionID,
	)
	if err != nil {
		t.Fatalf("load Entry Order: %v", err)
	}
	return fingerprint
}

func (fixture programFixture) claim(
	t *testing.T,
	service *programcontrol.Service,
	commandID string,
) programcontrol.State {
	t.Helper()
	state, err := service.Current(t.Context(), fixture.producer, fixture.eventID, fixture.sessionID)
	if err != nil {
		t.Fatalf("read Program control: %v", err)
	}
	state, err = service.Control(t.Context(), fixture.producer, fixture.claimInput(state, commandID))
	if err != nil {
		t.Fatalf("claim Program Channel: %v", err)
	}
	return state
}

func (fixture programFixture) entryItem(t *testing.T, state programcontrol.State) programcontrol.Item {
	t.Helper()
	for _, item := range state.Channel.Items {
		if item.Kind == programcontrol.ItemEntry && item.EntryID == fixture.entryID && !item.Retry {
			return item
		}
	}
	t.Fatalf("Program Channel has no Entry item: %+v", state.Channel.Items)
	return programcontrol.Item{}
}

func (fixture programFixture) claimInput(state programcontrol.State, commandID string) programcontrol.ControlInput {
	return programcontrol.ControlInput{
		EventID: fixture.eventID, SessionID: fixture.sessionID,
		Action: programcontrol.ControlClaim, CommandID: commandID,
		ExpectedRevision: state.ControlRevision,
	}
}

// retypeSession makes the Session another type in the store, so its Program
// Channel no longer loads.
func (fixture programFixture) retypeSession(t *testing.T) {
	t.Helper()
	database, err := sql.Open(
		"sqlite",
		"file:"+filepath.Join(fixture.dataDir, "beamers.db")+"?mode=rw&_pragma=busy_timeout(5000)",
	)
	if err != nil {
		t.Fatalf("open raw SQLite database: %v", err)
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close raw SQLite database: %v", closeErr)
		}
	}()
	if _, err = database.ExecContext(
		t.Context(),
		`UPDATE session_published_versions SET type = 'Presentation' WHERE session_id = ?`,
		fixture.sessionID,
	); err != nil {
		t.Fatalf("retype Program Session: %v", err)
	}
}
