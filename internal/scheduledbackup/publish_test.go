package scheduledbackup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestRunFailsWhenTheBackupDirectoryChangesDuringTheRun proves step 7: a
// directory that another directory replaced at the configured path after
// step 1 fails the run, and the run writes nothing at the new path.
func TestRunFailsWhenTheBackupDirectoryChangesDuringTheRun(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	moved := fixture.target.Dir + ".moved"
	fixture.hooks.Point = func(_ context.Context, point string) error {
		if point != PointPublish {
			return nil
		}
		if err := os.Rename(fixture.target.Dir, moved); err != nil {
			return err
		}
		return os.Mkdir(fixture.target.Dir, 0o700)
	}
	scheduler := fixture.scheduler(t)
	attempt := fixture.runNow(t, scheduler)
	if attempt.Result != ResultFailed || attempt.ReasonClass != ClassDirectoryChanged {
		t.Fatalf("attempt = %+v", attempt)
	}
	if names := fixture.archives(t); len(names) != 0 {
		t.Fatalf("the run wrote at the new path: %v", names)
	}
	if status := scheduler.Status(); status.LastConfirmed != nil {
		t.Fatalf("a run in a changed directory is reported durable: %+v", status.LastConfirmed)
	}
}

// TestRunNeverReplacesAnExistingName proves step 7: publication fails when
// the final name exists, and the existing file stays as it was.
func TestRunNeverReplacesAnExistingName(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	owner, err := loadOrCreateOwner(fixture.target.DataDir, fixture.hooks.Random, nil)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	name := archiveName(owner, testStart)
	path := filepath.Join(fixture.target.Dir, name)
	if err = os.WriteFile(path, []byte("an earlier file"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	scheduler := fixture.scheduler(t)
	attempt := fixture.runNow(t, scheduler)
	if attempt.Result != ResultFailed || attempt.ReasonClass != ClassDestination {
		t.Fatalf("attempt = %+v", attempt)
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "an earlier file" {
		t.Fatalf("the existing name changed: %q, %v", content, err)
	}
	if names := fixture.archives(t); !slices.Equal(names, []string{name}) {
		t.Fatalf("Backup directory = %v", names)
	}
}
