package store

import (
	"io/fs"
	"maps"
	"testing"
	"testing/fstest"
)

// migrationsWith returns the committed migrations plus pending, a map from
// file name to SQL. A test passes it to the unexported migrate functions;
// no global changes, so the test can run in parallel.
func migrationsWith(t *testing.T, pending map[string]string) fs.FS {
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
	return files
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
