package scheduledbackup

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
)

// ErrOwnerFile means the owner file of the data directory is not a regular
// file, or holds content that is not an owner. The scheduler stops, because
// a new owner would never prune the archives of the old one. The operator
// checks the file. Deleting it makes a new owner.
var ErrOwnerFile = errors.New("the Backup owner file does not hold a valid owner")

// loadOrCreateOwner returns the owner of the data directory, and creates it
// when the data directory has none. The owner names each archive that this
// installation writes, so retention never touches an archive of another
// installation. An ordinary error while the file is read is not
// ErrOwnerFile: the next run tries again. live is called before the new
// file is installed.
func loadOrCreateOwner(dataDir string, random io.Reader, live func() error) (string, error) {
	path := filepath.Join(dataDir, ownerFileName)
	content, err := readSmallFile(path, ownerHexLength+1)
	switch {
	case err == nil:
		owner, found := strings.CutSuffix(string(content), "\n")
		if !found || !validOwner(owner) {
			return "", ErrOwnerFile
		}
		return owner, nil
	case errors.Is(err, errNotRegular) || errors.Is(err, errTooLarge):
		return "", fmt.Errorf("%w: %w", ErrOwnerFile, err)
	case !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("read the Backup owner file: %w", err)
	}
	identifier := make([]byte, ownerHexLength/2)
	if _, err = io.ReadFull(random, identifier); err != nil {
		return "", fmt.Errorf("make a Backup owner: %w", err)
	}
	owner := hex.EncodeToString(identifier)
	if writeErr := writeFileAtomically(dataDir, ownerFileName, []byte(owner+"\n"), live); writeErr != nil {
		return "", writeErr
	}
	return owner, nil
}
