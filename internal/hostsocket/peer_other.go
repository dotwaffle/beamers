//go:build !linux

package hostsocket

import "net"

const peerCredentialsSupported = false

// peerUser reports no user, so each peer is refused.
func peerUser(net.Conn) (uint32, bool) {
	return 0, false
}
