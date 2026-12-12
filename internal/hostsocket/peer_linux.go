package hostsocket

import (
	"net"
	"syscall"
)

const peerCredentialsSupported = true

// peerUser returns the user that the kernel recorded for the process that
// connected. The peer cannot choose this value.
func peerUser(connection net.Conn) (uint32, bool) {
	unixConnection, ok := connection.(*net.UnixConn)
	if !ok {
		return 0, false
	}
	raw, err := unixConnection.SyscallConn()
	if err != nil {
		return 0, false
	}
	var credentials *syscall.Ucred
	var credentialsErr error
	if controlErr := raw.Control(func(descriptor uintptr) {
		credentials, credentialsErr = syscall.GetsockoptUcred(
			int(descriptor),
			syscall.SOL_SOCKET,
			syscall.SO_PEERCRED,
		)
	}); controlErr != nil || credentialsErr != nil || credentials == nil {
		return 0, false
	}
	return credentials.Uid, true
}
