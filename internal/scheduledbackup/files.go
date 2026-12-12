package scheduledbackup

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// writeFileAtomically writes content to name in directory: a temporary
// file, sync, rename, and directory sync. live, when it is not nil, is
// called before the rename. An error from it stops the write and removes
// the temporary file, so a run that lost its admission while it wrote does
// not replace the file. The caller checks its admission before the call.
func writeFileAtomically(directory, name string, content []byte, live func() error) (returnErr error) {
	if live == nil {
		live = func() error { return nil }
	}
	temporary, err := os.CreateTemp(directory, name+"-*")
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	temporaryPath := temporary.Name()
	defer func() {
		if returnErr != nil {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err = temporary.Chmod(0o600); err == nil {
		_, err = temporary.Write(content)
	}
	if err == nil {
		err = temporary.Sync()
	}
	if err = errors.Join(err, temporary.Close()); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if liveErr := live(); liveErr != nil {
		return liveErr
	}
	if err = os.Rename(temporaryPath, filepath.Join(directory, name)); err != nil {
		return fmt.Errorf("install %s: %w", name, err)
	}
	if err = syncDirectory(directory); err != nil {
		return fmt.Errorf("sync %s: %w", name, err)
	}
	return nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path) //nolint:gosec // A directory of this installation.
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

// Errors of readSmallFile that prove the file itself is wrong, apart from an
// ordinary I/O error.
var (
	errNotRegular = errors.New("not a regular file")
	errTooLarge   = errors.New("too large")
)

// readSmallFile reads a regular file of at most limit bytes. A link or
// another kind of file is refused with errNotRegular, and a larger file
// with errTooLarge.
func readSmallFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), errNotRegular)
	}
	file, err := os.Open(path) //nolint:gosec // A fixed name in the data directory.
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = file.Close()
	}()
	content, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > limit {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), errTooLarge)
	}
	return content, nil
}
