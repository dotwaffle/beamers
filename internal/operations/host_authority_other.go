//go:build !unix

package operations

// requireHostAuthority accepts the user of this process. This platform has no
// file owner to compare with, so access to the data directory decides.
func requireHostAuthority(string) error {
	return nil
}
