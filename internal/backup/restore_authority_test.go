package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// restoreTarget is an installation that a Restore replaces.
func restoreTarget(ctx context.Context, t *testing.T) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "target")
	if err := store.Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize target installation: %v", err)
	}
	return dataDir
}

func prepareRestoreOnto(
	ctx context.Context,
	t *testing.T,
	archivePath, dataDir string,
) (RestorePlan, error) {
	t.Helper()
	return PrepareRestore(ctx, RestoreInput{
		InputPath: archivePath, DataDir: dataDir, Replace: true,
		Configuration: testConfiguration(t, dataDir, ""),
	})
}

// requireInstalledAuthority checks the authority files of an installed
// Restore: their content and their modes.
func requireInstalledAuthority(t *testing.T, dataDir string, want HostAuthority) {
	t.Helper()
	directory := filepath.Join(dataDir, localtls.DirectoryName)
	if info, err := os.Lstat(directory); err != nil || info.Mode() != os.ModeDir|0o700 {
		t.Fatalf("installed authority directory = %v, %v", info, err)
	}
	for name, file := range map[string]struct {
		content []byte
		mode    os.FileMode
	}{
		localtls.AuthorityCertificateFile: {want.parts.certificatePEM, 0o644},
		localtls.AuthorityKeyFile:         {want.parts.keyPEM, 0o600},
	} {
		path := filepath.Join(directory, name)
		content, readErr := os.ReadFile(path)
		info, statErr := os.Lstat(path)
		if readErr != nil || statErr != nil || !bytes.Equal(content, file.content) || info.Mode() != file.mode {
			t.Fatalf("installed %s: mode %v, %v, %v, equal %t", name, info, readErr, statErr,
				bytes.Equal(content, file.content))
		}
	}
	if found := InspectAuthority(dataDir); found.SHA256() != want.SHA256() {
		t.Fatalf("installed authority = %v; want the expected one", found)
	}
}

func TestRestoreKeepsTheHostAuthorityAndFillsAGapFromTheArchive(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	archivePath, archived := fullFidelityBackupWithAuthority(ctx, t, time.Now())

	// The host has an authority: it wins.
	hostDataDir := restoreTarget(ctx, t)
	host := writeTestAuthority(t, hostDataDir, time.Now())
	plan, err := prepareRestoreOnto(ctx, t, archivePath, hostDataDir)
	if err != nil {
		t.Fatalf("prepare Restore onto a host with an authority: %v", err)
	}
	if plan.AuthoritySource != AuthorityFromHost || plan.HostAuthoritySHA256 != host.SHA256() ||
		plan.AuthorityWarning != "" {
		t.Fatalf("plan authority = %q, %q, %q", plan.AuthoritySource, plan.HostAuthoritySHA256, plan.AuthorityWarning)
	}
	result, err := ApplyRestore(ctx, plan.JournalPath)
	if err != nil {
		t.Fatalf("apply Restore onto a host with an authority: %v", err)
	}
	if result.AuthoritySource != AuthorityFromHost || result.AuthorityWarning != "" {
		t.Fatalf("result authority = %q, %q", result.AuthoritySource, result.AuthorityWarning)
	}
	requireInstalledAuthority(t, hostDataDir, host)

	// The host has none: the authority of the archive fills the gap.
	emptyDataDir := restoreTarget(ctx, t)
	plan, err = prepareRestoreOnto(ctx, t, archivePath, emptyDataDir)
	if err != nil {
		t.Fatalf("prepare Restore onto a host without an authority: %v", err)
	}
	if plan.AuthoritySource != AuthorityFromArchive || plan.HostAuthoritySHA256 != "" {
		t.Fatalf("plan authority = %q, %q", plan.AuthoritySource, plan.HostAuthoritySHA256)
	}
	if _, err = ApplyRestore(ctx, plan.JournalPath); err != nil {
		t.Fatalf("apply Restore onto a host without an authority: %v", err)
	}
	requireInstalledAuthority(t, emptyDataDir, archived)

	// A new host without a data directory also gets the authority.
	newDataDir := filepath.Join(t.TempDir(), "new")
	result, err = Restore(ctx, RestoreInput{
		InputPath: archivePath, DataDir: newDataDir,
		Configuration: testConfiguration(t, newDataDir, ""),
	})
	if err != nil || result.AuthoritySource != AuthorityFromArchive {
		t.Fatalf("Restore onto a new host = %q, %v", result.AuthoritySource, err)
	}
	requireInstalledAuthority(t, newDataDir, archived)
}

func TestRestoreWithoutAnyAuthorityInstallsNone(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	sourceDataDir := restoreTarget(ctx, t)
	archivePath := filepath.Join(t.TempDir(), "backup.zip")
	if _, _, err := Create(ctx, CreateInput{
		DataDir: sourceDataDir, OutputPath: archivePath, Mode: Sanitized,
		Configuration: testConfiguration(t, sourceDataDir, ""),
	}); err != nil {
		t.Fatalf("create Backup: %v", err)
	}
	targetDataDir := restoreTarget(ctx, t)
	plan, err := prepareRestoreOnto(ctx, t, archivePath, targetDataDir)
	if err != nil {
		t.Fatalf("prepare Restore: %v", err)
	}
	if plan.AuthoritySource != AuthorityFromNone {
		t.Fatalf("plan authority = %q", plan.AuthoritySource)
	}
	if _, err = ApplyRestore(ctx, plan.JournalPath); err != nil {
		t.Fatalf("apply Restore: %v", err)
	}
	if _, err = os.Lstat(filepath.Join(targetDataDir, localtls.DirectoryName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a Restore without an authority installed a tls directory: %v", err)
	}
}

func TestRestorePreviewStopsOnAnUnusableHostAuthority(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	archivePath, _ := fullFidelityBackupWithAuthority(ctx, t, time.Now())
	targetDataDir := restoreTarget(ctx, t)
	writeTestAuthority(t, targetDataDir, time.Now())
	mustRemove(t, filepath.Join(targetDataDir, localtls.DirectoryName, localtls.AuthorityKeyFile))
	_, err := prepareRestoreOnto(ctx, t, archivePath, targetDataDir)
	if err == nil || !strings.Contains(err.Error(), "local certificate authority of this host is unusable") ||
		!strings.Contains(err.Error(), "has no authority-key.pem") {
		t.Fatalf("Restore preview on an unusable host authority error = %v", err)
	}
	staging, globErr := filepath.Glob(filepath.Join(filepath.Dir(targetDataDir), ".target.beamers-restore-*"))
	if globErr != nil || len(staging) != 0 {
		t.Fatalf("Restore staging residue = %v, %v", staging, globErr)
	}
}

// TestRestoreApplyStopsWhenTheHostAuthorityChanged proves that apply
// compares the host authority with the plan under exclusive access, before
// the first rename.
func TestRestoreApplyStopsWhenTheHostAuthorityChanged(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	archivePath, _ := fullFidelityBackupWithAuthority(ctx, t, time.Now())
	tests := []struct {
		name   string
		before func(t *testing.T, dataDir string)
		change func(t *testing.T, dataDir string)
		want   string
	}{
		{"an authority appeared", func(*testing.T, string) {}, func(t *testing.T, dataDir string) {
			t.Helper()
			writeTestAuthority(t, dataDir, time.Now())
		}, "changed after the preview"},
		{"the authority was replaced", func(t *testing.T, dataDir string) {
			t.Helper()
			writeTestAuthority(t, dataDir, time.Now())
		}, func(t *testing.T, dataDir string) {
			t.Helper()
			if err := os.RemoveAll(filepath.Join(dataDir, localtls.DirectoryName)); err != nil {
				t.Fatalf("remove authority: %v", err)
			}
			writeTestAuthority(t, dataDir, time.Now())
		}, "changed after the preview"},
		{"the authority was removed", func(t *testing.T, dataDir string) {
			t.Helper()
			writeTestAuthority(t, dataDir, time.Now())
		}, func(t *testing.T, dataDir string) {
			t.Helper()
			if err := os.RemoveAll(filepath.Join(dataDir, localtls.DirectoryName)); err != nil {
				t.Fatalf("remove authority: %v", err)
			}
		}, "changed after the preview"},
		{"the authority became unusable", func(t *testing.T, dataDir string) {
			t.Helper()
			writeTestAuthority(t, dataDir, time.Now())
		}, func(t *testing.T, dataDir string) {
			t.Helper()
			mustRemove(t, filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityCertificateFile))
		}, "is unusable"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dataDir := restoreTarget(ctx, t)
			test.before(t, dataDir)
			plan, err := prepareRestoreOnto(ctx, t, archivePath, dataDir)
			if err != nil {
				t.Fatalf("prepare Restore: %v", err)
			}
			test.change(t, dataDir)
			if _, err = ApplyRestore(ctx, plan.JournalPath); err == nil ||
				!strings.Contains(err.Error(), test.want) {
				t.Fatalf("apply error = %v; want %q", err, test.want)
			}
			// Nothing moved: the journal is still prepared and the
			// installation is in place.
			journal, readErr := readRestoreJournal(plan.JournalPath)
			if readErr != nil || journal.Phase != restorePrepared {
				t.Fatalf("journal after the refused apply = %q, %v", journal.Phase, readErr)
			}
			if _, statErr := os.Stat(plan.DataQuarantine); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("the refused apply quarantined the installation: %v", statErr)
			}
		})
	}
}

func TestRestoreWarnsAboutAnExpiredAuthority(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	// An authority that lasts ten years and was made eleven years ago.
	archivePath, _ := fullFidelityBackupWithAuthority(ctx, t, time.Now().AddDate(-11, 0, 0))
	targetDataDir := restoreTarget(ctx, t)
	plan, err := prepareRestoreOnto(ctx, t, archivePath, targetDataDir)
	if err != nil {
		t.Fatalf("prepare Restore with an expired authority: %v", err)
	}
	if plan.AuthoritySource != AuthorityFromArchive || !strings.Contains(plan.AuthorityWarning, "has expired") {
		t.Fatalf("plan authority = %q, warning %q", plan.AuthoritySource, plan.AuthorityWarning)
	}
	result, err := ApplyRestore(ctx, plan.JournalPath)
	if err != nil {
		t.Fatalf("apply Restore with an expired authority: %v", err)
	}
	if !strings.Contains(result.AuthorityWarning, "has expired") {
		t.Fatalf("apply warning = %q", result.AuthorityWarning)
	}
}

func TestWriteStagedAuthoritySyncsInEachCase(t *testing.T) {
	authority := writeTestAuthority(t, t.TempDir(), time.Now())
	tests := []struct {
		name      string
		authority authorityParts
		want      []string
	}{
		{"authority", authority.parts, []string{
			filepath.Join(localtls.DirectoryName, localtls.AuthorityCertificateFile),
			filepath.Join(localtls.DirectoryName, localtls.AuthorityKeyFile),
			localtls.DirectoryName,
			".",
		}},
		{"none", authorityParts{}, []string{"."}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			staged := t.TempDir()
			// A partial copy of an earlier apply is replaced.
			mustMkdir(t, filepath.Join(staged, localtls.DirectoryName))
			mustWrite(t, filepath.Join(staged, localtls.DirectoryName, "stale.pem"), []byte("stale"), 0o600)
			var synced []string
			if err := writeStagedAuthority(staged, test.authority, func(path string) error {
				relative, err := filepath.Rel(staged, path)
				synced = append(synced, relative)
				return errors.Join(err, syncDirectory(path))
			}); err != nil {
				t.Fatalf("write staged authority: %v", err)
			}
			if !slices.Equal(synced, test.want) {
				t.Fatalf("synced %v; want %v", synced, test.want)
			}
			if _, err := os.Lstat(filepath.Join(staged, localtls.DirectoryName, "stale.pem")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale staged file remains: %v", err)
			}
		})
	}
	// Each sync that fails stops the Restore, one sync at a time.
	for _, test := range tests {
		for failing := range test.want {
			t.Run(fmt.Sprintf("%s, sync %d fails", test.name, failing), func(t *testing.T) {
				failure := errors.New("sync failed")
				calls := 0
				err := writeStagedAuthority(t.TempDir(), test.authority, func(string) error {
					calls++
					if calls == failing+1 {
						return failure
					}
					return nil
				})
				if !errors.Is(err, failure) {
					t.Fatalf("write staged authority with sync %d failing = %v", failing, err)
				}
			})
		}
	}
}

func TestWriteNewFileRefusesAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := writeNewFile(path, []byte("new"), 0o600); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("write over an existing file error = %v", err)
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "old" {
		t.Fatalf("existing file = %q, %v", content, err)
	}
}

// TestApplyChecksTheValidityAgain proves that the apply warns about an
// authority that expired after a preview that found it valid.
func TestApplyChecksTheValidityAgain(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	archivePath, authority := fullFidelityBackupWithAuthority(ctx, t, time.Now())
	targetDataDir := restoreTarget(ctx, t)
	plan, err := prepareRestoreOnto(ctx, t, archivePath, targetDataDir)
	if err != nil {
		t.Fatalf("prepare Restore: %v", err)
	}
	if plan.AuthoritySource != AuthorityFromArchive || plan.AuthorityWarning != "" {
		t.Fatalf("plan authority = %q, warning %q; want a valid archive authority",
			plan.AuthoritySource, plan.AuthorityWarning)
	}
	expired := authority.parts.certificate.NotAfter.Add(time.Second)
	result, err := applyHeldRestore(ctx, plan.JournalPath, heldApply{
		now: func() time.Time { return expired },
	})
	if err != nil {
		t.Fatalf("apply Restore: %v", err)
	}
	if !strings.Contains(result.AuthorityWarning, "has expired") {
		t.Fatalf("apply warning = %q; want the expiry found at the apply", result.AuthorityWarning)
	}
}
