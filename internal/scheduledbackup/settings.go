package scheduledbackup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// MinimumInterval is the shortest interval that the service accepts.
const MinimumInterval = time.Minute

// Defaults of the flags of the scheduled Backup.
const (
	DefaultInterval = 15 * time.Minute
	DefaultKeepLast = 8
	DefaultKeepDays = 7
)

// Reserved names in the data directory. The Attachment Store and the Backup
// directory must not overlap them.
const (
	// StagingDirName is the directory of the snapshots that runs stage.
	StagingDirName = ".beamers-backup-staging"
	// TLSDirName is the directory of the local certificate authority.
	TLSDirName = "tls"
)

// Settings are the host settings of the scheduled Backup. A zero Dir turns
// the scheduled Backup off.
type Settings struct {
	Dir       string
	Interval  time.Duration
	Sanitized bool
	KeepLast  int
	KeepDays  int
}

// Identity is the device and inode of a directory.
type Identity struct {
	Device uint64
	Inode  uint64
}

// Target is a validated Backup directory and the installation that it
// serves. Settings.Dir, DataDir and AttachmentsDir are resolved.
type Target struct {
	Settings
	// ConfiguredDir is the Backup directory as the host configured it,
	// made absolute, with its links kept. Each run opens the directory
	// through it and checks its identity again before it reports success
	// and before it prunes, so a link that points to another directory
	// later fails the run.
	ConfiguredDir  string
	DataDir        string
	AttachmentsDir string
	// Identity is the device and inode of the Backup directory at startup.
	// Each run requires the same directory.
	Identity Identity
	// UID is the user that must own the Backup directory.
	UID int
}

// ValidateInput is what Validate checks: the settings and the roots of the
// installation, as configured.
type ValidateInput struct {
	Settings       Settings
	DataDir        string
	AttachmentsDir string
	// UID is the user of the service.
	UID int
}

// Validate checks the settings of the scheduled Backup at startup. Each
// error is a refusal to start.
func Validate(input ValidateInput) (Target, error) {
	settings := input.Settings
	switch {
	case settings.Dir == "":
		return Target{}, errors.New("the scheduled Backup needs a Backup directory")
	case settings.Interval < MinimumInterval:
		return Target{}, fmt.Errorf("the Backup interval must be at least %s", MinimumInterval)
	case settings.KeepLast < 1:
		return Target{}, errors.New("the Backup keep-last count must be at least 1")
	case settings.KeepDays < 0:
		return Target{}, errors.New("the Backup keep-days count must not be negative")
	}
	target, err := resolveTarget(input)
	if err != nil {
		return Target{}, err
	}
	identity, err := ownedPrivateDirectory(target.Dir, input.UID)
	if err != nil {
		return Target{}, err
	}
	target.Identity = identity
	if layoutErr := checkLayout(target); layoutErr != nil {
		return Target{}, layoutErr
	}
	return target, nil
}

func resolveTarget(input ValidateInput) (Target, error) {
	target := Target{Settings: input.Settings, UID: input.UID}
	var err error
	if target.DataDir, err = ResolvePath(input.DataDir); err != nil {
		return Target{}, fmt.Errorf("resolve the data directory: %w", err)
	}
	attachmentsDir := input.AttachmentsDir
	if attachmentsDir == "" {
		attachmentsDir = filepath.Join(input.DataDir, "attachments")
	}
	if target.AttachmentsDir, err = ResolvePath(attachmentsDir); err != nil {
		return Target{}, fmt.Errorf("resolve the Attachment Store: %w", err)
	}
	if target.ConfiguredDir, err = filepath.Abs(input.Settings.Dir); err != nil {
		return Target{}, fmt.Errorf("make the Backup directory absolute: %w", err)
	}
	if target.Dir, err = ResolvePath(input.Settings.Dir); err != nil {
		return Target{}, fmt.Errorf("resolve the Backup directory: %w", err)
	}
	return target, nil
}

// ownedPrivateDirectory requires a directory that uid owns and that gives
// no access to group or other. It returns its identity.
func ownedPrivateDirectory(path string, uid int) (Identity, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Identity{}, fmt.Errorf("the Backup directory %s does not exist", path)
	}
	if err != nil {
		return Identity{}, fmt.Errorf("inspect the Backup directory: %w", err)
	}
	return checkDirectoryInfo(path, info, uid)
}

func checkDirectoryInfo(path string, info fs.FileInfo, uid int) (Identity, error) {
	if !info.IsDir() {
		return Identity{}, fmt.Errorf("the Backup directory %s is not a directory", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Identity{}, errors.New("the Backup directory has no owner on this platform")
	}
	if int64(stat.Uid) != int64(uid) {
		return Identity{}, fmt.Errorf("the Backup directory %s does not belong to the service user", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return Identity{}, fmt.Errorf(
			"the Backup directory %s gives access to group or other users: set mode 0700",
			path,
		)
	}
	return identityOf(stat), nil
}

func identityOf(stat *syscall.Stat_t) Identity {
	return Identity{Device: uint64(stat.Dev), Inode: uint64(stat.Ino)} //nolint:unconvert // Dev is not uint64 on each platform.
}

// checkLayout refuses a Backup directory that overlaps the data directory
// or the Attachment Store, by path or by identity, and an Attachment Store
// that overlaps a reserved name of the data directory.
func checkLayout(target Target) error {
	for _, root := range []struct{ name, path string }{
		{"the data directory", target.DataDir},
		{"the Attachment Store", target.AttachmentsDir},
	} {
		if Overlaps(target.Dir, root.path) {
			return fmt.Errorf("the Backup directory must not be inside, equal to, or a parent of %s", root.name)
		}
	}
	if err := CheckAttachmentStore(target.DataDir, target.AttachmentsDir, StagingDirName, TLSDirName); err != nil {
		return err
	}
	for _, path := range []string{
		target.DataDir,
		target.AttachmentsDir,
		filepath.Join(target.DataDir, TLSDirName),
		filepath.Join(target.DataDir, StagingDirName),
	} {
		identity, found, err := directoryIdentity(path)
		if err != nil {
			return err
		}
		if found && identity == target.Identity {
			return fmt.Errorf("the Backup directory is the same directory as %s", path)
		}
	}
	return nil
}

// CheckAttachmentStore refuses an Attachment Store that is inside, equal to,
// or a parent of a reserved name of the data directory. Both paths must be
// resolved.
func CheckAttachmentStore(dataDir, attachmentsDir string, reserved ...string) error {
	for _, name := range reserved {
		if Overlaps(attachmentsDir, filepath.Join(dataDir, name)) {
			return fmt.Errorf(
				"the Attachment Store must not be inside, equal to, or a parent of the %s directory of the data directory",
				name,
			)
		}
	}
	return nil
}

func directoryIdentity(path string) (Identity, bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Identity{}, false, nil
	}
	if err != nil {
		return Identity{}, false, fmt.Errorf("inspect %s: %w", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Identity{}, false, errors.New("directory identity is not available on this platform")
	}
	return identityOf(stat), true, nil
}

// configuredDir is the path through which a run reaches the Backup
// directory. A Target that Validate did not make has only Dir.
func (target Target) configuredDir() string {
	if target.ConfiguredDir != "" {
		return target.ConfiguredDir
	}
	return target.Dir
}
