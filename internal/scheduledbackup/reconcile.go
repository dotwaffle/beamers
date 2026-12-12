package scheduledbackup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/dotwaffle/beamers/internal/backup"
)

// reconcileResult is the record after reconcile and the names that failed.
type reconcileResult struct {
	state  record
	failed map[string]error
}

// reconcile confirms the final names of owner in the Backup directory that
// the record does not cover. It runs outside gated sections: it reads the
// Backup directory through the handle and writes nothing in the data
// directory. A name that fails any check stays unresolved and is never
// deleted.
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
	known := make(map[string]confirmedArchive)
	if previous.Owner == owner {
		for name, archive := range previous.confirmedNames() {
			if _, exists := onDisk[name]; exists {
				known[name] = archive
			}
		}
	}
	examine := make([]string, 0, len(onDisk))
	for name := range onDisk {
		if _, confirmed := known[name]; !confirmed {
			examine = append(examine, name)
		}
	}
	slices.Sort(examine)
	result := reconcileResult{failed: make(map[string]error)}
	var confirmedNow []confirmedArchive
	for _, name := range examine {
		authority, confirmErr := confirmArchive(ctx, destination, name, onDisk[name])
		if confirmErr != nil {
			result.failed[name] = confirmErr
			continue
		}
		confirmedNow = append(confirmedNow, confirmedArchive{Name: name, Stamp: onDisk[name], Authority: authority})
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
// that its stamp is the created_at of its Manifest, and syncs it. It
// returns whether the archive holds an authority entry.
func confirmArchive(ctx context.Context, destination Destination, name string, stamp time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	file, err := destination.Open(name)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() {
		_ = file.Close()
	}()
	info, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file", name)
	}
	manifest, err := backup.VerifyReader(ctx, file, info.Size())
	if err != nil {
		return false, fmt.Errorf("verify %s: %w", name, err)
	}
	if !stampOf(manifest.CreatedAt).Equal(stamp) {
		return false, fmt.Errorf("%s: %w", name, errStampMismatch)
	}
	if err = file.Sync(); err != nil {
		return false, fmt.Errorf("sync %s: %w", name, err)
	}
	return manifest.Authority != nil, nil
}

var errStampMismatch = errors.New("the stamp in the name is not the snapshot time in the Manifest")
