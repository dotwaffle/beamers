package scheduledbackup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// newKeepOneFixture is a fixture that keeps only the newest archive, so
// that a second run prunes the first archive when it can.
func newKeepOneFixture(t *testing.T) *fixture {
	t.Helper()
	fixture := newFixture(t)
	fixture.target.KeepLast = 1
	fixture.target.KeepDays = 0
	return fixture
}

func (fixture *fixture) mustRun(t *testing.T, scheduler *Scheduler) {
	t.Helper()
	if attempt := fixture.runNow(t, scheduler); attempt.Result != ResultSucceeded {
		t.Fatalf("attempt = %+v", attempt)
	}
}

// TestPublicationRefusesAReplacedPartialFile proves step 7: a file that
// took the place of the verified partial file, or bytes added to it, are
// not confirmed. The name is kept as unresolved, and the run prunes
// nothing.
func TestPublicationRefusesAReplacedPartialFile(t *testing.T) {
	t.Parallel()
	changes := map[string]func(path string) error{
		"another file of the same size": func(path string) error {
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			// The replacement exists while the partial file exists, so it
			// has another inode on every filesystem.
			if writeErr := os.WriteFile(path+".new", make([]byte, info.Size()), 0o600); writeErr != nil {
				return writeErr
			}
			return os.Rename(path+".new", path)
		},
		"bytes added to the verified file": func(path string) error {
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = file.WriteString("added")
			return errors.Join(err, file.Close())
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newKeepOneFixture(t)
			scheduler := fixture.scheduler(t)
			fixture.mustRun(t, scheduler)
			first := fixture.archives(t)
			fixture.clock.advance(time.Minute)
			scheduler.hooks.Point = func(_ context.Context, point string) error {
				if point != PointPublish {
					return nil
				}
				for _, name := range fixture.archives(t) {
					if strings.HasSuffix(name, partialSuffix) {
						return change(filepath.Join(fixture.target.Dir, name))
					}
				}
				return nil
			}
			attempt := fixture.runNow(t, scheduler)
			if attempt.Result != ResultFailed || attempt.ReasonClass != ClassArchiveChanged {
				t.Fatalf("attempt with a changed partial file = %+v", attempt)
			}
			names := fixture.archives(t)
			if len(names) != 2 || !slices.Contains(names, first[0]) {
				t.Fatalf("Backup directory = %v, want the first archive and the changed file", names)
			}
			state, _, err := readRecord(fixture.target.DataDir)
			if err != nil {
				t.Fatalf("read state: %v", err)
			}
			if len(state.Confirmed) != 1 || state.Confirmed[0].Name != first[0] || len(state.Unresolved) != 1 {
				t.Fatalf("state after a changed partial file = %+v", state)
			}
		})
	}
}

// replacements change a confirmed archive in place of its name.
var replacements = map[string]func(t *testing.T, path string){
	"a corrupted archive": func(t *testing.T, path string) {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read archive: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("inspect archive: %v", err)
		}
		content[len(content)/2] ^= 0xff
		replaceFile(t, path, content)
		// The same size, and another time: the record tells them apart.
		later := info.ModTime().Add(time.Second)
		if err = os.Chtimes(path, later, later); err != nil {
			t.Fatalf("set time: %v", err)
		}
	},
	"an unrelated file": func(t *testing.T, path string) {
		t.Helper()
		replaceFile(t, path, []byte("notes of the operator"))
	},
	"a link": func(t *testing.T, path string) {
		t.Helper()
		linkToArchive(t, path)
	},
}

// linkToArchive moves the archive at path aside and puts a link to it in
// its place. The link is relative, so a handle on the Backup directory
// follows it.
func linkToArchive(t *testing.T, path string) {
	t.Helper()
	if err := os.Rename(path, path+".kept"); err != nil {
		t.Fatalf("move archive: %v", err)
	}
	if err := os.Symlink(filepath.Base(path)+".kept", path); err != nil {
		t.Fatalf("link archive: %v", err)
	}
}

func replaceFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove archive: %v", err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write replacement: %v", err)
	}
}

// TestRetentionKeepsAChangedArchive proves B7 and B9: a confirmed name
// whose file changed, before reconcile or just before the delete, is never
// deleted and is reported.
func TestRetentionKeepsAChangedArchive(t *testing.T) {
	t.Parallel()
	for name, replace := range replacements {
		for _, when := range []string{"before reconcile", "before the delete"} {
			t.Run(name+" "+when, func(t *testing.T) {
				t.Parallel()
				fixture := newKeepOneFixture(t)
				scheduler := fixture.scheduler(t)
				fixture.mustRun(t, scheduler)
				first := fixture.archives(t)[0]
				path := filepath.Join(fixture.target.Dir, first)
				if when == "before reconcile" {
					replace(t, path)
				} else {
					scheduler.hooks.Point = func(_ context.Context, point string) error {
						if point == PointPrune {
							replace(t, path)
						}
						return nil
					}
				}
				fixture.clock.advance(time.Minute)
				fixture.mustRun(t, scheduler)
				if _, err := os.Lstat(path); err != nil {
					t.Fatalf("the changed archive was deleted: %v", err)
				}
				if status := scheduler.Status(); !slices.Contains(status.Changed, first) {
					t.Fatalf("changed = %v, want %s", status.Changed, first)
				}
				// The next run keeps the name unresolved and never deletes it.
				scheduler.hooks.Point = nil
				fixture.clock.advance(time.Minute)
				fixture.mustRun(t, scheduler)
				if _, err := os.Lstat(path); err != nil {
					t.Fatalf("a later run deleted the changed archive: %v", err)
				}
				if status := scheduler.Status(); !slices.Contains(status.Unconfirmed, first) {
					t.Fatalf("unconfirmed = %v, want %s", status.Unconfirmed, first)
				}
			})
		}
	}
}

// TestARecordOfVersionOneIsVerifiedAgain proves that a record with no
// identity of its archives loads, and that its names become retention
// candidates only after reconcile verified them again.
func TestARecordOfVersionOneIsVerifiedAgain(t *testing.T) {
	t.Parallel()
	for _, replaced := range []bool{false, true} {
		t.Run(map[bool]string{false: "an intact archive", true: "an unrelated file"}[replaced], func(t *testing.T) {
			t.Parallel()
			fixture := newKeepOneFixture(t)
			scheduler := fixture.scheduler(t)
			fixture.mustRun(t, scheduler)
			first := fixture.archives(t)[0]
			writeVersionOneRecord(t, fixture.target.DataDir)
			state, found, err := readRecord(fixture.target.DataDir)
			if err != nil || !found || len(state.Confirmed) != 1 || state.Confirmed[0].hasIdentity() {
				t.Fatalf("read a record of version 1: %+v, found %t, %v", state, found, err)
			}
			if replaced {
				replaceFile(t, filepath.Join(fixture.target.Dir, first), []byte("notes of the operator"))
			}
			fixture.clock.advance(time.Minute)
			fixture.mustRun(t, scheduler)
			names := fixture.archives(t)
			if replaced {
				if !slices.Contains(names, first) || !slices.Contains(scheduler.Status().Unconfirmed, first) {
					t.Fatalf("Backup directory %v, status %+v", names, scheduler.Status())
				}
				return
			}
			// The intact archive was verified again and pruned as usual.
			if slices.Contains(names, first) || len(names) != 1 || len(scheduler.Status().Changed) != 0 {
				t.Fatalf("Backup directory %v, status %+v", names, scheduler.Status())
			}
		})
	}
}

// writeVersionOneRecord rewrites the state record as the code of the first
// release of the scheduled Backup wrote it: version 1, with no identity.
func writeVersionOneRecord(t *testing.T, dataDir string) {
	t.Helper()
	path := filepath.Join(dataDir, recordFileName)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	var state map[string]any
	if err = json.Unmarshal(content, &state); err != nil {
		t.Fatalf("decode record: %v", err)
	}
	state["version"] = 1
	confirmed, _ := state["confirmed"].([]any)
	for _, entry := range confirmed {
		archive, _ := entry.(map[string]any)
		delete(archive, "size_bytes")
		delete(archive, "modified_at")
	}
	if content, err = json.Marshal(state); err != nil {
		t.Fatalf("encode record: %v", err)
	}
	if err = os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}
}

// newLinkedFixture is a fixture whose Backup directory is configured
// through a link. It returns the path of the link and a second private
// directory.
func newLinkedFixture(t *testing.T) (fixture *fixture, link, other string) {
	t.Helper()
	fixture = newKeepOneFixture(t)
	root := filepath.Dir(fixture.target.Dir)
	link = filepath.Join(root, "current")
	if err := os.Symlink(fixture.target.Dir, link); err != nil {
		t.Fatalf("link Backup directory: %v", err)
	}
	other = filepath.Join(root, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatalf("create other directory: %v", err)
	}
	target, err := Validate(ValidateInput{
		Settings: Settings{Dir: link, Interval: MinimumInterval, KeepLast: 1},
		DataDir:  fixture.target.DataDir, UID: os.Geteuid(),
	})
	if err != nil {
		t.Fatalf("validate settings: %v", err)
	}
	fixture.target = target
	return fixture, link, other
}

func retarget(link, directory string) error {
	if err := os.Remove(link); err != nil {
		return err
	}
	return os.Symlink(directory, link)
}

// TestARetargetedLinkFailsTheRun proves B4 step 7 and B7 for a configured
// link: a link that points to another directory fails the run before it
// reports success, before it prunes, and at the next open.
func TestARetargetedLinkFailsTheRun(t *testing.T) {
	t.Parallel()
	t.Run("during publication", func(t *testing.T) {
		t.Parallel()
		fixture, link, other := newLinkedFixture(t)
		fixture.hooks.Point = func(_ context.Context, point string) error {
			if point == PointPublish {
				return retarget(link, other)
			}
			return nil
		}
		scheduler := fixture.scheduler(t)
		attempt := fixture.runNow(t, scheduler)
		if attempt.ReasonClass != ClassDirectoryChanged || scheduler.Status().LastConfirmed != nil {
			t.Fatalf("attempt %+v, status %+v", attempt, scheduler.Status())
		}
		// The former target stays reachable, and the next run refuses it.
		scheduler.hooks.Point = nil
		fixture.clock.advance(time.Minute)
		before := fixture.archives(t)
		if attempt = fixture.runNow(t, scheduler); attempt.ReasonClass != ClassDirectoryChanged {
			t.Fatalf("next attempt = %+v", attempt)
		}
		if after := fixture.archives(t); !slices.Equal(after, before) {
			t.Fatalf("the run wrote in the former target: %v, was %v", after, before)
		}
		if entries, err := os.ReadDir(other); err != nil || len(entries) != 0 {
			t.Fatalf("the run wrote in the new target: %v, %v", entries, err)
		}
	})
	t.Run("before pruning", func(t *testing.T) {
		t.Parallel()
		fixture, link, other := newLinkedFixture(t)
		scheduler := fixture.scheduler(t)
		fixture.mustRun(t, scheduler)
		first := fixture.archives(t)[0]
		scheduler.hooks.Point = func(_ context.Context, point string) error {
			if point == PointPrune {
				return retarget(link, other)
			}
			return nil
		}
		fixture.clock.advance(time.Minute)
		if attempt := fixture.runNow(t, scheduler); attempt.ReasonClass != ClassDirectoryChanged {
			t.Fatalf("attempt = %+v", attempt)
		}
		if !slices.Contains(fixture.archives(t), first) {
			t.Fatal("the run pruned after the link changed")
		}
	})
}

// TestAnOwnerFileReadErrorIsRetried proves B8: an I/O error while the owner
// file is read fails one run, and the next run succeeds.
func TestAnOwnerFileReadErrorIsRetried(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads a file of mode 0000")
	}
	fixture := newFixture(t)
	scheduler := fixture.scheduler(t)
	fixture.mustRun(t, scheduler)
	path := filepath.Join(fixture.target.DataDir, ownerFileName)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("chmod owner file: %v", err)
	}
	fixture.clock.advance(time.Minute)
	attempt := fixture.runNow(t, scheduler)
	if attempt.ReasonClass != ClassOwner || scheduler.Status().Stopped != "" {
		t.Fatalf("attempt %+v, stopped %q", attempt, scheduler.Status().Stopped)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod owner file: %v", err)
	}
	fixture.clock.advance(time.Minute)
	fixture.mustRun(t, scheduler)
}

// TestARunRevokedInsideASectionChangesNothingMore proves B2: a run that
// the gate revoked while it was inside a section starts no further change
// of the data directory.
func TestARunRevokedInsideASectionChangesNothingMore(t *testing.T) {
	t.Parallel()
	for _, point := range []string{PointInsideSnapshot, PointStateRename} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			fixture := newFixture(t)
			scheduler := fixture.scheduler(t)
			fixture.mustRun(t, scheduler)
			record, err := os.ReadFile(filepath.Join(fixture.target.DataDir, recordFileName))
			if err != nil {
				t.Fatalf("read record: %v", err)
			}
			pause := newPauser(point, false)
			scheduler.hooks.Point = pause.hook
			fixture.clock.advance(time.Minute)
			result := make(chan Attempt, 1)
			go func() { result <- fixture.runNow(t, scheduler) }()
			pause.waitReached(t)
			fixture.gate.close()
			close(pause.release)
			if attempt := <-result; attempt.Result != ResultFailed {
				t.Fatalf("attempt = %+v", attempt)
			}
			after, err := os.ReadFile(filepath.Join(fixture.target.DataDir, recordFileName))
			if err != nil || !bytes.Equal(after, record) {
				t.Fatalf("the revoked run replaced the record: %v", err)
			}
			if point == PointInsideSnapshot {
				if entries := fixture.stagingEntries(t); len(entries) != 0 {
					t.Fatalf("the revoked run created staging: %v", entries)
				}
			}
			entries, err := os.ReadDir(fixture.target.DataDir)
			if err != nil {
				t.Fatalf("list data directory: %v", err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), recordFileName+"-") {
					t.Fatalf("the revoked run left %s", entry.Name())
				}
			}
		})
	}
}

// TestStopIsSafeWithoutStart proves that a scheduler that never started
// stops, also more than once, and does not start after Stop.
func TestStopIsSafeWithoutStart(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	scheduler := fixture.scheduler(t)
	scheduler.Stop()
	scheduler.Stop()
	if err := scheduler.Wait(t.Context()); err != nil {
		t.Fatalf("wait: %v", err)
	}
	scheduler.Start()
	scheduler.Stop()
	if err := scheduler.Wait(t.Context()); err != nil {
		t.Fatalf("wait after a late Start: %v", err)
	}
	select {
	case deadline := <-fixture.clock.created:
		t.Fatalf("a Start after Stop made a timer for %s", deadline)
	default:
	}
}

// TestReconcileRefusesAFileThatIsNotRegular proves that reconcile does
// not open a name that is not a regular file. A named pipe under the name
// of an archive would block the open.
func TestReconcileRefusesAFileThatIsNotRegular(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	scheduler := fixture.scheduler(t)
	name := archiveName(strings.Repeat("ab", 16), fixture.clock.Now().Add(-time.Hour))
	if err := syscall.Mkfifo(filepath.Join(fixture.target.Dir, name), 0o600); err != nil {
		t.Fatalf("make a named pipe: %v", err)
	}
	result := make(chan Attempt, 1)
	go func() { result <- fixture.runNow(t, scheduler) }()
	select {
	case attempt := <-result:
		if attempt.Result != ResultSucceeded || !slices.Contains(scheduler.Status().Unconfirmed, name) {
			t.Fatalf("attempt %+v, status %+v", attempt, scheduler.Status())
		}
	case <-time.After(60 * time.Second):
		t.Fatal("reconcile opened the named pipe")
	}
}

// copyToLink copies the archive at path to another file, and puts a
// relative link to the copy in place of path.
func copyToLink(t *testing.T, path string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if err = os.WriteFile(path+".copy", content, 0o600); err != nil {
		t.Fatalf("copy archive: %v", err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatalf("remove archive: %v", err)
	}
	if err = os.Symlink(filepath.Base(path)+".copy", path); err != nil {
		t.Fatalf("link archive: %v", err)
	}
}

// swappingDestination puts a link in place of a name just before Open
// opens it, as another program could after the check of the name.
type swappingDestination struct {
	Destination
	t       *testing.T
	dir     string
	swapped atomic.Bool
}

func (destination *swappingDestination) Open(name string) (File, error) {
	if strings.HasSuffix(name, archiveSuffix) && destination.swapped.CompareAndSwap(false, true) {
		copyToLink(destination.t, filepath.Join(destination.dir, name))
	}
	return destination.Destination.Open(name)
}

// TestReconcileRefusesANameThatChangesBeforeTheOpen proves that reconcile
// confirms only the file that it checked by name. A link that took the
// place of the name before the open stays unconfirmed.
func TestReconcileRefusesANameThatChangesBeforeTheOpen(t *testing.T) {
	t.Parallel()
	fixture := newKeepOneFixture(t)
	scheduler := fixture.scheduler(t)
	fixture.mustRun(t, scheduler)
	first := fixture.archives(t)[0]
	// A record of version 1 makes reconcile verify the name again.
	writeVersionOneRecord(t, fixture.target.DataDir)
	scheduler.hooks.OpenDestination = func(path string) (Destination, error) {
		opened, err := OpenDestination(path)
		if err != nil {
			return nil, err
		}
		return &swappingDestination{Destination: opened, t: t, dir: fixture.target.Dir}, nil
	}
	fixture.clock.advance(time.Minute)
	fixture.mustRun(t, scheduler)
	if status := scheduler.Status(); !slices.Contains(status.Unconfirmed, first) {
		t.Fatalf("unconfirmed = %v, want %s", status.Unconfirmed, first)
	}
	if _, err := os.Lstat(filepath.Join(fixture.target.Dir, first)); err != nil {
		t.Fatalf("the changed name was deleted: %v", err)
	}
}

// descriptorFile records when the partial file is read and closed, as seen
// from the publish point.
type descriptorFile struct {
	File
	afterPublish *atomic.Bool
	closedEarly  *atomic.Bool
	statLate     *atomic.Bool
}

func (file descriptorFile) Stat() (fs.FileInfo, error) {
	if file.afterPublish.Load() {
		file.statLate.Store(true)
	}
	return file.File.Stat()
}

func (file descriptorFile) Close() error {
	if !file.afterPublish.Load() {
		file.closedEarly.Store(true)
	}
	return file.File.Close()
}

// TestPublicationComparesWithTheOpenDescriptor proves step 7: the
// descriptor that step 6 verified stays open until the published name is
// compared with it, and the comparison reads it at that time. An open
// descriptor keeps its inode in use, so no other file can get the number.
func TestPublicationComparesWithTheOpenDescriptor(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	var afterPublish, closedEarly, statLate atomic.Bool
	fixture.wrapDestination(func(destination *failingDestination) {
		destination.create = func(name string) (File, error) {
			file, err := destination.Destination.Create(name)
			if err != nil {
				return nil, err
			}
			return descriptorFile{File: file, afterPublish: &afterPublish, closedEarly: &closedEarly, statLate: &statLate}, nil
		}
	})
	fixture.hooks.Point = func(_ context.Context, point string) error {
		if point == PointPublish {
			afterPublish.Store(true)
		}
		return nil
	}
	scheduler := fixture.scheduler(t)
	fixture.mustRun(t, scheduler)
	if closedEarly.Load() || !statLate.Load() {
		t.Fatalf("closed before publication %t, read at the comparison %t", closedEarly.Load(), statLate.Load())
	}
}

// TestPruneChecksTheArchiveThatTheRunPublished proves that a run checks
// its own archive again before retention. A changed archive leaves the
// confirmed set, the run fails, and the earlier archive stays.
func TestPruneChecksTheArchiveThatTheRunPublished(t *testing.T) {
	t.Parallel()
	changes := map[string]func(t *testing.T, path string){
		"an unrelated file": func(t *testing.T, path string) {
			t.Helper()
			replaceFile(t, path, []byte("notes of the operator"))
		},
		// The same file, so only the recorded size tells it apart.
		"bytes added in place": func(t *testing.T, path string) {
			t.Helper()
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("open archive: %v", err)
			}
			_, err = file.WriteString("added")
			if err = errors.Join(err, file.Close()); err != nil {
				t.Fatalf("append to archive: %v", err)
			}
		},
		// Another file with the same size and time, so only the identity
		// tells it apart. It exists while the archive exists, so it has
		// another inode on every filesystem.
		"a copy with the same size and time": func(t *testing.T, path string) {
			t.Helper()
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read archive: %v", err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("inspect archive: %v", err)
			}
			if err = os.WriteFile(path+".new", content, 0o600); err != nil {
				t.Fatalf("copy archive: %v", err)
			}
			if err = os.Chtimes(path+".new", info.ModTime(), info.ModTime()); err != nil {
				t.Fatalf("set time: %v", err)
			}
			if err = os.Rename(path+".new", path); err != nil {
				t.Fatalf("replace archive: %v", err)
			}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newKeepOneFixture(t)
			scheduler := fixture.scheduler(t)
			fixture.mustRun(t, scheduler)
			first := fixture.archives(t)[0]
			var second string
			scheduler.hooks.Point = func(_ context.Context, point string) error {
				if point != PointPrune {
					return nil
				}
				for _, archive := range fixture.archives(t) {
					if archive != first {
						second = archive
						change(t, filepath.Join(fixture.target.Dir, archive))
					}
				}
				return nil
			}
			fixture.clock.advance(time.Minute)
			attempt := fixture.runNow(t, scheduler)
			if attempt.Result != ResultFailed || attempt.ReasonClass != ClassArchiveChanged {
				t.Fatalf("attempt = %+v", attempt)
			}
			if names := fixture.archives(t); !slices.Contains(names, first) || !slices.Contains(names, second) {
				t.Fatalf("Backup directory = %v, want %s and %s", names, first, second)
			}
			state, _, err := readRecord(fixture.target.DataDir)
			if err != nil {
				t.Fatalf("read state: %v", err)
			}
			if len(state.Confirmed) != 1 || state.Confirmed[0].Name != first || !slices.Contains(state.Unresolved, second) {
				t.Fatalf("state = %+v", state)
			}
			if status := scheduler.Status(); !slices.Contains(status.Changed, second) {
				t.Fatalf("changed = %v, want %s", status.Changed, second)
			}
		})
	}
}

// TestRemoveStagingChecksBeforeEachRemoval proves that a revoked run
// removes no further leftover staging.
func TestRemoveStagingChecksBeforeEachRemoval(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	root, err := ensureStagingRoot(dataDir)
	if err != nil {
		t.Fatalf("create staging root: %v", err)
	}
	owner := strings.Repeat("ab", 16)
	stamp := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for index := range 2 {
		if err = os.Mkdir(filepath.Join(root, stagingName(owner, stamp.Add(time.Duration(index)*time.Minute))), 0o700); err != nil {
			t.Fatalf("create staging: %v", err)
		}
	}
	calls := 0
	live := func() error {
		calls++
		if calls > 1 {
			return ErrRevoked
		}
		return nil
	}
	if err = removeStaging(dataDir, owner, live); !errors.Is(err, ErrRevoked) {
		t.Fatalf("remove staging = %v, want ErrRevoked", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("staging after a revocation = %v, %v, want one entry", entries, err)
	}
}
