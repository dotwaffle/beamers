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

// ErrOwnerFile means the owner file of the data directory holds content
// that is not an owner. The scheduler stops. The operator deletes the file
// to get a new owner.
var ErrOwnerFile = errors.New("the Backup owner file is damaged: delete it to make a new owner")

// loadOrCreateOwner returns the owner of the data directory, and creates it
// when the data directory has none. The owner names each archive that this
// installation writes, so retention never touches an archive of another
// installation.
func loadOrCreateOwner(dataDir string, random io.Reader) (string, error) {
	path := filepath.Join(dataDir, ownerFileName)
	content, err := readSmallFile(path, ownerHexLength+1)
	switch {
	case err == nil:
		owner, found := strings.CutSuffix(string(content), "\n")
		if !found || !validOwner(owner) {
			return "", ErrOwnerFile
		}
		return owner, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("%w: %w", ErrOwnerFile, err)
	}
	identifier := make([]byte, ownerHexLength/2)
	if _, err = io.ReadFull(random, identifier); err != nil {
		return "", fmt.Errorf("make a Backup owner: %w", err)
	}
	owner := hex.EncodeToString(identifier)
	if writeErr := writeFileAtomically(dataDir, ownerFileName, []byte(owner+"\n")); writeErr != nil {
		return "", writeErr
	}
	return owner, nil
}
