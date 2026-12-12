package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// writeTestAuthority makes a local certificate authority in the tls
// directory of dataDir, as self-signed mode does at the time now.
func writeTestAuthority(t *testing.T, dataDir string, now time.Time) HostAuthority {
	t.Helper()
	if _, err := localtls.Open(
		filepath.Join(dataDir, localtls.DirectoryName),
		[]string{"beamers.venue.test"},
		func() time.Time { return now },
	); err != nil {
		t.Fatalf("create test authority: %v", err)
	}
	authority := InspectAuthority(dataDir)
	if authority.State != AuthorityValid {
		t.Fatalf("test authority = %v", authority)
	}
	return authority
}

type zipEntry struct {
	name    string
	content []byte
}

func readZIPEntries(t *testing.T, path string) []zipEntry {
	t.Helper()
	archive, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("open Backup: %v", err)
	}
	defer func() { _ = archive.Close() }()
	entries := make([]zipEntry, 0, len(archive.File))
	for _, file := range archive.File {
		input, openErr := file.Open()
		if openErr != nil {
			t.Fatalf("open %s: %v", file.Name, openErr)
		}
		content, readErr := io.ReadAll(input)
		_ = input.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", file.Name, readErr)
		}
		entries = append(entries, zipEntry{name: file.Name, content: content})
	}
	return entries
}

func writeZIPEntries(t *testing.T, path string, entries []zipEntry) {
	t.Helper()
	output, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create crafted Backup: %v", err)
	}
	writer := zip.NewWriter(output)
	for _, entry := range entries {
		target, createErr := writer.CreateHeader(&zip.FileHeader{Name: entry.name, Method: zip.Deflate})
		if createErr != nil {
			t.Fatalf("create crafted entry: %v", createErr)
		}
		if _, createErr = target.Write(entry.content); createErr != nil {
			t.Fatalf("write crafted entry: %v", createErr)
		}
	}
	if err = errors.Join(writer.Close(), output.Close()); err != nil {
		t.Fatalf("close crafted Backup: %v", err)
	}
}

func entryContent(t *testing.T, entries []zipEntry, name string) []byte {
	t.Helper()
	for _, entry := range entries {
		if entry.name == name {
			return entry.content
		}
	}
	t.Fatalf("Backup has no %s entry", name)
	return nil
}

func replaceEntry(entries []zipEntry, name string, content []byte) []zipEntry {
	result := make([]zipEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.name == name {
			if content == nil {
				continue
			}
			entry.content = content
		}
		result = append(result, entry)
	}
	return result
}

// editManifest decodes the manifest object, lets edit change its keys, and
// encodes it again.
func editManifest(
	t *testing.T,
	entries []zipEntry,
	edit func(map[string]json.RawMessage),
) []zipEntry {
	t.Helper()
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(entryContent(t, entries, manifestName), &keys); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	edit(keys)
	content, err := json.Marshal(keys)
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	return replaceEntry(entries, manifestName, content)
}

func rawJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	content, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode JSON: %v", err)
	}
	return content
}

func bundleEntry(bundle []byte) *AuthorityEntry {
	sum := sha256.Sum256(bundle)
	return &AuthorityEntry{SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(bundle))}
}

// fullFidelityBackupWithAuthority creates a Full-Fidelity Backup of an
// installation whose host has a valid authority made at authorityTime.
func fullFidelityBackupWithAuthority(
	ctx context.Context,
	t *testing.T,
	authorityTime time.Time,
) (string, HostAuthority) {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "source")
	if err := store.Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	authority := writeTestAuthority(t, dataDir, authorityTime)
	archivePath := filepath.Join(t.TempDir(), "full-fidelity.zip")
	manifest, report, err := Create(ctx, CreateInput{
		DataDir: dataDir, OutputPath: archivePath, Mode: FullFidelity,
		Configuration: testConfiguration(t, dataDir, ""),
	})
	if err != nil {
		t.Fatalf("create Full-Fidelity Backup: %v", err)
	}
	if manifest.Authority == nil || report.AuthorityOmitted != "" {
		t.Fatalf("Full-Fidelity Backup authority = %+v, report %+v", manifest.Authority, report)
	}
	return archivePath, authority
}

func TestInspectAuthorityReportsEachState(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	valid := t.TempDir()
	writeTestAuthority(t, valid, now)
	other := t.TempDir()
	writeTestAuthority(t, other, now)
	readFile := func(dataDir, name string) []byte {
		content, err := os.ReadFile(filepath.Join(dataDir, localtls.DirectoryName, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return content
	}
	tests := []struct {
		name   string
		setup  func(t *testing.T, dataDir string)
		state  AuthorityState
		reason string
	}{
		{"no directory", func(*testing.T, string) {}, AuthorityAbsent, ""},
		{"empty directory", func(t *testing.T, dataDir string) {
			t.Helper()
			mustMkdir(t, filepath.Join(dataDir, localtls.DirectoryName))
		}, AuthorityAbsent, ""},
		{"valid", func(t *testing.T, dataDir string) {
			t.Helper()
			copyAuthority(t, valid, dataDir)
		}, AuthorityValid, ""},
		{"link in place of the directory", func(t *testing.T, dataDir string) {
			t.Helper()
			if err := os.Symlink(filepath.Join(valid, localtls.DirectoryName),
				filepath.Join(dataDir, localtls.DirectoryName)); err != nil {
				t.Fatalf("link: %v", err)
			}
		}, AuthorityUnusable, "is a link or is not a directory"},
		{"file in place of the directory", func(t *testing.T, dataDir string) {
			t.Helper()
			mustWrite(t, filepath.Join(dataDir, localtls.DirectoryName), []byte("x"), 0o600)
		}, AuthorityUnusable, "is a link or is not a directory"},
		{"only the certificate", func(t *testing.T, dataDir string) {
			t.Helper()
			copyAuthority(t, valid, dataDir)
			mustRemove(t, filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityKeyFile))
		}, AuthorityUnusable, "has no authority-key.pem"},
		{"only the key", func(t *testing.T, dataDir string) {
			t.Helper()
			copyAuthority(t, valid, dataDir)
			mustRemove(t, filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityCertificateFile))
		}, AuthorityUnusable, "has no authority.pem"},
		{"link in place of the key", func(t *testing.T, dataDir string) {
			t.Helper()
			copyAuthority(t, valid, dataDir)
			key := filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityKeyFile)
			mustRemove(t, key)
			if err := os.Symlink(filepath.Join(valid, localtls.DirectoryName, localtls.AuthorityKeyFile), key); err != nil {
				t.Fatalf("link: %v", err)
			}
		}, AuthorityUnusable, "is not a regular file"},
		{"certificate too large", func(t *testing.T, dataDir string) {
			t.Helper()
			copyAuthority(t, valid, dataDir)
			path := filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityCertificateFile)
			padded := append(readFile(valid, localtls.AuthorityCertificateFile),
				bytes.Repeat([]byte("\n"), localtls.MaxAuthorityFileBytes)...)
			mustWrite(t, path, padded, 0o644)
		}, AuthorityUnusable, "is larger than"},
		{"key of another authority", func(t *testing.T, dataDir string) {
			t.Helper()
			copyAuthority(t, valid, dataDir)
			mustWrite(t, filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityKeyFile),
				readFile(other, localtls.AuthorityKeyFile), 0o600)
		}, AuthorityUnusable, "do not match"},
		{"damaged certificate", func(t *testing.T, dataDir string) {
			t.Helper()
			copyAuthority(t, valid, dataDir)
			mustWrite(t, filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityCertificateFile),
				[]byte("not a certificate"), 0o644)
		}, AuthorityUnusable, "parse local authority certificate"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dataDir := t.TempDir()
			test.setup(t, dataDir)
			found := InspectAuthority(dataDir)
			if found.State != test.state || !strings.Contains(found.Reason, test.reason) {
				t.Fatalf("InspectAuthority = %v; want %s with %q", found, test.state, test.reason)
			}
			if (found.SHA256() != "") != (test.state == AuthorityValid) {
				t.Fatalf("fingerprint = %q for state %s", found.SHA256(), found.State)
			}
			for _, shown := range []string{found.String(), fmt.Sprintf("%v %+v %#v", found, found, found)} {
				if strings.Contains(shown, "PRIVATE KEY") {
					t.Fatalf("the shown authority holds the key (%d bytes shown)", len(shown))
				}
			}
		})
	}
}

func TestInspectAuthorityReportsAnUnreadableFileAsUnusable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads each file")
	}
	dataDir := t.TempDir()
	writeTestAuthority(t, dataDir, time.Now())
	key := filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityKeyFile)
	if err := os.Chmod(key, 0); err != nil {
		t.Fatalf("remove read access: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(key, 0o600) })
	found := InspectAuthority(dataDir)
	if found.State != AuthorityUnusable || !strings.Contains(found.Reason, "permission denied") {
		t.Fatalf("InspectAuthority = %v; want unusable, permission denied", found)
	}
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
}

func mustWrite(t *testing.T, path string, content []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func mustRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove %s: %v", path, err)
	}
}

func copyAuthority(t *testing.T, sourceDataDir, targetDataDir string) {
	t.Helper()
	target := filepath.Join(targetDataDir, localtls.DirectoryName)
	mustMkdir(t, target)
	for name, mode := range map[string]os.FileMode{
		localtls.AuthorityCertificateFile: 0o644,
		localtls.AuthorityKeyFile:         0o600,
	} {
		content, err := os.ReadFile(filepath.Join(sourceDataDir, localtls.DirectoryName, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		mustWrite(t, filepath.Join(target, name), content, mode)
	}
}

func TestCreateHoldsTheAuthorityOnlyInAFullFidelityBackup(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := store.Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	authority := writeTestAuthority(t, dataDir, time.Now())
	create := func(mode Mode) (Manifest, CreateReport, []zipEntry) {
		t.Helper()
		archivePath := filepath.Join(t.TempDir(), "backup.zip")
		manifest, report, err := Create(ctx, CreateInput{
			DataDir: dataDir, OutputPath: archivePath, Mode: mode,
			Configuration: testConfiguration(t, dataDir, ""),
		})
		if err != nil {
			t.Fatalf("create %s Backup: %v", mode, err)
		}
		return manifest, report, readZIPEntries(t, archivePath)
	}

	manifest, report, entries := create(FullFidelity)
	bundle := entryContent(t, entries, authorityName)
	if !bytes.Equal(bundle, authority.parts.bundle()) || report.AuthorityOmitted != "" ||
		manifest.Authority == nil || *manifest.Authority != *bundleEntry(bundle) {
		t.Fatalf("Full-Fidelity authority = %+v, report %+v", manifest.Authority, report)
	}

	manifest, report, entries = create(Sanitized)
	for _, entry := range entries {
		if entry.name == authorityName || bytes.Contains(entry.content, []byte("PRIVATE KEY")) {
			t.Fatalf("Sanitized Backup holds the authority in %s", entry.name)
		}
	}
	if manifest.Authority != nil || report.AuthorityOmitted != "" ||
		bytes.Contains(entryContent(t, entries, manifestName), []byte(`"authority"`)) {
		t.Fatalf("Sanitized authority = %+v, report %+v", manifest.Authority, report)
	}

	// A host with one authority file gets a Backup without the entry, and a
	// report that says why (M5).
	mustRemove(t, filepath.Join(dataDir, localtls.DirectoryName, localtls.AuthorityKeyFile))
	manifest, report, entries = create(FullFidelity)
	for _, entry := range entries {
		if entry.name == authorityName {
			t.Fatal("a Backup of an unusable authority holds an authority entry")
		}
	}
	if manifest.Authority != nil || !strings.Contains(report.AuthorityOmitted, "has no authority-key.pem") {
		t.Fatalf("unusable authority = %+v, report %+v", manifest.Authority, report)
	}
	// A Sanitized Backup never holds the authority, so nothing is missing.
	if _, report, _ = create(Sanitized); report.AuthorityOmitted != "" {
		t.Fatalf("Sanitized Backup of an unusable authority reports %q", report.AuthorityOmitted)
	}

	// A host with no authority gets a Backup without the entry and with no
	// report: nothing is missing.
	if err := os.RemoveAll(filepath.Join(dataDir, localtls.DirectoryName)); err != nil {
		t.Fatalf("remove authority: %v", err)
	}
	manifest, report, _ = create(FullFidelity)
	if manifest.Authority != nil || report.AuthorityOmitted != "" {
		t.Fatalf("absent authority = %+v, report %+v", manifest.Authority, report)
	}
}

func TestVerifyEnforcesTheAuthorityRules(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	archivePath, authority := fullFidelityBackupWithAuthority(ctx, t, time.Now())
	original := readZIPEntries(t, archivePath)
	bundle := entryContent(t, original, authorityName)
	if _, err := Verify(ctx, archivePath); err != nil {
		t.Fatalf("verify the Full-Fidelity Backup: %v", err)
	}
	otherDataDir := t.TempDir()
	other := writeTestAuthority(t, otherDataDir, time.Now())
	mixed := append(bytes.Clone(authority.parts.certificatePEM), other.parts.keyPEM...)
	withEntry := func(entries []zipEntry, content []byte) []zipEntry {
		entries = replaceEntry(entries, authorityName, content)
		return editManifest(t, entries, func(keys map[string]json.RawMessage) {
			keys["authority"] = rawJSON(t, bundleEntry(content))
		})
	}
	sanitized := func(entries []zipEntry) []zipEntry {
		return editManifest(t, entries, func(keys map[string]json.RawMessage) {
			keys["mode"] = rawJSON(t, Sanitized)
		})
	}
	withoutAuthorityKey := func(keys map[string]json.RawMessage) { delete(keys, "authority") }

	tests := []struct {
		name    string
		entries func() []zipEntry
		want    string
	}{
		{"format 2 is refused first", func() []zipEntry {
			entries := slices.Concat(original, []zipEntry{{name: "unknown", content: []byte("x")}})
			return editManifest(t, entries, func(keys map[string]json.RawMessage) {
				keys["format_version"] = rawJSON(t, 2)
				keys["configuration"] = json.RawMessage(`{"version":1}`)
			})
		}, "format version 2 is not supported: this executable reads only format version 3"},
		{"Sanitized with the authority", func() []zipEntry {
			return sanitized(original)
		}, "sanitized Backup manifest names a local certificate authority"},
		{"Sanitized with a null authority", func() []zipEntry {
			entries := replaceEntry(original, authorityName, nil)
			return editManifest(t, sanitized(entries), func(keys map[string]json.RawMessage) {
				keys["authority"] = json.RawMessage("null")
			})
		}, "sanitized Backup manifest names a local certificate authority"},
		{"Sanitized with the key in another case", func() []zipEntry {
			entries := replaceEntry(original, authorityName, nil)
			return editManifest(t, sanitized(entries), func(keys map[string]json.RawMessage) {
				keys["Authority"] = keys["authority"]
				delete(keys, "authority")
			})
		}, "sanitized Backup manifest names a local certificate authority"},
		{"Sanitized with only the entry", func() []zipEntry {
			return editManifest(t, sanitized(original), withoutAuthorityKey)
		}, "unreferenced authority entry"},
		{"Full-Fidelity with a null authority", func() []zipEntry {
			entries := replaceEntry(original, authorityName, nil)
			return editManifest(t, entries, func(keys map[string]json.RawMessage) {
				keys["authority"] = json.RawMessage("null")
			})
		}, "backup manifest authority is invalid"},
		{"entry without the manifest key", func() []zipEntry {
			return editManifest(t, original, withoutAuthorityKey)
		}, "unreferenced authority entry"},
		{"manifest key without the entry", func() []zipEntry {
			return replaceEntry(original, authorityName, nil)
		}, "missing its authority entry"},
		{"duplicate entry", func() []zipEntry {
			return slices.Concat(original, []zipEntry{{name: authorityName, content: bundle}})
		}, "duplicate authority entry"},
		{"hash does not match", func() []zipEntry {
			return replaceEntry(original, authorityName, other.parts.bundle())
		}, "backup authority integrity check failed"},
		{"size does not match with the right hash", func() []zipEntry {
			return editManifest(t, original, func(keys map[string]json.RawMessage) {
				entry := bundleEntry(bundle)
				entry.SizeBytes++
				keys["authority"] = rawJSON(t, entry)
			})
		}, "backup authority integrity check failed"},
		{"bytes after the key", func() []zipEntry {
			return withEntry(original, append(bytes.Clone(bundle), "\n"...))
		}, "not in canonical form"},
		{"text before the certificate", func() []zipEntry {
			return withEntry(original, append([]byte("note\n"), bundle...))
		}, "does not start with a PEM block"},
		{"key of another authority", func() []zipEntry {
			return withEntry(original, mixed)
		}, "do not match"},
		{"key only", func() []zipEntry {
			return withEntry(original, authority.parts.keyPEM)
		}, "backup authority entry is invalid"},
		{"entry above the bundle limit", func() []zipEntry {
			return withEntry(original, bytes.Repeat([]byte("a"), localtls.MaxAuthorityBundleBytes+1))
		}, "backup authority entry exceeds size limit"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			crafted := filepath.Join(t.TempDir(), "crafted.zip")
			writeZIPEntries(t, crafted, test.entries())
			_, err := Verify(ctx, crafted)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Verify error = %v; want %q", err, test.want)
			}
			if strings.Contains(err.Error(), "PRIVATE KEY") {
				t.Fatalf("Verify error holds key material (%d bytes)", len(err.Error()))
			}
		})
	}
}

func TestVerifyReportsTheArchiveVersionAsATypedError(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	archivePath, _ := fullFidelityBackupWithAuthority(ctx, t, time.Now())
	crafted := filepath.Join(t.TempDir(), "format-2.zip")
	writeZIPEntries(t, crafted, editManifest(t, readZIPEntries(t, archivePath),
		func(keys map[string]json.RawMessage) { keys["format_version"] = rawJSON(t, 2) }))
	_, err := Verify(ctx, crafted)
	unsupported, ok := errors.AsType[*UnsupportedArchiveVersionError](err)
	if !errors.Is(err, ErrUnsupportedArchiveVersion) || !ok ||
		unsupported.Found != 2 || unsupported.Supported != 3 {
		t.Fatalf("Verify error = %v; want the unsupported version 2 of 3", err)
	}
	// A format 2 archive with an authority entry above the limit of
	// format 3 also reports its version, not the limit of format 3.
	oversized := filepath.Join(t.TempDir(), "format-2-oversized.zip")
	entries := slices.DeleteFunc(readZIPEntries(t, crafted), func(entry zipEntry) bool {
		return entry.name == authorityName
	})
	writeZIPEntries(t, oversized, append(entries, zipEntry{
		name: authorityName, content: bytes.Repeat([]byte("a"), localtls.MaxAuthorityBundleBytes+1),
	}))
	if _, oversizedErr := Verify(ctx, oversized); !errors.Is(oversizedErr, ErrUnsupportedArchiveVersion) {
		t.Fatalf("Verify of a format 2 archive with a large authority entry error = %v", oversizedErr)
	}
	// The Restore preview stops with the same error.
	targetDataDir := filepath.Join(t.TempDir(), "restored")
	if _, err = PrepareRestore(ctx, RestoreInput{
		InputPath: crafted, DataDir: targetDataDir,
		Configuration: testConfiguration(t, targetDataDir, ""),
	}); !errors.Is(err, ErrUnsupportedArchiveVersion) {
		t.Fatalf("Restore preview error = %v; want %v", err, ErrUnsupportedArchiveVersion)
	}
}

func TestTheAuthorityEntryDoesNotCountAgainstTheAttachmentLimit(t *testing.T) {
	file := func(name string) *zip.File {
		return &zip.File{FileHeader: zip.FileHeader{Name: name, CompressedSize64: 1, UncompressedSize64: 1}}
	}
	files := []*zip.File{file(manifestName), file(databaseName), file(authorityName)}
	for index := range maxAttachmentEntries {
		files = append(files, file(fmt.Sprintf("attachments/%d", index)))
	}
	if err := errors.Join(validateArchiveResources(files), validateFormatEntries(files)); err != nil {
		t.Fatalf("the full Attachment limit with an authority entry: %v", err)
	}
	// One Attachment more is refused, whatever the other entries are.
	files[2] = file("attachments/one-more")
	if err := validateFormatEntries(files); err == nil ||
		err.Error() != "backup archive exceeds Attachment entry limit" {
		t.Fatalf("one Attachment above the limit error = %v", err)
	}
	if err := validateFormatEntries([]*zip.File{{FileHeader: zip.FileHeader{
		Name: authorityName, UncompressedSize64: localtls.MaxAuthorityBundleBytes + 1,
	}}}); err == nil || err.Error() != "backup authority entry exceeds size limit" {
		t.Fatalf("authority entry above its limit error = %v", err)
	}
}

func TestBuildRunsTheRestoreChecksOnTheSnapshot(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := store.Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	installation, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	snapshot := func() string {
		path := filepath.Join(t.TempDir(), "beamers.db")
		if snapshotErr := installation.Snapshot(ctx, path); snapshotErr != nil {
			t.Fatalf("snapshot: %v", snapshotErr)
		}
		return path
	}
	firstSnapshot, secondSnapshot := snapshot(), snapshot()
	if err = installation.Close(); err != nil {
		t.Fatalf("close installation: %v", err)
	}
	current, err := store.CurrentSchemaVersion()
	if err != nil {
		t.Fatalf("current schema: %v", err)
	}
	input := func(snapshotPath string, upgradeRollback bool) buildInput {
		return buildInput{
			create: CreateInput{
				DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments"),
				Mode: FullFidelity, Now: time.Now(), UpgradeRollback: upgradeRollback,
				Configuration: testConfiguration(t, dataDir, ""),
			},
			snapshotPath: snapshotPath,
			// A schema that this executable cannot restore.
			schemaVersion: current + 1,
			authority:     HostAuthority{State: AuthorityAbsent},
			archivePath:   filepath.Join(t.TempDir(), "archive"),
		}
	}
	if _, err = buildArchive(ctx, input(firstSnapshot, false)); err == nil ||
		!strings.Contains(err.Error(), "backup snapshot fails the Restore checks") {
		t.Fatalf("build of a snapshot that Restore refuses error = %v", err)
	}
	// The rollback Backup of an upgrade has an earlier schema and keeps its
	// own rule. A Sanitized build never takes the authority, even when the
	// caller gives a valid one.
	sanitized := input(secondSnapshot, true)
	sanitized.create.Mode = Sanitized
	sanitized.authority = writeTestAuthority(t, t.TempDir(), time.Now())
	manifest, err := buildArchive(ctx, sanitized)
	if err != nil {
		t.Fatalf("build of an upgrade rollback Backup: %v", err)
	}
	if manifest.Authority != nil {
		t.Fatalf("a Sanitized build holds the authority %+v", manifest.Authority)
	}
	for _, entry := range readZIPEntries(t, sanitized.archivePath) {
		if entry.name == authorityName {
			t.Fatal("a Sanitized build holds an authority entry")
		}
	}
}

// TestCheckPublishedSnapshotRunsEachRestoreCheck proves each check that the
// publication check shares with a Restore: each case fails one check only.
func TestCheckPublishedSnapshotRunsEachRestoreCheck(t *testing.T) {
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := store.Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("attachment")))
	seedBackupState(t, ctx, dataDir, filepath.Join("sha256", digest[:2], digest), digest, 10)
	installation, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	t.Cleanup(func() { _ = installation.Close() })
	current, err := store.CurrentSchemaVersion()
	if err != nil {
		t.Fatalf("current schema: %v", err)
	}
	fullFidelity := Manifest{
		Mode: FullFidelity, SchemaVersion: current,
		MinimumReaderSchemaVersion: current, MinimumWriterSchemaVersion: current,
	}
	// snapshot returns a snapshot with the host setup tokens removed, as a
	// Full-Fidelity Backup has it, and then changed by edit.
	snapshot := func(t *testing.T, edit string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "beamers.db")
		if snapshotErr := installation.Snapshot(ctx, path); snapshotErr != nil {
			t.Fatalf("snapshot: %v", snapshotErr)
		}
		if removeErr := store.RemoveHostSetupTokens(ctx, path); removeErr != nil {
			t.Fatalf("remove host setup tokens: %v", removeErr)
		}
		if edit == "" {
			return path
		}
		database, openErr := sql.Open("sqlite", path)
		if openErr != nil {
			t.Fatalf("open snapshot: %v", openErr)
		}
		_, execErr := database.ExecContext(ctx, edit)
		if editErr := errors.Join(execErr, database.Close()); editErr != nil {
			t.Fatalf("edit snapshot: %v", editErr)
		}
		return path
	}
	sanitized := fullFidelity
	sanitized.Mode = Sanitized

	tests := []struct {
		name     string
		edit     string
		manifest Manifest
		want     string
	}{
		{"a Full-Fidelity snapshot", "", fullFidelity, ""},
		{"a snapshot that the storage check refuses", "DELETE FROM installations", fullFidelity, "installation identity"},
		{"a snapshot from a newer schema", "", Manifest{
			Mode: FullFidelity, SchemaVersion: current + 1,
			MinimumReaderSchemaVersion: current + 1, MinimumWriterSchemaVersion: current + 1,
		}, "executable supports schema"},
		{"secrets in a Sanitized snapshot", "", sanitized, "sanitized Backup contains authentication material"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkErr := checkPublishedSnapshot(ctx, snapshot(t, test.edit), test.manifest)
			if test.want == "" {
				if checkErr != nil {
					t.Fatalf("check: %v", checkErr)
				}
				return
			}
			if checkErr == nil || !strings.Contains(checkErr.Error(), test.want) {
				t.Fatalf("check error = %v; want %q", checkErr, test.want)
			}
		})
	}

	// A snapshot that keeps a host setup token fails only that check.
	withToken := filepath.Join(t.TempDir(), "beamers.db")
	if err = installation.Snapshot(ctx, withToken); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err = checkPublishedSnapshot(ctx, withToken, fullFidelity); err == nil ||
		!strings.Contains(err.Error(), "Host Setup Token") {
		t.Fatalf("check of a snapshot with a host setup token error = %v", err)
	}
}

func TestAuthorityValidityWarning(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	authority := writeTestAuthority(t, dataDir, now)
	certificate := authority.parts.certificate
	tests := []struct {
		name string
		at   time.Time
		want string
	}{
		{"valid", now, ""},
		{"not yet valid", certificate.NotBefore.Add(-time.Second), "is not yet valid"},
		{"expired", certificate.NotAfter, "has expired"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			warning := authorityValidityWarning(certificate, test.at)
			if test.want == "" && warning != "" ||
				test.want != "" && (!strings.Contains(warning, test.want) ||
					!strings.Contains(warning, "self-signed mode refuses to start")) {
				t.Fatalf("warning = %q; want %q", warning, test.want)
			}
		})
	}
}

func TestSameAuthorityComparesTheEntryAndTheBundle(t *testing.T) {
	first := writeTestAuthority(t, t.TempDir(), time.Now())
	second := writeTestAuthority(t, t.TempDir(), time.Now())
	entry := bundleEntry(first.parts.bundle())
	verified := verifiedArchive{
		manifest:  Manifest{Authority: entry},
		authority: first.parts,
	}
	if !sameAuthority(verified, bundleEntry(first.parts.bundle()), first.parts.bundle()) {
		t.Fatal("the same authority does not compare equal")
	}
	if sameAuthority(verified, bundleEntry(second.parts.bundle()), first.parts.bundle()) {
		t.Fatal("a different manifest entry compares equal")
	}
	if sameAuthority(verified, entry, second.parts.bundle()) {
		t.Fatal("a different bundle compares equal")
	}
	if sameAuthority(verifiedArchive{}, nil, first.parts.bundle()) {
		t.Fatal("a missing authority compares equal to a written one")
	}
}

func TestReadZIPEntryRefusesMoreBytesThanTheLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "entries.zip")
	writeZIPEntries(t, path, []zipEntry{{name: "entry", content: []byte("12345")}})
	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if _, err = readZIPEntry(t.Context(), reader.File[0], 4); err == nil ||
		!strings.Contains(err.Error(), "exceeds size limit") {
		t.Fatalf("read above the limit error = %v", err)
	}
	content, err := readZIPEntry(t.Context(), reader.File[0], 5)
	if err != nil || string(content) != "12345" {
		t.Fatalf("read at the limit = %q, %v", content, err)
	}
}

// countdownContext is canceled after its Err method has returned nil the
// given number of times.
//
//nolint:containedctx // The test needs a context that cancels after a count of checks.
type countdownContext struct {
	context.Context
	remaining int
}

func (ctx *countdownContext) Err() error {
	if ctx.remaining > 0 {
		ctx.remaining--
		return nil
	}
	return context.Canceled
}

func TestWriteArchiveStopsWhenCanceled(t *testing.T) {
	directory := t.TempDir()
	snapshotPath := filepath.Join(directory, "snapshot")
	if err := os.WriteFile(snapshotPath, bytes.Repeat([]byte("d"), 1<<16), 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("attachment")))
	storageKey := filepath.Join("sha256", digest[:2], digest)
	attachmentPath := filepath.Join(directory, "attachments", storageKey)
	if err := os.MkdirAll(filepath.Dir(attachmentPath), 0o700); err != nil {
		t.Fatalf("create Attachment directory: %v", err)
	}
	mustWrite(t, attachmentPath, []byte("attachment"), 0o600)
	attachment := Attachment{StorageKey: storageKey, SHA256: digest, SizeBytes: 10}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name  string
		write func(*zip.Writer) error
	}{
		// A missing snapshot or Attachment shows that the entry stops
		// before it opens its file.
		{"before the database", func(writer *zip.Writer) error {
			return writeDatabaseEntry(canceled, writer, filepath.Join(directory, "missing"))
		}},
		{"during the database copy", func(writer *zip.Writer) error {
			return writeDatabaseEntry(&countdownContext{Context: t.Context(), remaining: 1}, writer, snapshotPath)
		}},
		{"before an Attachment", func(writer *zip.Writer) error {
			missing := attachment
			missing.StorageKey = filepath.Join("sha256", "00", strings.Repeat("0", 64))
			return writeAttachmentEntry(canceled, writer, filepath.Join(directory, "attachments"), missing)
		}},
		{"during an Attachment copy", func(writer *zip.Writer) error {
			return writeAttachmentEntry(
				&countdownContext{Context: t.Context(), remaining: 1},
				writer, filepath.Join(directory, "attachments"), attachment,
			)
		}},
		{"the whole archive", func(*zip.Writer) error {
			return writeArchive(canceled, archiveContent{
				archivePath:    filepath.Join(t.TempDir(), "archive"),
				snapshotPath:   snapshotPath,
				attachmentsDir: filepath.Join(directory, "attachments"),
				manifest:       Manifest{Attachments: []Attachment{attachment}},
			})
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.write(zip.NewWriter(io.Discard)); !errors.Is(err, context.Canceled) {
				t.Fatalf("write with a canceled context error = %v", err)
			}
		})
	}
}

func TestTheAuthorityEntryIsPrivateInTheArchive(t *testing.T) {
	authority := writeTestAuthority(t, t.TempDir(), time.Now())
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	if err := writeAuthorityEntry(writer, authority.parts.bundle()); err != nil {
		t.Fatalf("write authority entry: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	reader, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len()))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if len(reader.File) != 1 || reader.File[0].Mode() != 0o600 {
		t.Fatalf("authority entry mode = %v; want 0600", reader.File[0].Mode())
	}
}

// TestNoFormatVerbWritesTheAuthorityKey formats each value that holds the
// key bytes with each common verb. It looks for a part of the key as text,
// as hexadecimal, and as decimal bytes, so a numeric dump also fails.
func TestNoFormatVerbWritesTheAuthorityKey(t *testing.T) {
	authority := writeTestAuthority(t, t.TempDir(), time.Now())
	key := authority.parts.keyPEM[40:72]
	digits := make([]string, 0, 12)
	for _, value := range key[:12] {
		digits = append(digits, strconv.Itoa(int(value)))
	}
	decimal := strings.Join(digits, " ")
	forbidden := []string{
		string(key),
		hex.EncodeToString(key[:12]),
		strings.ToUpper(hex.EncodeToString(key[:12])),
		decimal,
		strings.ReplaceAll(decimal, " ", ", "),
	}
	values := map[string]any{
		"HostAuthority":   authority,
		"authorityParts":  authority.parts,
		"verifiedArchive": verifiedArchive{authority: authority.parts},
		"archiveContent":  archiveContent{authority: authority.parts.bundle()},
		"buildInput":      buildInput{authority: authority},
	}
	for name, value := range values {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
			shown := fmt.Sprintf(verb, value)
			for _, part := range forbidden {
				if strings.Contains(shown, part) {
					t.Errorf("%s with %s writes key bytes (%d bytes shown)", name, verb, len(shown))
				}
			}
		}
	}
}
