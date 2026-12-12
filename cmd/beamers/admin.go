package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/dotwaffle/beamers/internal/hostsocket"
	"github.com/dotwaffle/beamers/internal/operations"
	"github.com/dotwaffle/beamers/internal/store"
)

const adminUsage = `usage: beamers admin <command> [options]

Commands:
  grant    Give Administrator authority to an Account.
  recover  Issue a one-time setup token that replaces the credentials of an
           Account. With -create, make a new Administrator Account first.

These commands need host authority: run them as the user that runs the
service, or as root. They work while the service runs and while it is stopped.

Run "beamers admin <command> -h" for the options of a command.
`

func runAdmin(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, adminUsage)
		return errors.New("admin needs a command")
	}
	switch args[0] {
	case "grant":
		return runAdminGrant(ctx, args[1:], stdout, stderr)
	case "recover":
		return runAdminRecover(ctx, args[1:], stdout, stderr)
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, adminUsage)
		return nil
	default:
		_, _ = fmt.Fprint(stderr, adminUsage)
		return fmt.Errorf("unknown admin command %q", args[0])
	}
}

// adminTarget holds the options that each admin command takes.
type adminTarget struct {
	dataDir string
	account string
}

func parseAdminTarget(flags *flag.FlagSet, args []string) (adminTarget, error) {
	var target adminTarget
	flags.StringVar(&target.dataDir, "data-dir", "", "installation data directory")
	flags.StringVar(&target.account, "account", "", "handle of the Account")
	if err := flags.Parse(args); err != nil {
		return adminTarget{}, err
	}
	switch {
	case flags.NArg() != 0:
		return adminTarget{}, fmt.Errorf("admin %s accepts no positional arguments", flags.Name())
	case target.dataDir == "":
		return adminTarget{}, errors.New("-data-dir is required")
	case target.account == "":
		return adminTarget{}, errors.New("-account is required")
	}
	return target, nil
}

// runHostCommand runs a host command. It runs the command itself when it can
// take the installation lock. When a service holds the lock, it sends the
// command to that service, which verifies the user of this process.
func runHostCommand[T any](
	ctx context.Context,
	dataDir string,
	offline func(ctx context.Context, commands hostsocket.Commands, hostUser string) (T, error),
	online func(ctx context.Context, client *hostsocket.Client) (T, error),
) (T, error) {
	var result T
	err := operations.RunHostCommandOffline(ctx, dataDir, func(
		ctx context.Context,
		commands hostsocket.Commands,
		hostUser string,
	) error {
		var runErr error
		result, runErr = offline(ctx, commands, hostUser)
		return runErr
	})
	if !errors.Is(err, store.ErrInstallationInUse) {
		return result, err
	}
	result, err = online(ctx, hostsocket.NewClient(dataDir))
	if errors.Is(err, hostsocket.ErrNotServing) {
		return result, fmt.Errorf(
			"the installation is in use, and %w: stop the service and run the command again", err,
		)
	}
	return result, err
}

func runAdminGrant(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("grant", flag.ContinueOnError)
	flags.SetOutput(stderr)
	target, err := parseAdminTarget(flags, args)
	if err != nil {
		return err
	}
	request := hostsocket.GrantRequest{Account: target.account}
	granted, err := runHostCommand(ctx, target.dataDir,
		func(ctx context.Context, commands hostsocket.Commands, hostUser string) (hostsocket.GrantResult, error) {
			return commands.GrantAdministrator(ctx, hostUser, request)
		},
		func(ctx context.Context, client *hostsocket.Client) (hostsocket.GrantResult, error) {
			return client.GrantAdministrator(ctx, request)
		},
	)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(
		stdout,
		"%s is now an Administrator. Each session of the Account is signed out.\n",
		granted.Handle,
	)
	return err
}

func runAdminRecover(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("recover", flag.ContinueOnError)
	flags.SetOutput(stderr)
	create := flags.Bool("create", false, "create a new Administrator Account with this handle")
	target, err := parseAdminTarget(flags, args)
	if err != nil {
		return err
	}
	request := hostsocket.RecoverRequest{Account: target.account, Create: *create}
	issued, err := runHostCommand(ctx, target.dataDir,
		func(ctx context.Context, commands hostsocket.Commands, hostUser string) (hostsocket.RecoverResult, error) {
			return commands.RecoverAccount(ctx, hostUser, request)
		},
		func(ctx context.Context, client *hostsocket.Client) (hostsocket.RecoverResult, error) {
			return client.RecoverAccount(ctx, request)
		},
	)
	if err != nil {
		return err
	}
	// The token goes only to the terminal that ran the command. It is not
	// logged, and it cannot be shown again.
	_, err = fmt.Fprintf(stdout, `Setup token for %s:

  %s

It works once, until %s.
Open /host-setup on the Crew interface, enter the token, and set a password.
That replaces each credential of the Account and signs out each session.
`,
		issued.Handle, issued.Token, issued.ExpiresAt.UTC().Format(time.RFC1123),
	)
	return err
}
