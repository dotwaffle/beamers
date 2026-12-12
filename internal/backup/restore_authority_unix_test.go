//go:build unix

package backup

import (
	"syscall"
	"testing"
	"time"
)

// TestWriteStagedAuthoritySetsTheModesWhateverTheUmask proves that the
// directory and the files get their modes from Chmod, not from the umask.
func TestWriteStagedAuthoritySetsTheModesWhateverTheUmask(t *testing.T) {
	authority := writeTestAuthority(t, t.TempDir(), time.Now())
	staged := t.TempDir()
	previous := syscall.Umask(0o277)
	err := writeStagedAuthority(staged, authority.parts, syncDirectory)
	syscall.Umask(previous)
	if err != nil {
		t.Fatalf("write staged authority with umask 0277: %v", err)
	}
	requireInstalledAuthority(t, staged, authority)
}
