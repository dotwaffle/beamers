//go:build unix

package operations

import (
	"fmt"
	"os"
	"syscall"
)

// requireHostAuthority refuses unless the user of this process owns the data
// directory or is root. ADR 0066 gives host authority to the user that runs
// the service, and that user owns the data directory.
func requireHostAuthority(dataDir string) error {
	user := os.Geteuid()
	if user == 0 {
		return nil
	}
	found, err := os.Stat(dataDir)
	if err != nil {
		return fmt.Errorf("inspect data directory: %w", err)
	}
	status, ok := found.Sys().(*syscall.Stat_t)
	if !ok || int(status.Uid) != user {
		return ErrNoHostAuthority
	}
	return nil
}
