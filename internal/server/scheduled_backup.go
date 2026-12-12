package server

import (
	"context"
	"errors"
	"log/slog"

	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/scheduledbackup"
)

// errBackupGateClosed is the cause that cancels a scheduled run when a
// Restore, an upgrade or a shutdown closes the gate.
var errBackupGateClosed = errors.New("the installation closed the scheduled Backup gate")

// backupGate admits scheduled Backup runs on the current installation. It
// is the scheduledbackup.Gate of the application.
type backupGate struct {
	application *application
}

// backupToken is the admission of one scheduled run. Its fields other than
// cancel and installation are guarded by application.mu.
type backupToken struct {
	application  *application
	installation *operations.Installation
	cancel       context.CancelCauseFunc
	revoked      bool
}

// Admit admits one run with the checks of a host command: the installation
// is open and accepts changes. The token captures the installation.
func (gate backupGate) Admit(cancel context.CancelCauseFunc) (scheduledbackup.Token, error) {
	application := gate.application
	application.mu.Lock()
	defer application.mu.Unlock()
	if application.closing || application.maintenance || application.restoring ||
		application.upgradeApplying || application.rejectMutations ||
		!application.accepting || application.installation == nil ||
		application.installation.StartupError() != nil {
		return nil, scheduledbackup.ErrUnavailable
	}
	token := &backupToken{
		application:  application,
		installation: application.installation,
		cancel:       cancel,
	}
	if application.backupTokens == nil {
		application.backupTokens = make(map[*backupToken]struct{})
	}
	application.backupTokens[token] = struct{}{}
	return token, nil
}

// Enter opens a gated section. A token that a closed gate revoked stays
// revoked, also after the gate opens again.
func (token *backupToken) Enter(ctx context.Context) (func(), error) {
	application := token.application
	application.mu.Lock()
	defer application.mu.Unlock()
	if token.revoked {
		return nil, scheduledbackup.ErrRevoked
	}
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}
	if application.backupSections == 0 {
		application.backupSectionsDone = make(chan struct{})
	}
	application.backupSections++
	left := false
	return func() {
		application.mu.Lock()
		defer application.mu.Unlock()
		if left {
			return
		}
		left = true
		application.backupSections--
		if application.backupSections == 0 {
			close(application.backupSectionsDone)
		}
	}, nil
}

// Check refuses a revoked token or a done ctx without opening a section.
func (token *backupToken) Check(ctx context.Context) error {
	token.application.mu.Lock()
	defer token.application.mu.Unlock()
	if token.revoked {
		return scheduledbackup.ErrRevoked
	}
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	return nil
}

// SchemaVersion is the schema version of the admitted installation.
func (token *backupToken) SchemaVersion() int {
	return token.installation.SchemaVersion()
}

// Release ends the admission.
func (token *backupToken) Release() {
	token.application.mu.Lock()
	defer token.application.mu.Unlock()
	delete(token.application.backupTokens, token)
}

// closeBackupGateLocked revokes every live token and cancels its run. It
// returns a channel that is closed when no gated section is open. The
// caller holds application.mu and waits outside it.
func (application *application) closeBackupGateLocked() <-chan struct{} {
	for token := range application.backupTokens {
		token.revoked = true
		token.cancel(errBackupGateClosed)
		delete(application.backupTokens, token)
	}
	if application.backupSections == 0 {
		return closedChannel()
	}
	return application.backupSectionsDone
}

// startScheduledBackup starts the scheduler when the installation is open
// with no startup error.
func (application *application) startScheduledBackup() {
	if application.scheduledBackup == nil {
		return
	}
	application.mu.Lock()
	open := !application.closing && application.installation != nil &&
		application.installation.StartupError() == nil
	application.mu.Unlock()
	if open {
		application.scheduledBackup.Start()
	}
}

// stopScheduledBackup stops the scheduler and waits for it and its run
// until ctx ends. A run that is blocked on the Backup directory is left
// behind when ctx ends.
func (application *application) stopScheduledBackup(ctx context.Context) error {
	application.scheduledBackup.Stop()
	return application.scheduledBackup.Wait(ctx)
}

// newScheduledBackup makes the scheduler of the application, or nil when
// the scheduled Backup is off.
func (application *application) newScheduledBackup() (*scheduledbackup.Scheduler, error) {
	config := application.config
	if config.ScheduledBackup == nil {
		return nil, nil
	}
	logger := config.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return scheduledbackup.New(scheduledbackup.Input{
		Target:        *config.ScheduledBackup,
		Gate:          backupGate{application: application},
		Exclusion:     application.browserStaging,
		Configuration: backupConfiguration(config.Config),
		Clock:         config.ScheduledBackupClock,
		Logger:        logger,
		Hooks:         config.ScheduledBackupHooks,
	})
}
