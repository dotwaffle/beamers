package store

import (
	"io/fs"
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
