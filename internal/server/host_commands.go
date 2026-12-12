package server

import (
	"context"
	"errors"

	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/operations"
)

// beginHostCommand admits one host command on the current installation and
// tracks it as a request. A Restore, an upgrade or a shutdown cancels each
// tracked request and waits for it before it closes storage, so a host
// command cannot commit during Maintenance Mode or after storage closes.
//
// It refuses while the installation cannot change authority: storage did not
// start, or the installation is in Maintenance Mode. ADR 0066 sets this limit.
// The caller must call the returned function when the command returns.
func (application *application) beginHostCommand(
	ctx context.Context,
) (context.Context, hostsocket.Commands, func(), error) {
	application.mu.Lock()
	defer application.mu.Unlock()
	if application.closing || application.maintenance || application.restoring || application.rejectMutations ||
		!application.accepting || application.installation == nil ||
		application.installation.StartupError() != nil {
		return nil, nil, nil, hostsocket.ErrUnavailable
	}
	if application.active == 0 {
		application.drained = make(chan struct{})
	}
	application.active++
	application.nextRequest++
	id := application.nextRequest
	commandContext, cancel := context.WithCancelCause(ctx)
	application.cancels[id] = cancel
	commands := operations.NewHostCommands(application.installation.Authentication())
	finish := func() {
		cancel(nil)
		application.mu.Lock()
		delete(application.cancels, id)
		application.finishRequestLocked()
		application.mu.Unlock()
	}
	return commandContext, commands, finish, nil
}

// GrantAdministrator executes a host grant on the current installation.
func (application *application) GrantAdministrator(
	ctx context.Context,
	hostUser string,
	request hostsocket.GrantRequest,
) (hostsocket.GrantResult, error) {
	ctx, commands, finish, err := application.beginHostCommand(ctx)
	if err != nil {
		return hostsocket.GrantResult{}, err
	}
	defer finish()
	return commands.GrantAdministrator(ctx, hostUser, request)
}

// RecoverAccount executes a host recovery on the current installation.
func (application *application) RecoverAccount(
	ctx context.Context,
	hostUser string,
	request hostsocket.RecoverRequest,
) (hostsocket.RecoverResult, error) {
	ctx, commands, finish, err := application.beginHostCommand(ctx)
	if err != nil {
		return hostsocket.RecoverResult{}, err
	}
	defer finish()
	return commands.RecoverAccount(ctx, hostUser, request)
}

// listenForHostCommands starts or moves the host socket. A failure does not
// stop the service: the operator can still stop the service and run the host
// command offline.
func (application *application) listenForHostCommands(ctx context.Context) {
	if application.hostSocket == nil {
		return
	}
	// Hold the lifecycle state while the socket starts. A shutdown sets
	// closing under the same lock and stops the socket after it, so no socket
	// can start after a shutdown stopped it.
	application.mu.Lock()
	// An installation that did not start accepts no host command, and the
	// service must not write to a data directory that is not initialized.
	// A Restore or an upgrade that is in progress stopped the socket and
	// starts it again when it completes. A start that an earlier Restore
	// delayed must not undo that stop.
	if application.closing || application.restoring || application.upgradeApplying ||
		application.installation == nil || application.installation.StartupError() != nil {
		application.mu.Unlock()
		return
	}
	err := application.hostSocket.Listen(ctx)
	application.mu.Unlock()
	switch {
	case err == nil:
	case errors.Is(err, hostsocket.ErrUnsupported):
		application.config.Logger.Info(
			"host commands need a stopped service on this platform", "component", "host",
		)
	default:
		application.config.Logger.Warn(
			"host socket unavailable; stop the service to run a host command",
			"component", "host", "error", err,
		)
	}
}

// closeHostSocket stops the host socket before this process releases the
// installation lock. A later listenForHostCommands starts it again.
func (application *application) closeHostSocket() {
	if application.hostSocket == nil {
		return
	}
	if err := application.hostSocket.Close(); err != nil {
		application.config.Logger.Warn("close host socket", "component", "host", "error", err)
	}
}
