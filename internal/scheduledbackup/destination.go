package scheduledbackup

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"

	"github.com/dotwaffle/beamers/internal/diskspace"
)

// File is an archive file in the Backup directory.
type File interface {
	io.Writer
	io.ReaderAt
	Stat() (fs.FileInfo, error)
	Sync() error
	Close() error
}

// Destination is the Backup directory, opened once per run as a directory
// handle. Each operation goes through the handle and never through the
// path, so a mount that changes after the open cannot redirect the run.
type Destination interface {
	// Info describes the directory of the handle.
	Info() (fs.FileInfo, error)
	// Create creates a new file with mode 0600. It fails when the name
	// exists.
	Create(name string) (File, error)
	// Open opens a file for reading.
	Open(name string) (File, error)
	// Lstat describes name without following a link.
	Lstat(name string) (fs.FileInfo, error)
	// Link gives oldName the new name newName. It fails when newName
	// exists.
	Link(oldName, newName string) error
	Remove(name string) error
	// SyncDirectory makes the names of the directory durable.
	SyncDirectory() error
	// List returns the names in the directory.
	List() ([]string, error)
	// FreeBytes is the free space of the filesystem of the directory.
	FreeBytes() (uint64, error)
	Close() error
}

// OpenDestination opens the directory at path as a directory handle.
func OpenDestination(path string) (Destination, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open the Backup directory: %w", err)
	}
	directory, err := root.Open(".")
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open the Backup directory: %w", err), root.Close())
	}
	return &rootDestination{root: root, directory: directory}, nil
}

type rootDestination struct {
	root      *os.Root
	directory *os.File
}

func (destination *rootDestination) Info() (fs.FileInfo, error) {
	return destination.directory.Stat()
}

func (destination *rootDestination) Create(name string) (File, error) {
	return destination.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
}

func (destination *rootDestination) Open(name string) (File, error) {
	return destination.root.Open(name)
}

func (destination *rootDestination) Lstat(name string) (fs.FileInfo, error) {
	return destination.root.Lstat(name)
}

func (destination *rootDestination) Link(oldName, newName string) error {
	return destination.root.Link(oldName, newName)
}

func (destination *rootDestination) Remove(name string) error {
	return destination.root.Remove(name)
}

func (destination *rootDestination) SyncDirectory() error {
	return destination.directory.Sync()
}

func (destination *rootDestination) List() ([]string, error) {
	directory, err := destination.root.Open(".")
	if err != nil {
		return nil, err
	}
	names, readErr := directory.Readdirnames(-1)
	return names, errors.Join(readErr, directory.Close())
}

func (destination *rootDestination) FreeBytes() (uint64, error) {
	usage, err := diskspace.StatFile(destination.directory)
	return usage.FreeBytes, err
}

func (destination *rootDestination) Close() error {
	return errors.Join(destination.directory.Close(), destination.root.Close())
}

// checkDestination requires the directory of the handle to be the directory
// that startup recorded, owned by uid, with no access for group or other.
func checkDestination(destination Destination, target Target) (Identity, error) {
	info, err := destination.Info()
	if err != nil {
		return Identity{}, fmt.Errorf("inspect the Backup directory: %w", err)
	}
	identity, err := checkDirectoryInfo(target.Dir, info, target.UID)
	if err != nil {
		return Identity{}, err
	}
	if identity != target.Identity {
		return Identity{}, errDirectoryChanged
	}
	return identity, nil
}

var errDirectoryChanged = errors.New("the Backup directory changed: it is not the directory that the service started with")

// pathIdentity is the identity of the directory at path now.
func pathIdentity(path string) (Identity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Identity{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Identity{}, errors.New("directory identity is not available on this platform")
	}
	return identityOf(stat), nil
}
