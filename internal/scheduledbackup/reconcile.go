package scheduledbackup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/dotwaffle/beamers/internal/backup"
)

// reconcileResult is the record after reconcile, the names that failed,
// and the confirmed names whose file changed.
type reconcileResult struct {
	state   record
	failed  map[string]error
	changed []string
}

// errArchiveChanged means the file under a confirmed name is not the file
// that a run verified. The run that finds it does not delete it.
var errArchiveChanged = errors.New("the file under the name is not the archive that was verified")

// reconcile confirms the final names of owner in the Backup directory that
// the record does not cover. It runs outside gated sections: it reads the
// Backup directory through the handle and writes nothing in the data
// directory. A confirmed name whose file changed, and a name that fails any
// check, becomes unresolved and is not deleted while it is unresolved. The
// next run checks it again, so a valid archive under the name can be
// confirmed then. A confirmed name with no identity, from a record of
// version 1, is verified again.
func reconcile(ctx context.Context, destination Destination, owner string, previous record) (reconcileResult, error) {
	names, err := destination.List()
	if err != nil {
		return reconcileResult{}, fmt.Errorf("list the Backup directory: %w", err)
	}
	onDisk := make(map[string]time.Time)
	for _, name := range names {
		if stamp, found := parseArchiveName(name, owner); found {
			onDisk[name] = stamp
		}
	}
	result := reconcileResult{failed: make(map[string]error)}
	known := make(map[string]confirmedArchive)
	if previous.Owner == owner {
		for name, archive := range previous.confirmedNames() {
			if _, exists := onDisk[name]; !exists || !archive.hasIdentity() {
				continue
			}
			info, statErr := destination.Lstat(name)
			if statErr != nil || !archive.sameFile(info) {
				result.failed[name] = errors.Join(errArchiveChanged, statErr)
				result.changed = append(result.changed, name)
				continue
			}
			known[name] = archive
		}
	}
	examine := make([]string, 0, len(onDisk))
	for name := range onDisk {
		_, confirmed := known[name]
		_, changed := result.failed[name]
		if !confirmed && !changed {
			examine = append(examine, name)
		}
	}
	slices.Sort(examine)
	slices.Sort(result.changed)
	var confirmedNow []confirmedArchive
	for _, name := range examine {
		archive, confirmErr := confirmArchive(ctx, destination, name, onDisk[name])
		if confirmErr != nil {
			result.failed[name] = confirmErr
			continue
		}
		confirmedNow = append(confirmedNow, archive)
	}
	if len(confirmedNow) > 0 {
		if syncErr := destination.SyncDirectory(); syncErr != nil {
			for _, archive := range confirmedNow {
				result.failed[archive.Name] = fmt.Errorf("sync the Backup directory: %w", syncErr)
			}
			confirmedNow = nil
		}
	}
	state := record{Owner: owner, Confirmed: confirmedNow}
	for _, archive := range known {
		state.Confirmed = append(state.Confirmed, archive)
	}
	for name := range result.failed {
		state.Unresolved = append(state.Unresolved, name)
	}
	if previous.Owner == owner {
		state.Last = previous.Last
	}
	state = state.finished()
	result.state = state
	return result, nil
}

// confirmArchive verifies one published archive through the handle, checks
// that its stamp is the created_at of its Manifest, and syncs it. The name
// must be a regular file, not a link, and the file that it opens must be
// the file that it names. It returns the confirmed archive with the
// identity of the file that it verified.
func confirmArchive(ctx context.Context, destination Destination, name string, stamp time.Time) (confirmedArchive, error) {
	if err := ctx.Err(); err != nil {
		return confirmedArchive{}, err
	}
	named, err := destination.Lstat(name)
	if err != nil {
		return confirmedArchive{}, fmt.Errorf("inspect %s: %w", name, err)
	}
	if !named.Mode().IsRegular() {
		return confirmedArchive{}, fmt.Errorf("%s is not a regular file", name)
	}
	file, err := destination.Open(name)
	if err != nil {
		return confirmedArchive{}, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() {
		_ = file.Close()
	}()
	info, err := file.Stat()
	if err != nil {
		return confirmedArchive{}, fmt.Errorf("inspect %s: %w", name, err)
	}
	if !os.SameFile(named, info) {
		return confirmedArchive{}, fmt.Errorf("%s: %w", name, errArchiveChanged)
	}
	manifest, err := backup.VerifyReader(ctx, file, info.Size())
	if err != nil {
		return confirmedArchive{}, fmt.Errorf("verify %s: %w", name, err)
	}
	if !stampOf(manifest.CreatedAt).Equal(stamp) {
		return confirmedArchive{}, fmt.Errorf("%s: %w", name, errStampMismatch)
	}
	if err = file.Sync(); err != nil {
		return confirmedArchive{}, fmt.Errorf("sync %s: %w", name, err)
	}
	return confirmedArchive{
		Name: name, Stamp: stamp, Authority: manifest.Authority != nil,
		Size: info.Size(), ModifiedAt: info.ModTime(),
	}, nil
}

var errStampMismatch = errors.New("the stamp in the name is not the snapshot time in the Manifest")
