package scheduledbackup

import (
	"context"
	"errors"
	"sync"
)

// ErrBrowserStaging means a browser Backup download or Restore upload
// stages files, so the scheduled Backup does not run.
var ErrBrowserStaging = errors.New("a browser Backup download or Restore upload is staging files")

// Exclusion keeps the scheduled Backup apart from the staging of browser
// Backups and Restore uploads. A browser handler registers before its first
// staging write and releases after its cleanup. Registering stops a running
// scheduled Backup. A scheduled Backup does not start while one is
// registered. The zero value is ready to use.
type Exclusion struct {
	mu      sync.Mutex
	staging int
	run     *exclusionRun
}

type exclusionRun struct {
	cancel context.CancelCauseFunc
}

// Register marks the start of browser staging and stops a running
// scheduled Backup. The caller calls release once its staging is removed.
// A nil Exclusion registers nothing.
func (exclusion *Exclusion) Register() (release func()) {
	if exclusion == nil {
		return func() {}
	}
	exclusion.mu.Lock()
	exclusion.staging++
	if exclusion.run != nil {
		exclusion.run.cancel(ErrBrowserStaging)
	}
	exclusion.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			exclusion.mu.Lock()
			exclusion.staging--
			exclusion.mu.Unlock()
		})
	}
}

// admit checks that no browser staging runs and installs cancel in the same
// critical section, so no handler can register between the two. done
// removes the run.
func (exclusion *Exclusion) admit(cancel context.CancelCauseFunc) (done func(), err error) {
	if exclusion == nil {
		return func() {}, nil
	}
	exclusion.mu.Lock()
	defer exclusion.mu.Unlock()
	if exclusion.staging > 0 {
		return nil, ErrBrowserStaging
	}
	run := &exclusionRun{cancel: cancel}
	exclusion.run = run
	return func() {
		exclusion.mu.Lock()
		if exclusion.run == run {
			exclusion.run = nil
		}
		exclusion.mu.Unlock()
	}, nil
}
