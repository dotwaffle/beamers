package scheduledbackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/diskspace"
	"github.com/dotwaffle/beamers/internal/store"
)

// Reason classes of a run that did not succeed.
const (
	ClassBrowserStaging   = "browser_staging"
	ClassUnavailable      = "unavailable"
	ClassCanceled         = "canceled"
	ClassDestination      = "destination"
	ClassDirectoryChanged = "directory_changed"
	ClassSpace            = "space"
	ClassClock            = "clock"
	ClassOwner            = "owner"
	ClassState            = "state"
	ClassStaging          = "staging"
	ClassSnapshot         = "snapshot"
	ClassCheck            = "check"
	// ClassArchiveChanged means the file that step 7 published is not the
	// file that step 6 verified.
	ClassArchiveChanged = "archive_changed"
)

// Named points of a run, for Hooks.Point.
const (
	PointCleanupSection  = "cleanup_section"
	PointRecordSection   = "record_section"
	PointMeasureSection  = "measure_section"
	PointSnapshotSection = "snapshot_section"
	PointInsideSnapshot  = "inside_snapshot_section"
	PointDestinationOpen = "destination_open"
	PointWrite           = "destination_write"
	PointPublish         = "publish"
	PointFinishSection   = "finish_section"
	PointFailureSection  = "failure_section"
	// PointStateRename is called inside a section before a run renames
	// the owner file or the state record into place.
	PointStateRename = "state_rename"
	// PointPrune is called before the run prunes.
	PointPrune = "prune"
	// PointRunEnd is called after a worker ended and the scheduler can
	// start the next run. Its error is ignored.
	PointRunEnd = "run_end"
)

// snapshotTimeout is the limit of the snapshot of one run.
const snapshotTimeout = 2 * time.Minute

// runError is a run failure with its reason class.
type runError struct {
	class string
	err   error
}

func (failure *runError) Error() string { return failure.err.Error() }

func (failure *runError) Unwrap() error { return failure.err }

func classed(class string, err error) error {
	if err == nil {
		return nil
	}
	if _, already := errors.AsType[*runError](err); already {
		return err
	}
	return &runError{class: class, err: err}
}

// classOf returns the reason class of a run error. A canceled run is
// canceled whatever step it stopped in.
func classOf(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, ErrBrowserStaging) || errors.Is(context.Cause(ctx), ErrBrowserStaging):
		return ClassBrowserStaging
	case errors.Is(err, ErrRevoked) || errors.Is(err, ErrUnavailable):
		return ClassUnavailable
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		return ClassCanceled
	}
	if failure, found := errors.AsType[*runError](err); found {
		return failure.class
	}
	return ClassCheck
}

// run is the state of one run of the scheduled Backup.
type run struct {
	scheduler   *Scheduler
	token       Token
	destination Destination
	owner       string
	state       record
	stamp       time.Time
	// stagingPath is set when the run created its staging directory.
	stagingPath string
	// partial is set while the partial file exists.
	partial  string
	prepared *backup.PreparedArchive
	// partialInfo describes the partial file, from the descriptor that
	// step 6 verified. partialFile is that descriptor, open until step 7
	// compared the published name with it, so its inode cannot be reused.
	partialInfo fs.FileInfo
	partialFile File
	// published is the final name that step 7 linked, and publishedInfo
	// describes the file under it.
	published     string
	publishedInfo fs.FileInfo
	// changed are confirmed names whose file changed, found by reconcile
	// and pruning. This run does not delete them.
	changed     []string
	unresolved  []string
	sameDevice  bool
	publishedAt time.Time
}

// section runs work inside one gated section. The hook point is called
// before the section opens, and with the name of the point and "inside"
// after it opened.
func (current *run) section(ctx context.Context, point string, work func() error) error {
	if err := current.scheduler.point(ctx, point); err != nil {
		return err
	}
	leave, err := current.token.Enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	return work()
}

// live fails when the admission was revoked or ctx is done. A section
// calls it before each change of the data directory.
func (current *run) live(ctx context.Context) error {
	return current.token.Check(ctx)
}

// liveBeforeRename is the check that writeFileAtomically calls before it
// renames a file into place.
func (current *run) liveBeforeRename(ctx context.Context) func() error {
	return func() error {
		if err := current.scheduler.point(ctx, PointStateRename); err != nil {
			return err
		}
		return current.live(ctx)
	}
}

// execute runs the steps of B4. A run with snapshot false stops after
// reconcile: the scheduler runs one at start.
func (current *run) execute(ctx context.Context, snapshot bool) error {
	if err := current.openDestination(ctx); err != nil {
		return err
	}
	if err := current.cleanupAndReconcile(ctx); err != nil {
		return err
	}
	if !snapshot {
		return nil
	}
	if err := current.checkClockAndSpace(ctx); err != nil {
		return err
	}
	if err := current.takeSnapshot(ctx); err != nil {
		return err
	}
	if err := current.writePartial(ctx); err != nil {
		return err
	}
	if err := current.publish(ctx); err != nil {
		return err
	}
	return current.finish(ctx)
}

// Step 1: open the Backup directory once, as a directory handle.
func (current *run) openDestination(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := current.scheduler.point(ctx, PointDestinationOpen); err != nil {
		return err
	}
	destination, err := current.scheduler.hooks.OpenDestination(current.scheduler.target.configuredDir())
	if err != nil {
		return classed(ClassDestination, err)
	}
	current.destination = destination
	if _, err = checkDestination(destination, current.scheduler.target); err != nil {
		if errors.Is(err, errDirectoryChanged) {
			return classed(ClassDirectoryChanged, err)
		}
		return classed(ClassDestination, err)
	}
	return nil
}

// Step 2: remove leftover staging and partial files of this owner, and
// reconcile.
func (current *run) cleanupAndReconcile(ctx context.Context) error {
	target := current.scheduler.target
	err := current.section(ctx, PointCleanupSection, func() error {
		owner, ownerErr := loadOrCreateOwner(target.DataDir, current.scheduler.hooks.Random, current.liveBeforeRename(ctx))
		if ownerErr != nil {
			return classed(ClassOwner, ownerErr)
		}
		current.owner = owner
		live := func() error { return current.live(ctx) }
		if cleanErr := removeStaging(target.DataDir, owner, live); cleanErr != nil {
			return classed(ClassStaging, cleanErr)
		}
		state, found, readErr := readRecord(target.DataDir)
		if readErr != nil {
			current.scheduler.logger.Warn(
				"scheduled Backup state cannot be read; every archive is checked again",
				slog.String("component", "backup"), slog.String("error", readErr.Error()),
			)
		}
		if found {
			current.state = state
		}
		return nil
	})
	if err != nil {
		return err
	}
	current.removePartials()
	result, err := reconcile(ctx, current.destination, current.owner, current.state)
	if err != nil {
		return classed(ClassDestination, err)
	}
	current.changed = result.changed
	current.scheduler.observeChanged(current.changed)
	for name, failure := range result.failed {
		current.scheduler.logger.Warn(
			"scheduled Backup archive is unconfirmed; Beamers keeps it and checks it again",
			slog.String("component", "backup"), slog.String("archive", name),
			slog.String("error", failure.Error()),
		)
	}
	current.scheduler.observeState(result.state)
	if sameRecord(current.state, result.state) && current.state.Owner == current.owner {
		return nil
	}
	current.state = result.state
	return current.section(ctx, PointRecordSection, func() error {
		return classed(ClassState, writeRecord(target.DataDir, current.state, current.liveBeforeRename(ctx)))
	})
}

// removePartials removes the partial files of this owner through the
// handle. A failure is logged: the next run tries again.
func (current *run) removePartials() {
	names, err := current.destination.List()
	if err != nil {
		return
	}
	for _, name := range names {
		if !isPartialName(name, current.owner) {
			continue
		}
		if removeErr := current.destination.Remove(name); removeErr != nil {
			current.scheduler.logger.Warn(
				"remove a partial scheduled Backup",
				slog.String("component", "backup"), slog.String("archive", name),
				slog.String("error", removeErr.Error()),
			)
		}
	}
}

// Step 3: the clock rule and the space check.
func (current *run) checkClockAndSpace(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current.stamp = stampOf(current.scheduler.clock.Now())
	if newest, found := current.state.newestStamp(); found && !current.stamp.After(newest) {
		return classed(ClassClock, errors.New("the clock is behind the last Backup"))
	}
	var estimate spaceEstimate
	target := current.scheduler.target
	err := current.section(ctx, PointMeasureSection, func() error {
		var measureErr error
		estimate, measureErr = current.scheduler.measure(target)
		return measureErr
	})
	if err != nil {
		return err
	}
	identity, err := pathIdentity(target.DataDir)
	if err != nil {
		return classed(ClassSpace, err)
	}
	current.sameDevice = identity.Device == target.Identity.Device
	estimate.sameDevice = current.sameDevice
	estimate.destinationFree, err = current.destination.FreeBytes()
	if err != nil {
		return classed(ClassDestination, err)
	}
	return classed(ClassSpace, current.scheduler.hooks.space().checkBeforeSnapshot(estimate))
}

// Step 4: the snapshot and the local part of the build, in one section.
func (current *run) takeSnapshot(ctx context.Context) error {
	target := current.scheduler.target
	return current.section(ctx, PointSnapshotSection, func() error {
		if err := current.scheduler.point(ctx, PointInsideSnapshot); err != nil {
			return err
		}
		// Each change of the data directory below starts only while the
		// admission holds.
		if err := current.live(ctx); err != nil {
			return err
		}
		stagingRoot, err := ensureStagingRoot(target.DataDir)
		if err != nil {
			return classed(ClassStaging, err)
		}
		stagingPath := filepath.Join(stagingRoot, stagingName(current.owner, current.stamp))
		if liveErr := current.live(ctx); liveErr != nil {
			return liveErr
		}
		if err = os.Mkdir(stagingPath, 0o700); err != nil {
			return classed(ClassStaging, fmt.Errorf("create the Backup staging directory: %w", err))
		}
		current.stagingPath = stagingPath
		snapshotPath := filepath.Join(stagingPath, "beamers.db")
		if liveErr := current.live(ctx); liveErr != nil {
			return liveErr
		}
		if err = current.scheduler.snapshot(ctx, target.DataDir, snapshotPath); err != nil {
			return classed(ClassSnapshot, err)
		}
		// The sanitizer changes the staged snapshot.
		if liveErr := current.live(ctx); liveErr != nil {
			return liveErr
		}
		prepared, err := backup.PrepareArchive(ctx, backup.PrepareInput{
			DataDir:        target.DataDir,
			AttachmentsDir: target.AttachmentsDir,
			SnapshotPath:   snapshotPath,
			SchemaVersion:  current.token.SchemaVersion(),
			Mode:           current.scheduler.mode(),
			CreatedAt:      current.stamp,
			Configuration:  current.scheduler.configuration,
		})
		if err != nil {
			return classed(ClassCheck, err)
		}
		current.prepared = prepared
		return nil
	})
}

// Steps 5 and 6: write the partial file through the handle, run the
// publication checks on it, and sync it.
func (current *run) writePartial(ctx context.Context) (returnErr error) {
	contentBytes, err := current.prepared.ContentBytes()
	if err != nil {
		return classed(ClassSpace, err)
	}
	rules := current.scheduler.hooks.space()
	total, err := checkedSum(contentBytes, rules.block)
	if err != nil {
		return classed(ClassSpace, err)
	}
	writer := &spaceWriter{run: current, rules: rules, total: total}
	if checkErr := writer.check(); checkErr != nil {
		return checkErr
	}
	if pointErr := current.scheduler.point(ctx, PointWrite); pointErr != nil {
		return pointErr
	}
	name := partialName(current.owner, current.stamp)
	file, err := current.destination.Create(name)
	if err != nil {
		return classed(ClassDestination, fmt.Errorf("create the partial Backup: %w", err))
	}
	current.partial = name
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, classed(ClassDestination, file.Close()))
			return
		}
		// Step 7 compares the published name with this open descriptor,
		// then closes it.
		current.partialFile = file
	}()
	writer.output = file
	if err = current.prepared.WriteTo(ctx, writer); err != nil {
		// The archive writer hides the cause of a failed write.
		if writer.failure != nil {
			return writer.failure
		}
		return classed(ClassDestination, err)
	}
	info, err := file.Stat()
	if err != nil {
		return classed(ClassDestination, err)
	}
	if _, err = current.prepared.Check(ctx, file, info.Size()); err != nil {
		return classed(ClassCheck, err)
	}
	// The identity of the file that Check read through this descriptor.
	// Step 7 requires the published name to be this file.
	current.partialInfo = info
	return classed(ClassDestination, file.Sync())
}

// spaceWriter checks the free space before each block that it writes.
type spaceWriter struct {
	run     *run
	rules   spaceRules
	output  io.Writer
	total   uint64
	written uint64
	// blockLeft is the number of bytes that the last check covers.
	blockLeft uint64
	// failure is the error of the last failed check.
	failure error
}

func (writer *spaceWriter) check() error {
	remaining := uint64(0)
	if writer.total > writer.written {
		remaining = writer.total - writer.written
	}
	dataFree, err := writer.run.scheduler.hooks.DataFree(writer.run.scheduler.target.DataDir)
	if err != nil {
		return classed(ClassSpace, err)
	}
	destinationFree, err := writer.run.destination.FreeBytes()
	if err != nil {
		return classed(ClassDestination, err)
	}
	if err = writer.rules.checkBeforeWrite(dataFree, destinationFree, remaining, writer.run.sameDevice); err != nil {
		return classed(ClassSpace, err)
	}
	writer.blockLeft = writer.rules.block
	return nil
}

func (writer *spaceWriter) Write(content []byte) (int, error) {
	written := 0
	for written < len(content) {
		if writer.blockLeft == 0 {
			if err := writer.check(); err != nil {
				writer.failure = err
				return written, err
			}
		}
		chunk := content[written:]
		if uint64(len(chunk)) > writer.blockLeft {
			chunk = chunk[:writer.blockLeft]
		}
		count, err := writer.output.Write(chunk)
		written += count
		writer.written += uint64(count)   //nolint:gosec // A write count is not negative.
		writer.blockLeft -= uint64(count) //nolint:gosec // A write count is not negative.
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// Step 7: publish through the handle.
func (current *run) publish(ctx context.Context) (returnErr error) {
	defer func() {
		returnErr = errors.Join(returnErr, current.closePartialFile())
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := current.scheduler.point(ctx, PointPublish); err != nil {
		return err
	}
	final := archiveName(current.owner, current.stamp)
	if err := current.destination.Link(current.partial, final); err != nil {
		return classed(ClassDestination, fmt.Errorf("publish the scheduled Backup: %w", err))
	}
	current.published = final
	if err := current.checkPublished(final); err != nil {
		// The name stays in place as unresolved, and this run does not
		// delete it.
		current.unresolved = append(current.unresolved, final)
		return err
	}
	if err := current.destination.SyncDirectory(); err != nil {
		// The name stays in place as unresolved. Reconcile tries it again.
		current.unresolved = append(current.unresolved, final)
		return classed(ClassDestination, fmt.Errorf("sync the Backup directory: %w", err))
	}
	if err := current.destination.Remove(current.partial); err != nil {
		current.scheduler.logger.Warn(
			"remove the partial name of a published Backup",
			slog.String("component", "backup"), slog.String("archive", current.partial),
			slog.String("error", err.Error()),
		)
	} else {
		current.partial = ""
	}
	if err := current.checkConfiguredDir(); err != nil {
		return err
	}
	current.publishedAt = current.scheduler.clock.Now()
	return nil
}

// closePartialFile closes the descriptor that step 6 verified.
func (current *run) closePartialFile() error {
	if current.partialFile == nil {
		return nil
	}
	err := current.partialFile.Close()
	current.partialFile = nil
	return classed(ClassDestination, err)
}

// checkPublished requires the file under the published name to be the file
// that step 6 verified: the same file, by device and inode, as the
// descriptor that step 6 read and that is still open, with the size that
// step 6 verified. A file that replaced the partial name before the link
// fails it. The open descriptor keeps the inode of the verified file in
// use, so another file cannot get its number.
func (current *run) checkPublished(name string) error {
	if current.partialFile == nil || current.partialInfo == nil {
		return classed(ClassArchiveChanged, fmt.Errorf("publish %s: %w", name, errArchiveChanged))
	}
	verified, err := current.partialFile.Stat()
	if err != nil {
		return classed(ClassDestination, fmt.Errorf("inspect the verified Backup: %w", err))
	}
	info, err := current.destination.Lstat(name)
	if err != nil {
		return classed(ClassArchiveChanged, fmt.Errorf("inspect the published Backup: %w", err))
	}
	if !info.Mode().IsRegular() || !os.SameFile(verified, info) || info.Size() != current.partialInfo.Size() {
		return classed(ClassArchiveChanged, fmt.Errorf("publish %s: %w", name, errArchiveChanged))
	}
	current.publishedInfo = info
	return nil
}

// checkOwnPublished requires the archive that this run published to be
// the file that step 7 checked, with the size and the time in the record,
// before retention runs. On a difference the archive leaves the confirmed
// set, is reported as changed, and retention is skipped.
func (current *run) checkOwnPublished() error {
	info, err := current.destination.Lstat(current.published)
	confirmed := current.state.confirmedNames()[current.published]
	if err == nil && confirmed.sameFile(info) && os.SameFile(current.publishedInfo, info) {
		return nil
	}
	current.state.Confirmed = slices.DeleteFunc(slices.Clone(current.state.Confirmed), func(archive confirmedArchive) bool {
		return archive.Name == current.published
	})
	current.unresolved = append(current.unresolved, current.published)
	current.changed = append(current.changed, current.published)
	current.scheduler.observeChanged(current.changed)
	return classed(ClassArchiveChanged, fmt.Errorf("check %s before pruning: %w", current.published, errors.Join(errArchiveChanged, err)))
}

// checkConfiguredDir requires the configured path of the Backup directory
// to be the directory that the service started with. It follows a link in
// the configured path, so a link that points elsewhere now fails it.
func (current *run) checkConfiguredDir() error {
	target := current.scheduler.target
	identity, err := pathIdentity(target.configuredDir())
	if err != nil || identity != target.Identity {
		return classed(ClassDirectoryChanged, errDirectoryChanged)
	}
	return nil
}

// Step 8: record the published archive, remove the staging, and prune.
func (current *run) finish(ctx context.Context) error {
	target := current.scheduler.target
	manifest := current.prepared.Manifest()
	state := current.state
	state.Owner = current.owner
	state.Confirmed = append(state.Confirmed, confirmedArchive{
		Name: current.published, Stamp: current.stamp, Authority: manifest.Authority != nil,
		Size: current.publishedInfo.Size(), ModifiedAt: current.publishedInfo.ModTime(),
	})
	state.Last = &lastArchive{Name: current.published, SnapshotAt: current.stamp, PublishedAt: current.publishedAt}
	state = state.finished()
	err := current.section(ctx, PointFinishSection, func() error {
		if writeErr := writeRecord(target.DataDir, state, current.liveBeforeRename(ctx)); writeErr != nil {
			return classed(ClassState, writeErr)
		}
		current.state = state
		if liveErr := current.live(ctx); liveErr != nil {
			return liveErr
		}
		removeErr := os.RemoveAll(current.stagingPath)
		if removeErr == nil {
			current.stagingPath = ""
		}
		return nil
	})
	if err != nil {
		return err
	}
	current.scheduler.observeState(state)
	if pointErr := current.scheduler.point(ctx, PointPrune); pointErr != nil {
		return pointErr
	}
	// Pruning trusts the directory only while the configured path still
	// names it.
	if dirErr := current.checkConfiguredDir(); dirErr != nil {
		return dirErr
	}
	if changedErr := current.checkOwnPublished(); changedErr != nil {
		return changedErr
	}
	current.prune()
	return nil
}

// prune deletes the confirmed archives that retention does not keep. A
// failure is logged and reported and does not fail the run.
func (current *run) prune() {
	target := current.scheduler.target
	selection := pruneSelection(retentionInput{
		confirmed: current.state.Confirmed,
		published: current.published,
		protected: current.state.Protected,
		keepLast:  target.KeepLast,
		keepDays:  target.KeepDays,
	})
	confirmed := current.state.confirmedNames()
	var failures []string
	for _, name := range selection {
		// The file under the name must still be the file that a run
		// verified. A file that changed is reported and kept. A change
		// between this check and the Remove is not detected: the
		// standard library has no unlink of a checked file.
		info, statErr := current.destination.Lstat(name)
		if statErr != nil || !confirmed[name].sameFile(info) {
			current.changed = append(current.changed, name)
			current.scheduler.logger.Warn(
				"scheduled Backup archive changed; Beamers keeps it",
				slog.String("component", "backup"), slog.String("archive", name),
			)
			continue
		}
		if err := current.destination.Remove(name); err != nil {
			failures = append(failures, name)
			current.scheduler.logger.Warn(
				"prune a scheduled Backup",
				slog.String("component", "backup"), slog.String("archive", name),
				slog.String("error", err.Error()),
			)
		}
	}
	current.scheduler.observePrune(failures)
	current.scheduler.observeChanged(current.changed)
}

// cleanup runs after a failed run. It removes the partial file through the
// handle, records a published name that is not confirmed, and removes the
// staging in a gated section. A revoked admission refuses the section, so
// a run after a Restore, an upgrade or a shutdown changes nothing in the
// data directory.
func (current *run) cleanup(ctx context.Context) {
	if current.destination != nil && current.partial != "" {
		if err := current.destination.Remove(current.partial); err == nil {
			current.partial = ""
		}
	}
	if current.stagingPath == "" && len(current.unresolved) == 0 {
		return
	}
	// A cancel by browser staging or a failure does not revoke the
	// admission, so the cleanup still frees the staging.
	cleanupContext := context.WithoutCancel(ctx)
	err := current.section(cleanupContext, PointFailureSection, func() error {
		if current.stagingPath != "" {
			if liveErr := current.live(cleanupContext); liveErr != nil {
				return liveErr
			}
			if removeErr := os.RemoveAll(current.stagingPath); removeErr != nil {
				return removeErr
			}
			current.stagingPath = ""
		}
		if len(current.unresolved) == 0 || current.owner == "" {
			return nil
		}
		state := current.state
		state.Owner = current.owner
		state.Unresolved = append(state.Unresolved, current.unresolved...)
		state = state.finished()
		if liveErr := current.live(cleanupContext); liveErr != nil {
			return liveErr
		}
		if writeErr := writeRecord(current.scheduler.target.DataDir, state, current.liveBeforeRename(cleanupContext)); writeErr != nil {
			return writeErr
		}
		current.state = state
		current.scheduler.observeState(state)
		return nil
	})
	if err != nil {
		current.scheduler.logger.Warn(
			"scheduled Backup cleanup did not complete; the next run removes the staging",
			slog.String("component", "backup"), slog.String("error", err.Error()),
		)
	}
}

// ensureStagingRoot returns the staging root of the data directory, and
// creates it. It must be a real directory with mode 0700.
func ensureStagingRoot(dataDir string) (string, error) {
	root := filepath.Join(dataDir, StagingDirName)
	if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("create the Backup staging root: %w", err)
	}
	if err := checkStagingRoot(root); err != nil {
		return "", err
	}
	return root, nil
}

func checkStagingRoot(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect the Backup staging root: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errors.New("the Backup staging root is not a private directory: it must be a real directory with mode 0700")
	}
	return nil
}

// removeStaging removes the leftover staging of owner. Only children whose
// name is <owner>-<stamp> are removed. live is called immediately before
// each removal, so a revoked run removes nothing more.
func removeStaging(dataDir, owner string, live func() error) error {
	root := filepath.Join(dataDir, StagingDirName)
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := checkStagingRoot(root); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("list the Backup staging root: %w", err)
	}
	for _, entry := range entries {
		if !isStagingName(entry.Name(), owner) {
			continue
		}
		if liveErr := live(); liveErr != nil {
			return liveErr
		}
		if err = os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return fmt.Errorf("remove leftover Backup staging: %w", err)
		}
	}
	return nil
}

// snapshotDatabase takes the snapshot through a read-only handle of its
// own, under the snapshot time limit. The snapshot file is created first
// with mode 0600.
func snapshotDatabase(ctx context.Context, input snapshotInput) (returnErr error) {
	file, err := os.OpenFile(input.destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create the snapshot: %w", err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("create the snapshot: %w", err)
	}
	snapshotContext, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()
	source, err := store.OpenSnapshotSource(snapshotContext, input.dataDir)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, source.Close())
	}()
	if input.opened != nil {
		if openedErr := input.opened(snapshotContext, source); openedErr != nil {
			return openedErr
		}
	}
	return source.VacuumInto(snapshotContext, input.destination)
}

type snapshotInput struct {
	dataDir     string
	destination string
	opened      func(context.Context, *store.SnapshotSource) error
}

// measureInstallation measures the live database with its write-ahead log,
// the Attachment Store, and the free space of the data filesystem.
func measureInstallation(target Target, dataFree func(string) (uint64, error)) (spaceEstimate, error) {
	var estimate spaceEstimate
	for _, name := range []string{"beamers.db", "beamers.db-wal"} {
		size, err := diskspace.FileSize(filepath.Join(target.DataDir, name))
		if err != nil {
			return spaceEstimate{}, classed(ClassSpace, err)
		}
		if estimate.databaseBytes, err = checkedSum(estimate.databaseBytes, size); err != nil {
			return spaceEstimate{}, classed(ClassSpace, err)
		}
	}
	attachmentsBytes, err := diskspace.DirSize(target.AttachmentsDir)
	if err != nil {
		return spaceEstimate{}, classed(ClassSpace, err)
	}
	estimate.attachmentsBytes = attachmentsBytes
	if estimate.dataFree, err = dataFree(target.DataDir); err != nil {
		return spaceEstimate{}, classed(ClassSpace, err)
	}
	return estimate, nil
}

func sameRecord(first, second record) bool {
	if first.Owner != second.Owner || first.Protected != second.Protected ||
		len(first.Confirmed) != len(second.Confirmed) || len(first.Unresolved) != len(second.Unresolved) {
		return false
	}
	for index := range first.Confirmed {
		if first.Confirmed[index] != second.Confirmed[index] {
			return false
		}
	}
	for index := range first.Unresolved {
		if first.Unresolved[index] != second.Unresolved[index] {
			return false
		}
	}
	switch {
	case first.Last == nil || second.Last == nil:
		return first.Last == second.Last
	default:
		return first.Last.Name == second.Last.Name
	}
}
