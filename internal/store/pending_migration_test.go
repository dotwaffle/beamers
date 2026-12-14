package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// These tests add a pending migration 0002 to the committed set with
// migrationsWith. The installation is initialized before the swap, so its
// database is at the committed schema and 0002 is pending.

const pendingMigrationFile = "0002_upgrade_fixture.sql"

const createFixtureTable = "CREATE TABLE upgrade_fixtures (id integer NOT NULL PRIMARY KEY);\n"

// initializePendingFixture initializes an installation at the committed
// schema with one Event, and returns a migration source in which sql is the
// pending migration 0002.
func initializePendingFixture(t *testing.T, sql string) (files fs.FS, dataDir, databasePath string) {
	t.Helper()
	dataDir = initializeUpgradeFixture(t)
	rewriteUpgradeFixture(t, dataDir,
		"INSERT INTO events (name, planned_start_date, planned_end_date, "+
			"timezone, event_locale, event_day_boundary, created_at) "+
			"VALUES ('Before the upgrade', '2026-08-21', '2026-08-23', "+
			"'Europe/Berlin', 'de-DE', '06:00', CURRENT_TIMESTAMP)",
	)
	files = migrationsWith(t, map[string]string{pendingMigrationFile: sql})
	return files, dataDir, filepath.Join(dataDir, databaseFilename)
}

// queryFixtureInt returns one integer that query reads from the database.
func queryFixtureInt(t *testing.T, databasePath, query string) int {
	t.Helper()
	ctx := hostMaintenanceContext(t.Context())
	database, err := openValidationDatabase(ctx, databasePath)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	var found int
	err = database.QueryRowContext(ctx, query).Scan(&found)
	if closeErr := database.Close(); closeErr != nil {
		t.Fatalf("close database: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return found
}

const fixtureTableExists = "SELECT COUNT(*) FROM sqlite_schema " +
	"WHERE type = 'table' AND name = 'upgrade_fixtures'"

// TestPlanMigrationsPlansAPendingStep guards the plan of an installation
// one committed step behind, the migration source that exposes its older
// schema, and the refusal of a normal open to migrate it implicitly.
func TestPlanMigrationsPlansAPendingStep(t *testing.T) {
	t.Parallel()
	ctx := hostMaintenanceContext(t.Context())
	files, dataDir, databasePath := initializePendingFixture(t, createFixtureTable)
	plan, err := planMigrations(ctx, files, databasePath)
	if err != nil {
		t.Fatalf("plan pending migration: %v", err)
	}
	want := MigrationPlan{
		FromVersion: 1, ToVersion: 2, Safety: MigrationUnclassified,
		MinimumReaderSchemaVersion: 2, MinimumWriterSchemaVersion: 2,
		Migrations: []MigrationStep{{
			Version: 2, Name: "upgrade_fixture",
			Checksum: fmt.Sprintf("%x", sha256.Sum256([]byte(createFixtureTable))),
			Safety:   MigrationUnclassified, MinimumReaderSchemaVersion: 2,
			MinimumWriterSchemaVersion: 2,
			Consequence:                "migration has no matching committed safety attestation",
		}},
	}
	if !reflect.DeepEqual(plan, want) {
		t.Fatalf("pending plan = %+v, want %+v", plan, want)
	}

	source, sourcePlan, err := openMigrationSource(ctx, files, dataDir)
	if err != nil {
		t.Fatalf("open migration source: %v", err)
	}
	blockers, blockersErr := source.UpgradeBlockers(ctx, time.Now())
	schemaVersion := source.SchemaVersion()
	if closeErr := source.Close(); closeErr != nil {
		t.Fatalf("close migration source: %v", closeErr)
	}
	if !reflect.DeepEqual(sourcePlan, want) {
		t.Errorf("migration source plan = %+v, want %+v", sourcePlan, want)
	}
	if schemaVersion != 1 {
		t.Errorf("migration source schema = %d, want 1", schemaVersion)
	}
	if blockersErr != nil || len(blockers) != 0 {
		t.Errorf("upgrade blockers of the older schema = %q, %v; want none", blockers, blockersErr)
	}

	installation, err := open(ctx, files, dataDir, nil, nil)
	if err != nil {
		t.Fatalf("open installation one step behind: %v", err)
	}
	startupErr := installation.StartupError()
	if closeErr := installation.Close(); closeErr != nil {
		t.Fatalf("close installation: %v", closeErr)
	}
	if !errors.Is(startupErr, ErrUnsupportedSchema) ||
		!strings.Contains(startupErr.Error(), "schema version 1 is not current") {
		t.Fatalf("open one step behind: startup error = %v, want a schema that is not current", startupErr)
	}
	if got := queryFixtureInt(t, databasePath, "PRAGMA user_version"); got != 1 {
		t.Fatalf("schema version after the refused open = %d, want 1", got)
	}
}

// TestMigrateSnapshotAppliesAPendingStep guards that a staged migration
// runs the SQL of the step, records it, keeps the data, and leaves a
// database that a normal open accepts at the new schema.
func TestMigrateSnapshotAppliesAPendingStep(t *testing.T) {
	t.Parallel()
	ctx := hostMaintenanceContext(t.Context())
	files, dataDir, databasePath := initializePendingFixture(t, createFixtureTable)
	plan, err := planMigrations(ctx, files, databasePath)
	if err != nil {
		t.Fatalf("plan pending migration: %v", err)
	}
	if err = migrateSnapshot(ctx, files, databasePath, plan); err != nil {
		t.Fatalf("migrate pending step: %v", err)
	}
	after, err := planMigrations(ctx, files, databasePath)
	if err != nil {
		t.Fatalf("plan after the migration: %v", err)
	}
	if after.FromVersion != 2 || after.ToVersion != 2 || len(after.Migrations) != 0 {
		t.Errorf("plan after the migration = %+v, want an empty plan at version 2", after)
	}
	if got := queryFixtureInt(t, databasePath, fixtureTableExists); got != 1 {
		t.Errorf("tables made by the step = %d, want 1", got)
	}
	if got := queryFixtureInt(t, databasePath,
		"SELECT COUNT(*) FROM beamers_schema_migrations WHERE version = 2 AND "+
			"name = 'upgrade_fixture' AND safety = 'Unclassified' AND "+
			"minimum_reader_schema_version = 2 AND minimum_writer_schema_version = 2",
	); got != 1 {
		t.Errorf("records of the step = %d, want 1", got)
	}
	if got := queryFixtureInt(t, databasePath, "SELECT COUNT(*) FROM events"); got != 1 {
		t.Errorf("Events after the migration = %d, want 1", got)
	}

	installation, err := open(ctx, files, dataDir, nil, nil)
	if err != nil {
		t.Fatalf("open migrated installation: %v", err)
	}
	err = errors.Join(installation.StartupError(), installation.Ready(ctx))
	schemaVersion := installation.SchemaVersion()
	if closeErr := installation.Close(); closeErr != nil {
		t.Fatalf("close migrated installation: %v", closeErr)
	}
	if err != nil || schemaVersion != 2 {
		t.Fatalf("migrated installation = schema %d, %v; want ready at 2", schemaVersion, err)
	}
}

// TestMigrateSnapshotRollsBackAFailedStep guards that a step whose SQL
// fails part of the way leaves the snapshot as it was: the statements of
// the step before the failure are rolled back, and no record or schema
// version changes.
func TestMigrateSnapshotRollsBackAFailedStep(t *testing.T) {
	t.Parallel()
	ctx := hostMaintenanceContext(t.Context())
	files, _, databasePath := initializePendingFixture(t,
		createFixtureTable+"INSERT INTO missing_upgrade_fixtures VALUES (1);\n",
	)
	plan, err := planMigrations(ctx, files, databasePath)
	if err != nil {
		t.Fatalf("plan pending migration: %v", err)
	}
	err = migrateSnapshot(ctx, files, databasePath, plan)
	if err == nil || !strings.Contains(err.Error(), "apply migration 0002_upgrade_fixture") {
		t.Fatalf("migrate failing step: error = %v", err)
	}
	after, err := planMigrations(ctx, files, databasePath)
	if err != nil {
		t.Fatalf("plan after the failed migration: %v", err)
	}
	if !reflect.DeepEqual(after, plan) {
		t.Errorf("plan after the failed migration = %+v, want %+v", after, plan)
	}
	if got := queryFixtureInt(t, databasePath, fixtureTableExists); got != 0 {
		t.Errorf("tables kept from the failed step = %d, want 0", got)
	}
	if got := queryFixtureInt(t, databasePath, "PRAGMA user_version"); got != 1 {
		t.Errorf("schema version after the failed migration = %d, want 1", got)
	}
}

// TestMigrateSnapshotValidatesTheMigratedSnapshot guards that a step that
// runs but leaves storage that a normal open would refuse fails the staged
// migration.
func TestMigrateSnapshotValidatesTheMigratedSnapshot(t *testing.T) {
	t.Parallel()
	ctx := hostMaintenanceContext(t.Context())
	files, _, databasePath := initializePendingFixture(t, "DELETE FROM installations;\n")
	plan, err := planMigrations(ctx, files, databasePath)
	if err != nil {
		t.Fatalf("plan pending migration: %v", err)
	}
	err = migrateSnapshot(ctx, files, databasePath, plan)
	if !errors.Is(err, ErrUnsupportedSchema) ||
		!strings.Contains(err.Error(), "found 0 installation identity records") {
		t.Fatalf("migrate invalidating step: error = %v, want a validation failure", err)
	}
}

// TestOpenDefaultsToTheEmbeddedMigrations guards that the public entry
// points use the migrations embedded in the binary: an installation that
// Initialize made opens ready at the schema of every embedded file, and
// plans no step.
func TestOpenDefaultsToTheEmbeddedMigrations(t *testing.T) {
	t.Parallel()
	ctx := hostMaintenanceContext(t.Context())
	embedded, err := fs.Glob(committedMigrationFiles, "migrations/*.sql")
	if err != nil || len(embedded) == 0 {
		t.Fatalf("list embedded migrations: %v, %d files", err, len(embedded))
	}
	dataDir := initializeUpgradeFixture(t)
	installation, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	err = errors.Join(installation.StartupError(), installation.Ready(ctx))
	schemaVersion := installation.SchemaVersion()
	if closeErr := installation.Close(); closeErr != nil {
		t.Fatalf("close installation: %v", closeErr)
	}
	if err != nil || schemaVersion != len(embedded) {
		t.Fatalf("opened installation = schema %d, %v; want ready at %d", schemaVersion, err, len(embedded))
	}
	plan, err := PlanMigrations(ctx, filepath.Join(dataDir, databaseFilename))
	if err != nil || plan.ToVersion != len(embedded) || len(plan.Migrations) != 0 {
		t.Fatalf("default plan = %+v, %v; want an empty plan at %d", plan, err, len(embedded))
	}
}
