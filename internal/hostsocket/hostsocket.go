// Package hostsocket carries host commands between the host command line and
// a running service.
//
// The service listens on a Unix-domain socket in its data directory. The
// kernel names the user of each peer, and the service accepts only its own
// user and root. The host command line connects to the socket when the
// service holds the installation lock, so a host command never bypasses the
// lock. ADR 0066 decides this.
package hostsocket

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"time"
)

const (
	// socketName is the name of the socket file in the data directory.
	socketName = "host.sock"
	// CommandTimeout is the deadline of one host command, on the service and
	// on the command line when no service runs.
	CommandTimeout = 10 * time.Second
	// connectionTimeout is the deadline of one connection, for the service
	// and for the command line.
	connectionTimeout = 20 * time.Second
	// maxRequestBytes bounds the body of one request.
	maxRequestBytes = 4 << 10

	grantPath   = "/admin/grant"
	recoverPath = "/admin/recover"
)

var (
	// ErrNotServing means no service listens on the socket of this data
	// directory.
	ErrNotServing = errors.New("no running service accepts host commands for this data directory")
	// ErrUnsupported means this platform cannot verify the user of a peer, so
	// the service does not listen for host commands.
	ErrUnsupported = errors.New("host commands to a running service are not supported on this platform")
	// ErrUnavailable means the service cannot change authority now: storage
	// is unavailable or degraded, or the installation is in Maintenance Mode.
	ErrUnavailable = errors.New("the service cannot change authority now")
)

// Path returns the path of the socket for a data directory.
func Path(dataDir string) string {
	return filepath.Join(dataDir, socketName)
}

// GrantRequest names the Account that gets Administrator authority.
type GrantRequest struct {
	Account string `json:"account"`
}

// GrantResult describes the Account that got Administrator authority.
type GrantResult struct {
	Handle string `json:"handle"`
	Name   string `json:"name"`
}

// RecoverRequest names the Account that a host recovery targets. Create asks
// for a new Administrator Account with that name.
type RecoverRequest struct {
	Account string `json:"account"`
	Create  bool   `json:"create"`
}

// RecoverResult carries a Host Setup Token to the terminal that asked for it.
type RecoverResult struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	Handle    string    `json:"handle"`
	Created   bool      `json:"created"`
}

// Commands executes host commands. The caller has already verified host
// authority, and hostUser names the operating-system user for the Audit Entry.
type Commands interface {
	GrantAdministrator(ctx context.Context, hostUser string, request GrantRequest) (GrantResult, error)
	RecoverAccount(ctx context.Context, hostUser string, request RecoverRequest) (RecoverResult, error)
}

// Supported reports whether this platform can verify the user of a peer. A
// service on a platform that cannot does not listen for host commands.
func Supported() bool {
	return peerCredentialsSupported
}

// UserName describes an operating-system user for an Audit Entry and a
// Command Receipt. It gives only the number that the kernel verified. A name
// lookup can wait on a directory service, and a host command has a deadline.
func UserName(uid uint32) string {
	return "uid " + strconv.FormatUint(uint64(uid), 10)
}

// CommandError is a refusal that the service reports to the command line.
type CommandError struct {
	Message string `json:"error"`
}

// Error returns the message of the refusal.
func (refusal *CommandError) Error() string {
	return refusal.Message
}
