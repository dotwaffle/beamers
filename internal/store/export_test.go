package store

import (
	"io/fs"
	"maps"
	"testing"
	"testing/fstest"
)

// useMigrations replaces the migrations of the binary with the committed
// set plus pending, a map from file name to SQL, until the test ends. A
// test that calls it must not run in parallel.
func useMigrations(t *testing.T, pending map[string]string) {
	t.Helper()
	files := fstest.MapFS{}
	committed, err := fs.ReadDir(committedMigrationFiles, "migrations")
	if err != nil {
		t.Fatalf("list committed migrations: %v", err)
	}
	for _, entry := range committed {
		contents, readErr := fs.ReadFile(committedMigrationFiles, "migrations/"+entry.Name())
		if readErr != nil {
			t.Fatalf("read committed migration %s: %v", entry.Name(), readErr)
		}
		files["migrations/"+entry.Name()] = &fstest.MapFile{Data: contents}
	}
	for name, sql := range pending {
		files["migrations/"+name] = &fstest.MapFile{Data: []byte(sql)}
	}
	previous := migrationFiles
	migrationFiles = files
	t.Cleanup(func() {
		migrationFiles = previous
	})
}

// setStageStateFault sets the derivation fault seam until the test ends. A
// test that calls it must not run in parallel.
func setStageStateFault(t *testing.T, fault func(sessionID int) error) {
	t.Helper()
	previous := stageStateFault
	stageStateFault = fault
	t.Cleanup(func() { stageStateFault = previous })
}

// NarrowDeclarationForTest declares each named entrypoint for the command
// replay System Actor only, until the test ends. A test that calls it must
// not run in parallel.
func NarrowDeclarationForTest(t *testing.T, keys ...string) {
	t.Helper()
	previous := make(map[string][]entrypointActor, len(keys))
	for _, key := range keys {
		declared, found := entrypointDeclarations[key]
		if !found {
			t.Fatalf("no declaration for %s", key)
		}
		previous[key] = declared
	}
	t.Cleanup(func() { maps.Copy(entrypointDeclarations, previous) })
	for _, key := range keys {
		entrypointDeclarations[key] = []entrypointActor{actorCommandReplay}
	}
}
