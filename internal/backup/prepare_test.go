package backup

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// preparedFixture is an installation with one Attachment and a snapshot of
// it.
type preparedFixture struct {
	dataDir        string
	attachmentsDir string
	attachmentPath string
	snapshot       func() string
	schemaVersion  int
}

func newPreparedFixture(t *testing.T) preparedFixture {
	t.Helper()
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := store.Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	attachmentsDir := filepath.Join(dataDir, "attachments")
	content := []byte("immutable attachment")
	digest := fmt.Sprintf("%x", sha256.Sum256(content))
	storageKey := filepath.Join("sha256", digest[:2], digest)
	attachmentPath := filepath.Join(attachmentsDir, storageKey)
	if err := os.MkdirAll(filepath.Dir(attachmentPath), 0o700); err != nil {
		t.Fatalf("prepare Attachment directory: %v", err)
	}
	if err := os.WriteFile(attachmentPath, content, 0o600); err != nil {
		t.Fatalf("write Attachment: %v", err)
	}
	seedBackupState(t, ctx, dataDir, storageKey, digest, int64(len(content)))
	schemaVersion, err := store.CurrentSchemaVersion()
	if err != nil {
		t.Fatalf("current schema: %v", err)
	}
	snapshot := func() string {
		t.Helper()
		source, openErr := store.OpenSnapshotSource(ctx, dataDir)
		if openErr != nil {
			t.Fatalf("open snapshot source: %v", openErr)
		}
		defer func() { _ = source.Close() }()
		path := filepath.Join(t.TempDir(), "beamers.db")
		if snapshotErr := source.VacuumInto(ctx, path); snapshotErr != nil {
			t.Fatalf("snapshot: %v", snapshotErr)
		}
		return path
	}
	return preparedFixture{
		dataDir: dataDir, attachmentsDir: attachmentsDir, attachmentPath: attachmentPath,
		snapshot: snapshot, schemaVersion: schemaVersion,
	}
}

func (fixture preparedFixture) prepare(t *testing.T, mode Mode) *PreparedArchive {
	t.Helper()
	prepared, err := PrepareArchive(t.Context(), PrepareInput{
		DataDir:        fixture.dataDir,
		AttachmentsDir: fixture.attachmentsDir,
		SnapshotPath:   fixture.snapshot(),
		SchemaVersion:  fixture.schemaVersion,
		Mode:           mode,
		CreatedAt:      time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
		Configuration:  testConfiguration(t, fixture.dataDir, fixture.attachmentsDir),
	})
	if err != nil {
		t.Fatalf("prepare archive: %v", err)
	}
	return prepared
}

// TestPreparedArchiveWritesAnArchiveThatVerifies proves the split steps:
// the archive that WriteTo writes passes Check and VerifyReader.
func TestPreparedArchiveWritesAnArchiveThatVerifies(t *testing.T) {
	fixture := newPreparedFixture(t)
	prepared := fixture.prepare(t, FullFidelity)
	var output bytes.Buffer
	if err := prepared.WriteTo(t.Context(), &output); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	reader := bytes.NewReader(output.Bytes())
	verified, err := prepared.Check(t.Context(), reader, reader.Size())
	if err != nil {
		t.Fatalf("check archive: %v", err)
	}
	if !verified.CreatedAt.Equal(prepared.Manifest().CreatedAt) || len(verified.Attachments) != 1 {
		t.Fatalf("verified Manifest = %+v", verified)
	}
	content, err := prepared.ContentBytes()
	if err != nil || content == 0 {
		t.Fatalf("content bytes = %d, %v", content, err)
	}
	if _, err = VerifyReader(t.Context(), reader, reader.Size()); err != nil {
		t.Fatalf("verify archive: %v", err)
	}
}

// TestPreparedArchiveHashesEachAttachmentWhileItWrites proves that an
// Attachment that changes after the inventory fails the write.
func TestPreparedArchiveHashesEachAttachmentWhileItWrites(t *testing.T) {
	fixture := newPreparedFixture(t)
	prepared := fixture.prepare(t, Sanitized)
	// The same size, other bytes.
	if err := os.WriteFile(fixture.attachmentPath, []byte("IMMUTABLE ATTACHMENT"), 0o600); err != nil {
		t.Fatalf("change Attachment: %v", err)
	}
	err := prepared.WriteTo(t.Context(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "Attachment Store integrity check failed") {
		t.Fatalf("write with a changed Attachment error = %v", err)
	}
}

// TestPreparedArchiveCheckRefusesAnotherSnapshot proves that Check ties the
// archive to the snapshot that the publication check accepted.
func TestPreparedArchiveCheckRefusesAnotherSnapshot(t *testing.T) {
	fixture := newPreparedFixture(t)
	fullFidelity := fixture.prepare(t, FullFidelity)
	sanitized := fixture.prepare(t, Sanitized)
	var output bytes.Buffer
	if err := sanitized.WriteTo(t.Context(), &output); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	reader := bytes.NewReader(output.Bytes())
	if _, err := fullFidelity.Check(t.Context(), reader, reader.Size()); err == nil ||
		!strings.Contains(err.Error(), "does not hold the checked snapshot") {
		t.Fatalf("check of another snapshot error = %v", err)
	}
}

// TestPreparedArchiveFormatHidesTheAuthority keeps key material out of each
// format verb.
func TestPreparedArchiveFormatHidesTheAuthority(t *testing.T) {
	fixture := newPreparedFixture(t)
	authority := writeTestAuthority(t, fixture.dataDir, time.Now())
	prepared := fixture.prepare(t, FullFidelity)
	if prepared.Manifest().Authority == nil {
		t.Fatal("a Full-Fidelity archive of a host with an authority holds none")
	}
	bundle := authority.parts.bundle()
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%q"} {
		text := fmt.Sprintf(verb, prepared)
		if strings.Contains(text, "PRIVATE KEY") || strings.Contains(text, fmt.Sprintf("%x", bundle[:16])) {
			t.Fatalf("format %s shows the authority", verb)
		}
	}
}
