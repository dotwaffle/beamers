// Package scheduledbackup runs the scheduled Backup of ADR 0063: a
// Full-Fidelity or Sanitized Backup on an interval, written to a directory
// that the host configures, while the service serves.
package scheduledbackup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ResolvePath returns the form of path that Beamers compares: absolute,
// with the links of its longest existing ancestor resolved, and with the
// missing components appended. An error other than a missing component,
// such as a link that points nowhere, is returned.
func ResolvePath(path string) (string, error) {
	if path == "" {
		return "", errors.New("path is empty")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("make %s absolute: %w", path, err)
	}
	existing := absolute
	var missing []string
	for {
		_, statErr := os.Lstat(existing)
		if statErr == nil {
			break
		}
		if !errors.Is(statErr, fs.ErrNotExist) {
			return "", fmt.Errorf("resolve %s: %w", path, statErr)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("resolve %s: no component exists", path)
		}
		missing = append(missing, filepath.Base(existing))
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	for _, component := range slices.Backward(missing) {
		resolved = filepath.Join(resolved, component)
	}
	return resolved, nil
}

// Inside reports whether path is directory or a path below it. Both paths
// must be resolved.
func Inside(directory, path string) bool {
	relative, err := filepath.Rel(directory, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// Overlaps reports whether one resolved path is equal to the other, inside
// it, or a parent of it.
func Overlaps(first, second string) bool {
	return Inside(first, second) || Inside(second, first)
}
