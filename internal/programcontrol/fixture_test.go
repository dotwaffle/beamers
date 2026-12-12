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
	"github.com/dotwaffle/beamers/internal/store"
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

// newService starts one Program control service over the store, as one
// process start does.
func (fixture programFixture) newService(t *testing.T) *programcontrol.Service {
	t.Helper()
	publications, err := results.New(fixture.storage, fixture.now)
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
