package operations

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// hostCommands executes host commands with one authentication service.
type hostCommands struct {
	authentication *auth.Service
}

// NewHostCommands returns the host commands of one authentication service.
// The caller must verify host authority before it calls a command.
func NewHostCommands(authentication *auth.Service) hostsocket.Commands {
	return hostCommands{authentication: authentication}
}

// hostCommandID returns a new Command ID. A host command is not retried, so
// each run is a command of its own.
func hostCommandID() string {
	return "host-" + rand.Text()
}

func (commands hostCommands) GrantAdministrator(
	ctx context.Context,
	hostUser string,
	request hostsocket.GrantRequest,
) (hostsocket.GrantResult, error) {
	granted, err := commands.authentication.Administrators().GrantAdministratorAsHost(
		ctx, auth.HostActor{User: hostUser}, request.Account, hostCommandID(),
	)
	if err != nil {
		return hostsocket.GrantResult{}, hostCommandError(err)
	}
	return hostsocket.GrantResult{Handle: granted.Handle, Name: granted.Name}, nil
}

func (commands hostCommands) RecoverAccount(
	ctx context.Context,
	hostUser string,
	request hostsocket.RecoverRequest,
) (hostsocket.RecoverResult, error) {
	issued, err := commands.authentication.Recovery().RecoverAsHost(
		ctx, auth.HostActor{User: hostUser}, request.Account, request.Create, hostCommandID(),
	)
	if err != nil {
		return hostsocket.RecoverResult{}, hostCommandError(err)
	}
	return hostsocket.RecoverResult{
		Token: issued.Token, ExpiresAt: issued.ExpiresAt,
		Handle: issued.Account.Handle, Created: issued.Created,
	}, nil
}

// hostCommandError marks degraded storage as a state in which the service
// cannot change authority.
func hostCommandError(err error) error {
	if errors.Is(err, auth.ErrStorageDegraded) {
		return errors.Join(hostsocket.ErrUnavailable, err)
	}
	return err
}

// ErrUnfinishedCutover means a Restore or an upgrade of the installation has
// not finished, so no change of authority is accepted.
var ErrUnfinishedCutover = errors.New(
	"a Restore or an upgrade is not finished: start the service, or cancel it, and run the command again",
)

// ErrNoHostAuthority means the user of this process does not own the data
// directory and is not root.
var ErrNoHostAuthority = errors.New(
	"host authority required: run the command as the user that owns the data directory, or as root",
)

// requireNoUnfinishedCutover refuses while a Restore journal or an upgrade
// journal exists for the data directory. The caller holds the installation
// lock.
func requireNoUnfinishedCutover(dataDir string) error {
	absolute, err := filepath.Abs(dataDir)
	if err != nil {
		return fmt.Errorf("resolve data directory: %w", err)
	}
	for _, journal := range []string{backup.RestoreJournalPath(absolute), upgradeJournalPath(absolute)} {
		_, statErr := os.Lstat(journal)
		switch {
		case statErr == nil:
			return ErrUnfinishedCutover
		case !errors.Is(statErr, os.ErrNotExist):
			return fmt.Errorf("inspect %s: %w", journal, statErr)
		}
	}
	return nil
}

// RunHostCommandOffline runs a host command while no service runs. It holds
// the installation lock, so it returns store.ErrInstallationInUse when a
// service owns the data directory. The caller then sends the command to that
// service. Host authority belongs to the user that owns the data directory,
// and to root. File permissions alone do not give it.
func RunHostCommandOffline(
	ctx context.Context,
	dataDir string,
	run func(ctx context.Context, commands hostsocket.Commands, hostUser string) error,
) (returnErr error) {
	ctx = systemactor.NewContext(ctx, systemactor.HostMaintenance)
	ctx, cancel := context.WithTimeout(ctx, hostsocket.CommandTimeout)
	defer cancel()
	if err := requireHostAuthority(dataDir); err != nil {
		return err
	}
	releaseAccess, err := store.HoldExclusiveAccess(dataDir)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, releaseAccess())
	}()
	// An unfinished Restore or upgrade can still replace or roll back the
	// database. A change of authority made now could be lost, so refuse, as
	// the service does in Maintenance Mode.
	if cutoverErr := requireNoUnfinishedCutover(dataDir); cutoverErr != nil {
		return cutoverErr
	}
	storage, err := store.Open(ctx, dataDir)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, storage.Close())
	}()
	if startupErr := storage.StartupError(); startupErr != nil {
		return startupErr
	}
	authentication, err := auth.New(storage, auth.DefaultConfig())
	if err != nil {
		return err
	}
	hostUser := hostsocket.UserName(uint32(os.Geteuid())) //nolint:gosec // A user ID is never negative.
	return run(ctx, NewHostCommands(authentication), hostUser)
}
