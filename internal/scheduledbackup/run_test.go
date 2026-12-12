package scheduledbackup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/store"
)

// TestRunPublishesAVerifiedArchive proves the steps of a run: the owner,
// the archive name, the Manifest time, the state record, and the removal
// of the staging and the partial file.
func TestRunPublishesAVerifiedArchive(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	scheduler := fixture.scheduler(t)
	attempt := fixture.runNow(t, scheduler)
	if attempt.Result != ResultSucceeded {
		t.Fatalf("run attempt = %+v", attempt)
	}
	owner, err := loadOrCreateOwner(fixture.target.DataDir, nil, nil)
	if err != nil {
		t.Fatalf("read owner: %v", err)
	}
	want := archiveName(owner, testStart)
	if names := fixture.archives(t); !slices.Equal(names, []string{want}) {
		t.Fatalf("Backup directory = %v, want %s", names, want)
	}
	archive, err := os.Open(filepath.Join(fixture.target.Dir, want))
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer func() { _ = archive.Close() }()
	info, err := archive.Stat()
	if err != nil {
		t.Fatalf("inspect archive: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode = %v, want 0600", info.Mode().Perm())
	}
	manifest, err := backup.VerifyReader(t.Context(), archive, info.Size())
	if err != nil {
		t.Fatalf("verify archive: %v", err)
	}
	if manifest.Mode != backup.FullFidelity || !manifest.CreatedAt.Equal(testStart) {
		t.Fatalf("Manifest mode %s, created %s", manifest.Mode, manifest.CreatedAt)
	}
	state, found, err := readRecord(fixture.target.DataDir)
	if err != nil || !found {
		t.Fatalf("read state: %v, found %t", err, found)
	}
	if state.Owner != owner || state.Last == nil || state.Last.Name != want || len(state.Confirmed) != 1 {
		t.Fatalf("state record = %+v", state)
	}
	if entries := fixture.stagingEntries(t); len(entries) != 0 {
		t.Fatalf("staging after a run = %v", entries)
	}
	status := scheduler.Status()
	if status.LastConfirmed == nil || status.LastConfirmed.Name != want || status.Overdue {
		t.Fatalf("status = %+v", status)
	}
	info, err = os.Stat(filepath.Join(fixture.target.DataDir, StagingDirName))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("staging root = %v, %v", info, err)
	}
}

// TestRunWritesSanitizedArchives proves --backup-sanitized.
func TestRunWritesSanitizedArchives(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.target.Sanitized = true
	scheduler := fixture.scheduler(t)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("run attempt = %+v", attempt)
	}
	names := fixture.archives(t)
	manifest, err := backup.Verify(t.Context(), filepath.Join(fixture.target.Dir, names[0]))
	if err != nil || manifest.Mode != backup.Sanitized {
		t.Fatalf("Sanitized run Manifest mode %s, %v", manifest.Mode, err)
	}
}

// failingDestination wraps a Destination and fails or replaces chosen
// operations.
type failingDestination struct {
	Destination
	create     func(name string) (File, error)
	link       error
	sync       error
	remove     func(name string) error
	info       func() (fs.FileInfo, error)
	freeBytes  *uint64
	syncCalled int
}

func (destination *failingDestination) Create(name string) (File, error) {
	if destination.create != nil {
		return destination.create(name)
	}
	return destination.Destination.Create(name)
}

func (destination *failingDestination) Link(oldName, newName string) error {
	if destination.link != nil {
		return destination.link
	}
	return destination.Destination.Link(oldName, newName)
}

func (destination *failingDestination) SyncDirectory() error {
	destination.syncCalled++
	if destination.sync != nil {
		return destination.sync
	}
	return destination.Destination.SyncDirectory()
}

func (destination *failingDestination) Remove(name string) error {
	if destination.remove != nil {
		return destination.remove(name)
	}
	return destination.Destination.Remove(name)
}

func (destination *failingDestination) Info() (fs.FileInfo, error) {
	if destination.info != nil {
		return destination.info()
	}
	return destination.Destination.Info()
}

func (destination *failingDestination) FreeBytes() (uint64, error) {
	if destination.freeBytes != nil {
		return *destination.freeBytes, nil
	}
	return 1 << 40, nil
}

// failingFile fails its writes after limit bytes.
type failingFile struct {
	File
	limit int
	err   error
}

func (file *failingFile) Write(content []byte) (int, error) {
	if len(content) > file.limit {
		count, _ := file.File.Write(content[:file.limit])
		file.limit = 0
		return count, file.err
	}
	file.limit -= len(content)
	return file.File.Write(content)
}

// corruptingFile changes the byte at offset as it writes it.
type corruptingFile struct {
	File
	offset  int64
	written int64
}

func (file *corruptingFile) Write(content []byte) (int, error) {
	changed := content
	if position := file.offset - file.written; position >= 0 && position < int64(len(content)) {
		changed = slices.Clone(content)
		changed[position] ^= 0xff
	}
	count, err := file.File.Write(changed)
	file.written += int64(count)
	return count, err
}

// unsyncedFile fails its sync.
type unsyncedFile struct {
	File
	err error
}

func (file *unsyncedFile) Sync() error { return file.err }

func (fixture *fixture) wrapDestination(wrap func(*failingDestination)) {
	fixture.hooks.OpenDestination = func(path string) (Destination, error) {
		opened, err := OpenDestination(path)
		if err != nil {
			return nil, err
		}
		wrapped := &failingDestination{Destination: opened}
		wrap(wrapped)
		return wrapped, nil
	}
}

// TestRunStepFailures proves that each step failure fails the run with its
// reason class, publishes nothing, and leaves no partial file and no
// staging.
func TestRunStepFailures(t *testing.T) {
	t.Parallel()
	errInjected := errors.New("injected failure")
	tests := map[string]struct {
		setup     func(*testing.T, *fixture)
		wantClass string
		// wantArchives is the number of final names left in place.
		wantArchives int
	}{
		"the Backup directory does not open": {
			setup: func(_ *testing.T, fixture *fixture) {
				fixture.hooks.OpenDestination = func(string) (Destination, error) { return nil, errInjected }
			},
			wantClass: ClassDestination,
		},
		"the Backup directory is another directory": {
			setup: func(t *testing.T, fixture *fixture) {
				t.Helper()
				other := t.TempDir()
				if err := os.Chmod(other, 0o700); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				fixture.wrapDestination(func(destination *failingDestination) {
					destination.info = func() (fs.FileInfo, error) { return os.Stat(other) }
				})
			},
			wantClass: ClassDirectoryChanged,
		},
		"the Backup directory gives access to other users": {
			setup: func(t *testing.T, fixture *fixture) {
				t.Helper()
				if err := os.Chmod(fixture.target.Dir, 0o750); err != nil {
					t.Fatalf("chmod: %v", err)
				}
			},
			wantClass: ClassDestination,
		},
		"the owner file is damaged": {
			setup: func(t *testing.T, fixture *fixture) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(fixture.target.DataDir, ownerFileName), []byte("not an owner\n"), 0o600); err != nil {
					t.Fatalf("write owner: %v", err)
				}
			},
			wantClass: ClassOwner,
		},
		"the staging root is a link": {
			setup: func(t *testing.T, fixture *fixture) {
				t.Helper()
				if err := os.Symlink(t.TempDir(), filepath.Join(fixture.target.DataDir, StagingDirName)); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			wantClass: ClassStaging,
		},
		"the data filesystem is too full for the snapshot": {
			setup: func(_ *testing.T, fixture *fixture) {
				fixture.hooks.DataFree = func(string) (uint64, error) { return fixture.hooks.ReserveBytes, nil }
			},
			wantClass: ClassSpace,
		},
		"the Backup filesystem is too full": {
			setup: func(_ *testing.T, fixture *fixture) {
				free := uint64(1)
				fixture.wrapDestination(func(destination *failingDestination) { destination.freeBytes = &free })
			},
			wantClass: ClassSpace,
		},
		"a destination write fails": {
			setup: func(_ *testing.T, fixture *fixture) {
				fixture.wrapDestination(func(destination *failingDestination) {
					destination.create = func(name string) (File, error) {
						file, err := destination.Destination.Create(name)
						if err != nil {
							return nil, err
						}
						return &failingFile{File: file, limit: 1024, err: errInjected}, nil
					}
				})
			},
			wantClass: ClassDestination,
		},
		"the snapshot fails": {
			setup: func(t *testing.T, fixture *fixture) {
				t.Helper()
				fixture.hooks.SnapshotOpened = func(context.Context, *store.SnapshotSource) error { return errInjected }
			},
			wantClass: ClassSnapshot,
		},
		"the partial file does not verify": {
			setup: func(t *testing.T, fixture *fixture) {
				t.Helper()
				fixture.wrapDestination(func(destination *failingDestination) {
					destination.create = func(name string) (File, error) {
						file, err := destination.Destination.Create(name)
						if err != nil {
							return nil, err
						}
						return &corruptingFile{File: file, offset: 200}, nil
					}
				})
			},
			wantClass: ClassCheck,
		},
		"the partial file does not sync": {
			setup: func(t *testing.T, fixture *fixture) {
				t.Helper()
				fixture.wrapDestination(func(destination *failingDestination) {
					destination.create = func(name string) (File, error) {
						file, err := destination.Destination.Create(name)
						if err != nil {
							return nil, err
						}
						return &unsyncedFile{File: file, err: errInjected}, nil
					}
				})
			},
			wantClass: ClassDestination,
		},
		"the final name exists": {
			setup: func(_ *testing.T, fixture *fixture) {
				fixture.wrapDestination(func(destination *failingDestination) { destination.link = fs.ErrExist })
			},
			wantClass: ClassDestination,
		},
		"the directory sync after the link fails": {
			setup: func(_ *testing.T, fixture *fixture) {
				fixture.wrapDestination(func(destination *failingDestination) { destination.sync = errInjected })
			},
			wantClass: ClassDestination,
			// The published name stays as unresolved.
			wantArchives: 1,
		},
		"a step point fails": {
			setup: func(_ *testing.T, fixture *fixture) {
				fixture.hooks.Point = func(_ context.Context, point string) error {
					if point == PointPublish {
						return errInjected
					}
					return nil
				}
			},
			wantClass: ClassCheck,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newFixture(t)
			test.setup(t, fixture)
			scheduler := fixture.scheduler(t)
			attempt := fixture.runNow(t, scheduler)
			if attempt.Result != ResultFailed || attempt.ReasonClass != test.wantClass {
				t.Fatalf("attempt = %+v, want class %s", attempt, test.wantClass)
			}
			archives := 0
			for _, name := range fixture.archives(t) {
				if strings.HasSuffix(name, partialSuffix) {
					t.Fatalf("a partial file stays: %s", name)
				}
				archives++
			}
			if archives != test.wantArchives {
				t.Fatalf("Backup directory = %v, want %d archives", fixture.archives(t), test.wantArchives)
			}
			if entries := fixture.stagingEntries(t); len(entries) != 0 {
				t.Fatalf("staging after a failed run = %v", entries)
			}
		})
	}
}

// TestRunLeavesAnUnsyncedNameUnresolved proves B9: a published name whose
// directory sync failed is kept, reported, retried, and confirmed by the
// next run.
func TestRunLeavesAnUnsyncedNameUnresolved(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	failSync := true
	fixture.wrapDestination(func(destination *failingDestination) {
		if failSync {
			destination.sync = errors.New("injected sync failure")
		}
	})
	scheduler := fixture.scheduler(t)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultFailed {
		t.Fatalf("attempt = %+v", attempt)
	}
	first := fixture.archives(t)
	status := scheduler.Status()
	if len(first) != 1 || !slices.Equal(status.Unconfirmed, first) {
		t.Fatalf("after a failed sync: directory %v, unconfirmed %v", first, status.Unconfirmed)
	}
	failSync = false
	fixture.clock.advance(time.Minute)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("second attempt = %+v", attempt)
	}
	status = scheduler.Status()
	state, _, err := readRecord(fixture.target.DataDir)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if len(status.Unconfirmed) != 0 || len(state.Confirmed) != 2 || !slices.Contains(fixture.archives(t), first[0]) {
		t.Fatalf("after reconcile: unconfirmed %v, confirmed %+v", status.Unconfirmed, state.Confirmed)
	}
}

// TestRunFailsWhenTheClockIsBehind proves the clock rule of B8.
func TestRunFailsWhenTheClockIsBehind(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	scheduler := fixture.scheduler(t)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("attempt = %+v", attempt)
	}
	// The same second, and a second before.
	for _, step := range []time.Duration{0, -time.Second} {
		fixture.clock.advance(step)
		attempt := fixture.runNow(t, scheduler)
		if attempt.Result != ResultFailed || attempt.ReasonClass != ClassClock {
			t.Fatalf("attempt with the clock moved %s = %+v", step, attempt)
		}
	}
	if names := fixture.archives(t); len(names) != 1 {
		t.Fatalf("Backup directory = %v", names)
	}
}

// TestStatusReportsAFutureStampAsAClockError proves B8: an archive more than
// one interval in the future is a clock error and keeps overdue true.
func TestStatusReportsAFutureStampAsAClockError(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	scheduler := fixture.scheduler(t)
	owner := strings.Repeat("ab", 16)
	future := testStart.Add(time.Minute + time.Second)
	scheduler.observeState(record{
		Owner:     owner,
		Confirmed: []confirmedArchive{{Name: archiveName(owner, future), Stamp: future}},
	})
	status := scheduler.Status()
	if status.ClockError == "" || !status.Overdue {
		t.Fatalf("status with an archive in the future = %+v", status)
	}
	// A last Backup older than two intervals is overdue.
	scheduler.observeState(record{
		Owner: owner,
		Last:  &lastArchive{Name: archiveName(owner, testStart), SnapshotAt: testStart.Add(-2*time.Minute - time.Second)},
	})
	if status = scheduler.Status(); status.ClockError != "" || !status.Overdue {
		t.Fatalf("status with a last Backup older than two intervals = %+v", status)
	}
	scheduler.observeState(record{
		Owner: owner,
		Last:  &lastArchive{Name: archiveName(owner, testStart), SnapshotAt: testStart.Add(-2 * time.Minute)},
	})
	if status = scheduler.Status(); status.Overdue {
		t.Fatalf("status with a last Backup two intervals old = %+v", status)
	}
	// One interval ahead is not a clock error.
	scheduler.observeState(record{
		Owner:     owner,
		Last:      &lastArchive{Name: archiveName(owner, testStart), SnapshotAt: testStart},
		Confirmed: []confirmedArchive{{Name: archiveName(owner, testStart.Add(time.Minute)), Stamp: testStart.Add(time.Minute)}},
	})
	if status = scheduler.Status(); status.ClockError != "" || status.Overdue {
		t.Fatalf("status with an archive one interval ahead = %+v", status)
	}
}

// TestRunRecordFailureStopsBeforePruning proves B9: a failure to write the
// record fails the run before pruning, and the next reconcile adopts the
// published archive.
func TestRunRecordFailureStopsBeforePruning(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.target.KeepLast = 1
	fixture.target.KeepDays = 0
	scheduler := fixture.scheduler(t)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("attempt = %+v", attempt)
	}
	recordPath := filepath.Join(fixture.target.DataDir, recordFileName)
	// A directory in place of the record makes the rename of step 8 fail.
	blockRecord := func(_ context.Context, point string) error {
		if point != PointFinishSection {
			return nil
		}
		if err := os.Remove(recordPath); err != nil {
			return err
		}
		if err := os.Mkdir(recordPath, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(recordPath, "x"), nil, 0o600)
	}
	scheduler.hooks.Point = blockRecord
	fixture.clock.advance(time.Minute)
	attempt := fixture.runNow(t, scheduler)
	if attempt.Result != ResultFailed || attempt.ReasonClass != ClassState {
		t.Fatalf("attempt with a blocked record = %+v", attempt)
	}
	if names := fixture.archives(t); len(names) != 2 {
		t.Fatalf("a run that did not record its archive pruned: %v", names)
	}
	scheduler.hooks.Point = nil
	if err := os.RemoveAll(recordPath); err != nil {
		t.Fatalf("unblock record: %v", err)
	}
	fixture.clock.advance(time.Minute)
	if attempt = fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("attempt after the record is free = %+v", attempt)
	}
	if names := fixture.archives(t); len(names) != 1 {
		t.Fatalf("keep-last 1 left %v", names)
	}
}

// TestStartCleanupRemovesOnlyThisOwner proves the cleanup at start: the
// staging and the partial files of this owner go, each other name stays.
func TestStartCleanupRemovesOnlyThisOwner(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	owner, err := loadOrCreateOwner(fixture.target.DataDir, fixture.hooks.Random, nil)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	other := strings.Repeat("cd", 16)
	stagingRoot, err := ensureStagingRoot(fixture.target.DataDir)
	if err != nil {
		t.Fatalf("staging root: %v", err)
	}
	for _, name := range []string{stagingName(owner, testStart), stagingName(other, testStart), "unrelated"} {
		if err = os.Mkdir(filepath.Join(stagingRoot, name), 0o700); err != nil {
			t.Fatalf("create staging %s: %v", name, err)
		}
	}
	for _, name := range []string{
		partialName(owner, testStart), partialName(other, testStart),
		archiveName(other, testStart), "notes.txt",
	} {
		if err = os.WriteFile(filepath.Join(fixture.target.Dir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	scheduler := fixture.scheduler(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	scheduler.runOnce(ctx, cancel, false)
	wantStaging := []string{stagingName(other, testStart), "unrelated"}
	if entries := fixture.stagingEntries(t); !slices.Equal(entries, wantStaging) {
		t.Fatalf("staging after the start cleanup = %v, want %v", entries, wantStaging)
	}
	names := fixture.archives(t)
	slices.Sort(names)
	want := []string{partialName(other, testStart), archiveName(other, testStart), "notes.txt"}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("Backup directory after the start cleanup = %v, want %v", names, want)
	}
}

// TestReconcileNeverDeletesAnUnresolvedName proves B9: a final name of this
// owner that fails Verify or the stamp check stays, is reported, and is no
// retention candidate.
func TestReconcileNeverDeletesAnUnresolvedName(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.target.KeepLast = 1
	fixture.target.KeepDays = 0
	scheduler := fixture.scheduler(t)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("attempt = %+v", attempt)
	}
	owner, err := loadOrCreateOwner(fixture.target.DataDir, nil, nil)
	if err != nil {
		t.Fatalf("read owner: %v", err)
	}
	published := fixture.archives(t)[0]
	content, err := os.ReadFile(filepath.Join(fixture.target.Dir, published))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	// A damaged archive, and a valid archive under the wrong stamp.
	damaged := archiveName(owner, testStart.Add(-time.Hour))
	wrongStamp := archiveName(owner, testStart.Add(-2*time.Hour))
	if err = os.WriteFile(filepath.Join(fixture.target.Dir, damaged), []byte("damaged"), 0o600); err != nil {
		t.Fatalf("write damaged archive: %v", err)
	}
	if err = os.WriteFile(filepath.Join(fixture.target.Dir, wrongStamp), content, 0o600); err != nil {
		t.Fatalf("write archive copy: %v", err)
	}
	for range 2 {
		fixture.clock.advance(time.Minute)
		if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
			t.Fatalf("attempt = %+v", attempt)
		}
		status := scheduler.Status()
		want := []string{damaged, wrongStamp}
		slices.Sort(want)
		if !slices.Equal(status.Unconfirmed, want) {
			t.Fatalf("unconfirmed = %v, want %v", status.Unconfirmed, want)
		}
		names := fixture.archives(t)
		if !slices.Contains(names, damaged) || !slices.Contains(names, wrongStamp) {
			t.Fatalf("an unresolved name was deleted: %v", names)
		}
	}
}

// TestReconcileAdoptsTheArchivesOfARecordOfAnotherOwner proves that a
// record of another owner covers nothing: every name is checked.
func TestReconcileAdoptsTheArchivesOfARecordOfAnotherOwner(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	scheduler := fixture.scheduler(t)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("attempt = %+v", attempt)
	}
	state, _, err := readRecord(fixture.target.DataDir)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	owner := state.Owner
	state.Owner = strings.Repeat("ef", 16)
	if err = writeRecord(fixture.target.DataDir, state, nil); err != nil {
		t.Fatalf("write state: %v", err)
	}
	destination, err := OpenDestination(fixture.target.Dir)
	if err != nil {
		t.Fatalf("open destination: %v", err)
	}
	defer func() { _ = destination.Close() }()
	result, err := reconcile(t.Context(), destination, owner, state)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(result.failed) != 0 || len(result.state.Confirmed) != 1 || result.state.Owner != owner {
		t.Fatalf("reconcile with a record of another owner = %+v", result)
	}
}

// TestRunKeepsTheProtectedArchive proves B7: the newest confirmed archive
// with an authority entry survives pruning while runs leave the authority
// out.
func TestRunKeepsTheProtectedArchive(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.target.KeepLast = 1
	fixture.target.KeepDays = 0
	writeAuthority(t, fixture.target.DataDir)
	scheduler := fixture.scheduler(t)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("attempt = %+v", attempt)
	}
	protected := fixture.archives(t)[0]
	if status := scheduler.Status(); status.ProtectedArchive != protected {
		t.Fatalf("protected archive = %q, want %q", status.ProtectedArchive, protected)
	}
	if err := os.RemoveAll(filepath.Join(fixture.target.DataDir, TLSDirName)); err != nil {
		t.Fatalf("remove authority: %v", err)
	}
	for range 2 {
		fixture.clock.advance(time.Minute)
		if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
			t.Fatalf("attempt = %+v", attempt)
		}
	}
	names := fixture.archives(t)
	if len(names) != 2 || !slices.Contains(names, protected) {
		t.Fatalf("Backup directory = %v, want the newest and %s", names, protected)
	}
}

// TestRunLeavesAnUnusableAuthorityOutAndReportsIt proves A4 for the
// scheduler: the run succeeds without the entry and reports the reason.
func TestRunLeavesAnUnusableAuthorityOutAndReportsIt(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	directory := filepath.Join(fixture.target.DataDir, TLSDirName)
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatalf("create tls: %v", err)
	}
	// One file of the two is unusable.
	if err := os.WriteFile(filepath.Join(directory, localtls.AuthorityCertificateFile), []byte("not a certificate"), 0o600); err != nil {
		t.Fatalf("write certificate: %v", err)
	}
	scheduler := fixture.scheduler(t)
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("attempt = %+v", attempt)
	}
	if status := scheduler.Status(); status.AuthorityOmitted == "" || status.ProtectedArchive != "" {
		t.Fatalf("status = %+v", status)
	}
}

// TestRunReportsAPruneFailureAndSucceeds proves B7: a delete that fails is
// reported and does not fail the run.
func TestRunReportsAPruneFailureAndSucceeds(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.target.KeepLast = 1
	fixture.target.KeepDays = 0
	fixture.wrapDestination(func(destination *failingDestination) {
		destination.remove = func(name string) error {
			if strings.HasSuffix(name, archiveSuffix) {
				return errors.New("injected remove failure")
			}
			return destination.Destination.Remove(name)
		}
	})
	scheduler := fixture.scheduler(t)
	for range 2 {
		if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
			t.Fatalf("attempt = %+v", attempt)
		}
		fixture.clock.advance(time.Minute)
	}
	if status := scheduler.Status(); len(status.PruneFailures) != 1 {
		t.Fatalf("prune failures = %v", status.PruneFailures)
	}
}
