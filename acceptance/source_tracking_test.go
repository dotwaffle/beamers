package acceptance_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// moduleRoot is the repository root, relative to this package directory,
// where go test runs the acceptance tests.
const moduleRoot = ".."

// untrackedOutputs are the ignored output directories at the module root.
// Browser reports and release builds write there, and no source is in them.
var untrackedOutputs = map[string]bool{
	filepath.Join(moduleRoot, "artifacts"): true,
	filepath.Join(moduleRoot, "bin"):       true,
	filepath.Join(moduleRoot, "dist"):      true,
}

var trackSources = sync.OnceValue(func() error {
	return filepath.WalkDir(moduleRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		hidden := path != moduleRoot && strings.HasPrefix(entry.Name(), ".")
		if entry.IsDir() && (hidden || untrackedOutputs[path]) {
			return filepath.SkipDir
		}
		if hidden || entry.IsDir() {
			return nil
		}
		_, err = os.Stat(path)
		return err
	})
})

// trackModuleSources makes the Go test cache depend on the files of the
// module.
//
// The acceptance tests run a beamers binary that go build makes in a child
// process. The test cache does not see the files that the child process
// reads, so a change to the server alone would replay a cached result. The
// cache records each directory that this walk reads and each file that it
// stats, and it runs the tests again when one of them changes.
//
// The cache compares the size, mode, and modification time of a file, not
// its content. It does not see a file outside the module, a file under a
// hidden directory, or an edit made while the tests run. Use -count=1 for a
// result that must not come from the cache.
//
// Call it from inside a test. TestMain runs before the test log starts, so
// a walk there records nothing.
func trackModuleSources(t *testing.T) {
	t.Helper()
	if err := trackSources(); err != nil {
		t.Fatalf("track module sources: %v", err)
	}
}
