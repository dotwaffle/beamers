package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// The tests share fixtures that are slow to build: one initialized
// installation and two archives. Each is built once per test binary in
// fixtureRoot, and each test works on its own copy. A test never gets a
// path inside fixtureRoot.

// fixtureRoot is the directory of the shared fixtures. TestMain sets it
// before the tests start and removes it at exit.
var fixtureRoot string

func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "beamers-backup-fixtures-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create fixture directory: %v\n", err)
		os.Exit(1)
	}
	fixtureRoot = root
	code := m.Run()
	if err = checkTemplateUnchanged(); err != nil {
		fmt.Fprintf(os.Stderr, "shared installation template: %v\n", err)
		code = 1
	}
	if err = os.RemoveAll(root); err != nil {
		fmt.Fprintf(os.Stderr, "remove fixture directory: %v\n", err)
		code = 1
	}
	os.Exit(code)
}

// fixtureContext is the context of the shared builders. They run once for
// all tests, so no one test owns them.
func fixtureContext() context.Context {
	return systemactor.NewContext(context.Background(), systemactor.HostMaintenance)
}

type installationTemplate struct {
	dir    string
	digest string
}

// sharedInstallation is one installation that store.Initialize made. The
// tests copy it and never write to it.
var sharedInstallation = sync.OnceValues(func() (installationTemplate, error) {
	dir := filepath.Join(fixtureRoot, "installation")
	if err := store.Initialize(fixtureContext(), dir); err != nil {
		return installationTemplate{}, fmt.Errorf("initialize installation: %w", err)
	}
	digest, err := treeDigest(dir)
	if err != nil {
		return installationTemplate{}, err
	}
	return installationTemplate{dir: dir, digest: digest}, nil
})

// checkTemplateUnchanged makes sure that no test wrote to the template.
func checkTemplateUnchanged() error {
	if _, err := os.Stat(filepath.Join(fixtureRoot, "installation")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	template, err := sharedInstallation()
	if err != nil {
		return err
	}
	digest, err := treeDigest(template.dir)
	if err != nil {
		return err
	}
	if digest != template.digest {
		return errors.New("a test changed the template")
	}
	return nil
}

// treeDigest hashes the names, modes, and contents of the files below dir.
func treeDigest(dir string) (string, error) {
	hash := sha256.New()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(hash, "%q %v\n", relative, info.Mode())
		if !info.Mode().IsRegular() {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(hash, "%x\n", sha256.Sum256(content))
		return nil
	})
	return fmt.Sprintf("%x", hash.Sum(nil)), err
}

// copyTree copies the directory source to target, which must not exist.
// It copies bytes, not links, so the copy has its own inodes and its own
// installation lock. Each copy has the mode of its source.
func copyTree(source, target string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if mkdirErr := os.Mkdir(target, 0o700); mkdirErr != nil {
		return mkdirErr
	}
	if chmodErr := os.Chmod(target, info.Mode().Perm()); chmodErr != nil {
		return chmodErr
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		from, to := filepath.Join(source, entry.Name()), filepath.Join(target, entry.Name())
		switch {
		case entry.IsDir():
			err = copyTree(from, to)
		case entry.Type().IsRegular():
			err = copyFile(from, to)
		default:
			err = fmt.Errorf("copy %s: not a regular file or a directory", from)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func copyFile(source, target string) (returnErr error) {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, input.Close()) }()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	return errors.Join(copyErr, output.Chmod(info.Mode().Perm()), output.Close())
}

// newInstallation puts a copy of the shared installation at dataDir, in
// place of store.Initialize.
func newInstallation(t *testing.T, dataDir string) {
	t.Helper()
	template, err := sharedInstallation()
	if err != nil {
		t.Fatalf("shared installation: %v", err)
	}
	if err = copyTree(template.dir, dataDir); err != nil {
		t.Fatalf("copy installation: %v", err)
	}
}

// copyArchive copies a shared archive into the temporary directory of t.
func copyArchive(t *testing.T, source, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := copyFile(source, path); err != nil {
		t.Fatalf("copy archive: %v", err)
	}
	return path
}

// sharedSanitizedArchive is a Sanitized Backup of an empty installation
// with an empty Attachment Store.
var sharedSanitizedArchive = sync.OnceValues(func() (string, error) {
	template, err := sharedInstallation()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(fixtureRoot, "sanitized")
	dataDir := filepath.Join(dir, "source")
	attachmentsDir := filepath.Join(dir, "source-attachments")
	archivePath := filepath.Join(dir, "backup.zip")
	if err = os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	if err = copyTree(template.dir, dataDir); err != nil {
		return "", err
	}
	if err = os.Mkdir(attachmentsDir, 0o700); err != nil {
		return "", err
	}
	configuration, err := LoadConfiguration(dataDir, attachmentsDir)
	if err != nil {
		return "", err
	}
	if _, _, err = Create(fixtureContext(), CreateInput{
		DataDir: dataDir, AttachmentsDir: attachmentsDir, OutputPath: archivePath,
		Mode: Sanitized, Configuration: configuration,
	}); err != nil {
		return "", fmt.Errorf("create Backup: %w", err)
	}
	return archivePath, nil
})

// sanitizedBackup returns a copy of sharedSanitizedArchive.
func sanitizedBackup(t *testing.T) string {
	t.Helper()
	source, err := sharedSanitizedArchive()
	if err != nil {
		t.Fatalf("shared Sanitized Backup: %v", err)
	}
	return copyArchive(t, source, "backup.zip")
}

type authorityArchive struct {
	path      string
	authority HostAuthority
}

// sharedAuthorityArchive is a Full-Fidelity Backup of an installation whose
// host has a valid authority, made when the first test asks for it.
var sharedAuthorityArchive = sync.OnceValues(func() (authorityArchive, error) {
	template, err := sharedInstallation()
	if err != nil {
		return authorityArchive{}, err
	}
	dir := filepath.Join(fixtureRoot, "full-fidelity")
	dataDir := filepath.Join(dir, "source")
	archivePath := filepath.Join(dir, "full-fidelity.zip")
	if err = os.Mkdir(dir, 0o700); err != nil {
		return authorityArchive{}, err
	}
	if err = copyTree(template.dir, dataDir); err != nil {
		return authorityArchive{}, err
	}
	if _, err = localtls.Open(
		filepath.Join(dataDir, localtls.DirectoryName),
		[]string{"beamers.venue.test"},
		time.Now,
	); err != nil {
		return authorityArchive{}, fmt.Errorf("create test authority: %w", err)
	}
	authority := InspectAuthority(dataDir)
	if authority.State != AuthorityValid {
		return authorityArchive{}, fmt.Errorf("test authority = %v", authority)
	}
	configuration, err := LoadConfiguration(dataDir, "")
	if err != nil {
		return authorityArchive{}, err
	}
	manifest, report, err := Create(fixtureContext(), CreateInput{
		DataDir: dataDir, OutputPath: archivePath, Mode: FullFidelity, Configuration: configuration,
	})
	if err != nil {
		return authorityArchive{}, fmt.Errorf("create Full-Fidelity Backup: %w", err)
	}
	if manifest.Authority == nil || report.AuthorityOmitted != "" {
		return authorityArchive{}, fmt.Errorf("Full-Fidelity Backup authority = %+v, report %+v",
			manifest.Authority, report)
	}
	return authorityArchive{path: archivePath, authority: authority}, nil
})

// fullFidelityBackup returns a copy of sharedAuthorityArchive and the
// authority that it holds. The authority is valid now. Callers only read
// it.
func fullFidelityBackup(t *testing.T) (string, HostAuthority) {
	t.Helper()
	shared, err := sharedAuthorityArchive()
	if err != nil {
		t.Fatalf("shared Full-Fidelity Backup: %v", err)
	}
	return copyArchive(t, shared.path, "full-fidelity.zip"), shared.authority
}

// TestACopiedInstallationMatchesAnInitializedOne proves that a copy of the
// template is a valid installation like one that store.Initialize makes:
// the same files with the same modes, and a database that opens.
func TestACopiedInstallationMatchesAnInitializedOne(t *testing.T) {
	t.Parallel()
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	initialized := filepath.Join(t.TempDir(), "initialized")
	if err := store.Initialize(ctx, initialized); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	copied := filepath.Join(t.TempDir(), "copied")
	newInstallation(t, copied)
	describe := func(dir string) []string {
		t.Helper()
		var found []string
		if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(dir, path)
			found = append(found, fmt.Sprintf("%s %v", relative, info.Mode()))
			return err
		}); err != nil {
			t.Fatalf("inspect %s: %v", dir, err)
		}
		slices.Sort(found)
		return found
	}
	want, got := describe(initialized), describe(copied)
	if !slices.Equal(got, want) {
		t.Fatalf("copied installation = %v; want %v", got, want)
	}
	for _, dataDir := range []string{initialized, copied} {
		installation, err := store.Open(ctx, dataDir)
		if err != nil {
			t.Fatalf("open %s: %v", dataDir, err)
		}
		if err = errors.Join(installation.Ready(ctx), installation.Close()); err != nil {
			t.Fatalf("%s readiness: %v", dataDir, err)
		}
	}
}
