package store

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Before the first version-one release the committed history holds only
// 0001_baseline.sql (ADR 0034). A migration is then the transition from a
// committed schema prefix to the newest committed schema. A database at the
// current schema has an empty plan, and no other known prefix is managed.

// rewriteUpgradeFixture opens the database of an initialized installation
// and runs each statement on it, outside the store contract.
func rewriteUpgradeFixture(t *testing.T, dataDir string, statements ...string) {
	t.Helper()
	ctx := hostMaintenanceContext(t.Context())
	database, err := openDatabase(ctx, filepath.Join(dataDir, databaseFilename))
	if err != nil {
		t.Fatalf("open fixture database: %v", err)
	}
	for _, statement := range statements {
		if _, err = database.ExecContext(ctx, statement); err != nil {
			_ = database.Close()
			t.Fatalf("rewrite fixture database with %q: %v", statement, err)
		}
	}
	if err = database.Close(); err != nil {
		t.Fatalf("close fixture database: %v", err)
	}
}

func initializeUpgradeFixture(t *testing.T) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := Initialize(hostMaintenanceContext(t.Context()), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	return dataDir
}

// TestPlanMigrationsOnCurrentSchemaHasNoSteps guards what a migration is
// before version one: the baseline database plans no step, and its plan
// keeps the data-preserving classification and the current schema range.
func TestPlanMigrationsOnCurrentSchemaHasNoSteps(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeFixture(t)
	plan, err := PlanMigrations(
		hostMaintenanceContext(t.Context()),
		filepath.Join(dataDir, databaseFilename),
	)
	if err != nil {
		t.Fatalf("plan migrations of the current schema: %v", err)
	}
	current, err := CurrentSchemaVersion()
	if err != nil {
		t.Fatalf("read current schema version: %v", err)
	}
	if plan.FromVersion != current || plan.ToVersion != current ||
		plan.Safety != MigrationNonDestructive ||
		plan.MinimumReaderSchemaVersion != current ||
		plan.MinimumWriterSchemaVersion != current ||
		len(plan.Migrations) != 0 {
		t.Fatalf("plan of the current schema = %+v, want an empty plan at version %d", plan, current)
	}
}

// TestOpenMigrationSourceRefusesCurrentSchema guards that the upgrade
// source refuses a database that needs no migration, and that the refusal
// releases the installation lock.
func TestOpenMigrationSourceRefusesCurrentSchema(t *testing.T) {
	t.Parallel()
	ctx := hostMaintenanceContext(t.Context())
	dataDir := initializeUpgradeFixture(t)
	source, _, err := OpenMigrationSource(ctx, dataDir)
	if !errors.Is(err, ErrNoMigration) {
		if source != nil {
			_ = source.Close()
		}
		t.Fatalf("open migration source of the current schema: error = %v, want %v", err, ErrNoMigration)
	}
	installation, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("open the installation after the refusal: %v", err)
	}
	if err = installation.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
}

// TestPlanMigrationsRefusesUnmanagedSchemas guards each refusal of the
// migration plan for a database that this binary cannot upgrade.
func TestPlanMigrationsRefusesUnmanagedSchemas(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		statements []string
		want       string
	}{
		{
			name: "predates managed upgrades",
			statements: []string{
				"DELETE FROM beamers_schema_migrations",
				"PRAGMA user_version = 0",
			},
			want: "predates managed upgrades",
		},
		{
			name: "newer schema",
			statements: []string{
				"INSERT INTO beamers_schema_migrations " +
					"(version, name, checksum, safety, minimum_reader_schema_version, " +
					"minimum_writer_schema_version, applied_at) " +
					"VALUES (2, 'future_addition', printf('%064d', 1), " +
					"'NonDestructive', 1, 1, CURRENT_TIMESTAMP)",
				"PRAGMA user_version = 2",
			},
			want: "newer than this executable",
		},
		{
			name:       "schema version without a migration record",
			statements: []string{"PRAGMA user_version = 2"},
			want:       "does not match 1 migration records",
		},
		{
			name: "history with a gap",
			statements: []string{
				"INSERT INTO beamers_schema_migrations " +
					"(version, name, checksum, safety, minimum_reader_schema_version, " +
					"minimum_writer_schema_version, applied_at) " +
					"VALUES (3, 'future_addition', printf('%064d', 1), " +
					"'NonDestructive', 1, 1, CURRENT_TIMESTAMP)",
				"PRAGMA user_version = 3",
			},
			want: "migration history is not contiguous",
		},
		{
			name:       "foreign application",
			statements: []string{"PRAGMA application_id = 1"},
			want:       "unknown application identifier",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dataDir := initializeUpgradeFixture(t)
			rewriteUpgradeFixture(t, dataDir, test.statements...)
			_, err := PlanMigrations(
				hostMaintenanceContext(t.Context()),
				filepath.Join(dataDir, databaseFilename),
			)
			if !errors.Is(err, ErrUnsupportedSchema) ||
				!strings.Contains(err.Error(), test.want) {
				t.Fatalf("plan migrations: error = %v, want %v with %q", err, ErrUnsupportedSchema, test.want)
			}
		})
	}
}

// TestMigrateSnapshotRequiresTheExactPreview guards that a staged
// migration applies only the plan that the Administrator previewed, and
// that the empty plan of the current schema changes nothing.
func TestMigrateSnapshotRequiresTheExactPreview(t *testing.T) {
	t.Parallel()
	ctx := hostMaintenanceContext(t.Context())
	dataDir := initializeUpgradeFixture(t)
	databasePath := filepath.Join(dataDir, databaseFilename)
	plan, err := PlanMigrations(ctx, databasePath)
	if err != nil {
		t.Fatalf("plan migrations: %v", err)
	}
	if err = MigrateSnapshot(ctx, databasePath, plan); err != nil {
		t.Fatalf("migrate with the exact empty plan: %v", err)
	}
	changed := plan
	changed.FromVersion = 0
	changed.Migrations = []MigrationStep{{
		Version: 1, Name: "baseline", Safety: MigrationUnclassified,
		MinimumReaderSchemaVersion: 1, MinimumWriterSchemaVersion: 1,
	}}
	err = MigrateSnapshot(ctx, databasePath, changed)
	if err == nil || !strings.Contains(err.Error(), "no longer matches its preview") {
		t.Fatalf("migrate with a changed plan: error = %v, want a preview mismatch", err)
	}
	after, err := PlanMigrations(ctx, databasePath)
	if err != nil {
		t.Fatalf("plan migrations after the refusal: %v", err)
	}
	if after.FromVersion != plan.FromVersion || len(after.Migrations) != 0 {
		t.Fatalf("plan after the refusal = %+v, want %+v", after, plan)
	}
}

// TestUpgradeBlockersReportEachLiveState guards each persisted live state
// that blocks a migration by default (ADR 0047), and the Emergency Alert
// states that do not.
func TestUpgradeBlockersReportEachLiveState(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name string
		// insert writes the fixture rows. It gets the event ID.
		insert string
		args   func(eventID int) []any
		want   []string
	}{
		{name: "no live state", want: nil},
		{
			name:   "Live Session",
			insert: "INSERT INTO sessions (event_id, created_at, lifecycle) VALUES (?, ?, 'Live')",
			args:   func(eventID int) []any { return []any{eventID, now} },
			want:   []string{"Live Session"},
		},
		{
			name:   "Competition presentation Upcoming",
			insert: "INSERT INTO sessions (event_id, created_at, program_output_kind) VALUES (?, ?, 'Upcoming')",
			args:   func(eventID int) []any { return []any{eventID, now} },
			want:   []string{"Competition presentation"},
		},
		{
			name:   "Competition presentation Starting",
			insert: "INSERT INTO sessions (event_id, created_at, program_output_kind) VALUES (?, ?, 'Starting')",
			args:   func(eventID int) []any { return []any{eventID, now} },
			want:   []string{"Competition presentation"},
		},
		{
			name:   "Competition presentation Entry",
			insert: "INSERT INTO sessions (event_id, created_at, program_output_kind) VALUES (?, ?, 'Entry')",
			args:   func(eventID int) []any { return []any{eventID, now} },
			want:   []string{"Competition presentation"},
		},
		{
			name:   "Competition presentation Ending",
			insert: "INSERT INTO sessions (event_id, created_at, program_output_kind) VALUES (?, ?, 'Ending')",
			args:   func(eventID int) []any { return []any{eventID, now} },
			want:   []string{"Competition presentation"},
		},
		{
			name:   "Program on standby",
			insert: "INSERT INTO sessions (event_id, created_at, program_output_kind) VALUES (?, ?, 'Standby')",
			args:   func(eventID int) []any { return []any{eventID, now} },
			want:   nil,
		},
		{
			name: "Result Reveal",
			insert: "INSERT INTO sessions (event_id, created_at, program_output_result) " +
				"VALUES (?, ?, '{\"status\":\"Revealing\"}')",
			args: func(eventID int) []any { return []any{eventID, now} },
			want: []string{"Result Reveal"},
		},
		{
			name:   "Emergency Alert until cleared",
			insert: emergencyAlertFixture,
			args:   func(eventID int) []any { return []any{eventID, now, "EmergencyAlert", true, nil, nil} },
			want:   []string{"Emergency Alert"},
		},
		{
			name:   "Emergency Alert that has not expired",
			insert: emergencyAlertFixture,
			args: func(eventID int) []any {
				return []any{eventID, now, "EmergencyAlert", false, now.Add(time.Hour), nil}
			},
			want: []string{"Emergency Alert"},
		},
		{
			name:   "expired Emergency Alert",
			insert: emergencyAlertFixture,
			args: func(eventID int) []any {
				return []any{eventID, now, "EmergencyAlert", false, now.Add(-time.Hour), nil}
			},
			want: nil,
		},
		{
			name:   "cleared Emergency Alert",
			insert: emergencyAlertFixture,
			args: func(eventID int) []any {
				return []any{eventID, now, "EmergencyAlert", true, nil, now.Add(-time.Minute)}
			},
			want: nil,
		},
		{
			name:   "Urgent Notice",
			insert: emergencyAlertFixture,
			args:   func(eventID int) []any { return []any{eventID, now, "UrgentNotice", true, nil, nil} },
			want:   nil,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			installation := openEventTestInstallation(t)
			ctx := hostMaintenanceContext(t.Context())
			if test.insert != "" {
				event := createSchemaTestEvent(t, installation.client)
				if _, err := installation.database.ExecContext(
					ctx, test.insert, test.args(event.ID)...,
				); err != nil {
					t.Fatalf("insert live state fixture: %v", err)
				}
			}
			blockers, err := installation.UpgradeBlockers(ctx, now)
			if err != nil {
				t.Fatalf("inspect upgrade blockers: %v", err)
			}
			if !slices.Equal(blockers, test.want) {
				t.Fatalf("upgrade blockers = %q, want %q", blockers, test.want)
			}
		})
	}
}

const emergencyAlertFixture = "INSERT INTO display_overrides " +
	"(target_group_key, text, created_by_account_id, event_id, created_at, " +
	"kind, until_cleared, expires_at, cleared_at) " +
	"VALUES ('all', 'Leave the hall', 1, ?, ?, ?, ?, ?, ?)"

// TestUpgradeAuditRequiresAnActor guards that the storage upgrade Audit
// Entry names an Account or host authority.
func TestUpgradeAuditRequiresAnActor(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	err := installation.RecordUpgradeAudit(hostMaintenanceContext(t.Context()), UpgradeAudit{
		FromVersion: 1, ToVersion: 2, BackupPath: "/backups/backup.zip",
	})
	if err == nil || !strings.Contains(err.Error(), "upgrade Audit actor is required") {
		t.Fatalf("record upgrade Audit Entry without an actor: error = %v", err)
	}
}
