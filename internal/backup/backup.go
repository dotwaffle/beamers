// Package backup creates and verifies versioned installation archives.
package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	pathpkg "path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/dotwaffle/beamers/internal/diskspace"
	"github.com/dotwaffle/beamers/internal/localtls"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

const (
	formatVersion        = 3
	manifestName         = "manifest.json"
	databaseName         = "database/beamers.db"
	maxAttachmentEntries = 32_768
	// maxArchiveEntries is the manifest, the database, the authority, and
	// the Attachments.
	maxArchiveEntries     = maxAttachmentEntries + 3
	maxManifestBytes      = 64 << 20
	maxDatabaseBytes      = 64 << 30
	maxAttachmentBytes    = 64 << 20
	maxArchiveOutputBytes = 128 << 30
)

// MaxArchiveBytes is the largest supported compressed Backup input.
const MaxArchiveBytes int64 = 65 << 30

// Mode identifies whether an archive contains authentication secrets.
type Mode string

const (
	// Sanitized excludes authentication secrets and is the default.
	Sanitized Mode = "Sanitized"
	// FullFidelity preserves authentication secrets.
	FullFidelity Mode = "FullFidelity"
)

// Manifest is the independently verifiable archive contract.
type Manifest struct {
	FormatVersion              int           `json:"format_version"`
	Mode                       Mode          `json:"mode"`
	SchemaVersion              int           `json:"schema_version"`
	MinimumReaderSchemaVersion int           `json:"minimum_reader_schema_version"`
	MinimumWriterSchemaVersion int           `json:"minimum_writer_schema_version"`
	CreatedAt                  time.Time     `json:"created_at"`
	DatabaseSHA256             string        `json:"database_sha256"`
	Configuration              Configuration `json:"configuration"`
	ConfigurationSHA256        string        `json:"configuration_sha256"`
	Attachments                []Attachment  `json:"attachments"`
	// Authority names the authority entry. Only a Full-Fidelity archive can
	// have one. A Sanitized manifest must not have the key at all.
	Authority *AuthorityEntry `json:"authority,omitempty"`
}

// Attachment identifies one immutable Attachment Store object.
type Attachment struct {
	StorageKey string `json:"storage_key"`
	SHA256     string `json:"sha256"`
	SizeBytes  int64  `json:"size_bytes"`
}

// CreateInput selects one installation and non-overwriting archive output.
type CreateInput struct {
	DataDir        string
	AttachmentsDir string
	OutputPath     string
	Mode           Mode
	Now            time.Time
	Configuration  Configuration
	// UpgradeRollback marks the rollback Backup of a schema upgrade. Its
	// snapshot has the schema before the upgrade, so the checks that an
	// ordinary Restore runs on a snapshot do not apply to it. The upgrade
	// verifies that Backup with its own rule.
	UpgradeRollback bool
}

// CreateReport says what a Backup left out. It is not part of the Manifest,
// so it does not change what Verify returns.
type CreateReport struct {
	// AuthorityOmitted is the reason why a Full-Fidelity Backup holds no
	// authority entry although the host has authority files that cannot be
	// used. It is empty in each other case. A caller shows it as a warning.
	AuthorityOmitted string
}

// RestoreInput selects one verified Backup and local destination.
type RestoreInput struct {
	InputPath                           string
	DataDir                             string
	AttachmentsDir                      string
	Configuration                       Configuration
	Replace                             bool
	ForceUnsupported                    bool
	ForceReason                         string
	AcknowledgeUnsupportedRisks         bool
	AcknowledgeConfigurationDifferences bool
}

// Create writes and verifies one installation Backup.
func Create(ctx context.Context, input CreateInput) (manifest Manifest, report CreateReport, returnErr error) {
	ctx = systemactor.NewContext(ctx, systemactor.Backup)
	if input.DataDir == "" {
		return Manifest{}, CreateReport{}, errors.New("backup data directory is required")
	}
	if input.AttachmentsDir == "" {
		input.AttachmentsDir = filepath.Join(input.DataDir, "attachments")
	}
	accessRoots := []string{input.DataDir}
	if store.UsesExternalAttachments(input.DataDir, input.AttachmentsDir) {
		accessRoots = append(accessRoots, input.AttachmentsDir)
	}
	releaseAccess, err := store.HoldExclusiveAccess(accessRoots...)
	if err != nil {
		return Manifest{}, CreateReport{}, err
	}
	defer func() {
		returnErr = errors.Join(returnErr, releaseAccess())
	}()
	installation, err := store.Open(ctx, input.DataDir)
	if err != nil {
		return Manifest{}, CreateReport{}, err
	}
	defer func() {
		returnErr = errors.Join(returnErr, installation.Close())
	}()
	if startupErr := installation.StartupError(); startupErr != nil {
		return Manifest{}, CreateReport{}, startupErr
	}
	return CreateWithStorage(ctx, installation, input)
}

// CreateWithStorage writes a Backup through an already open installation.
// It takes the snapshot, builds and checks the archive in a staging
// directory beside the output, and then publishes it.
func CreateWithStorage(
	ctx context.Context,
	installation *store.SQLite,
	input CreateInput,
) (Manifest, CreateReport, error) {
	if installation == nil || input.OutputPath == "" {
		return Manifest{}, CreateReport{}, errors.New("backup storage and output are required")
	}
	ctx = systemactor.NewContext(ctx, systemactor.Backup)
	input, err := normalizeCreateInput(input)
	if err != nil {
		return Manifest{}, CreateReport{}, err
	}
	if _, err = os.Stat(input.OutputPath); err == nil {
		return Manifest{}, CreateReport{}, errors.New("backup output already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return Manifest{}, CreateReport{}, fmt.Errorf("inspect Backup output: %w", err)
	}
	if preflightErr := preflightDiskSpace(preflightDiskSpaceInput{
		DataDir:        input.DataDir,
		AttachmentsDir: input.AttachmentsDir,
		OutputPath:     input.OutputPath,
		RequireFree:    diskspace.RequireFree,
	}); preflightErr != nil {
		return Manifest{}, CreateReport{}, preflightErr
	}

	workDir, err := os.MkdirTemp(filepath.Dir(input.OutputPath), ".beamers-backup-*")
	if err != nil {
		return Manifest{}, CreateReport{}, fmt.Errorf("create Backup staging directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(workDir)
	}()
	snapshotPath := filepath.Join(workDir, "beamers.db")
	schemaVersion := installation.SchemaVersion()
	if snapshotErr := installation.Snapshot(ctx, snapshotPath); snapshotErr != nil {
		return Manifest{}, CreateReport{}, snapshotErr
	}
	authority := HostAuthority{State: AuthorityAbsent}
	if input.Mode == FullFidelity && input.DataDir != "" {
		authority = InspectAuthority(input.DataDir)
	}
	stagedArchive := filepath.Join(workDir, "archive")
	manifest, err := buildArchive(ctx, buildInput{
		create:        input,
		snapshotPath:  snapshotPath,
		schemaVersion: schemaVersion,
		authority:     authority,
		archivePath:   stagedArchive,
	})
	if err != nil {
		return Manifest{}, CreateReport{}, err
	}
	// A canceled Backup publishes nothing.
	if cancelErr := ctx.Err(); cancelErr != nil {
		return Manifest{}, CreateReport{}, cancelErr
	}
	if err := installArchive(stagedArchive, input.OutputPath, syncDirectory); err != nil {
		return Manifest{}, CreateReport{}, err
	}
	// The archive is durable at this point, so the Backup has succeeded
	// regardless of whether the completion marker below can be written.
	// recordCompletion is documented as best-effort for exactly this
	// reason: failing the whole operation here would report the newly
	// published archive as a failed Backup, and a CLI or browser caller
	// retrying would then find "backup output already exists" instead.
	_ = recordCompletion(input.DataDir, manifest.CreatedAt)
	var report CreateReport
	if authority.State == AuthorityUnusable {
		report.AuthorityOmitted = authority.Reason
	}
	return manifest, report, nil
}

func normalizeCreateInput(input CreateInput) (CreateInput, error) {
	if input.Mode == "" {
		input.Mode = Sanitized
	}
	if input.Mode != Sanitized && input.Mode != FullFidelity {
		return CreateInput{}, errors.New("backup mode is invalid")
	}
	if input.Now.IsZero() {
		input.Now = time.Now().UTC()
	}
	if input.AttachmentsDir == "" {
		if input.DataDir == "" {
			return CreateInput{}, errors.New("backup Attachment Store root is required")
		}
		input.AttachmentsDir = filepath.Join(input.DataDir, "attachments")
	}
	return input, nil
}

// buildInput is what buildArchive needs: a closed database snapshot, the
// state of the host authority, and the staged archive path to create.
type buildInput struct {
	create        CreateInput
	snapshotPath  string
	schemaVersion int
	authority     HostAuthority
	archivePath   string
}

// Format keeps the authority bytes out of each format verb.
func (input buildInput) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprintf(state, "buildInput{archive: %s, authority: %v}", input.archivePath, input.authority)
}

// buildArchive removes the secrets that the mode excludes from the
// snapshot, writes the archive, and runs the publication checks: the
// snapshot passes the checks of an ordinary Restore (P2), and the archive
// verifies and holds exactly the authority that the build put in (P1, P3).
// The authority goes in only for a Full-Fidelity Backup with a valid host
// authority. It composes PrepareArchive, WriteTo and Check, which the
// scheduled Backup calls one by one.
func buildArchive(ctx context.Context, input buildInput) (Manifest, error) {
	prepared, err := prepareArchive(ctx, prepareInput{
		create:        input.create,
		snapshotPath:  input.snapshotPath,
		schemaVersion: input.schemaVersion,
		authority:     input.authority,
	})
	if err != nil {
		return Manifest{}, err
	}
	if writeErr := writeArchive(ctx, archiveContent{
		archivePath:    input.archivePath,
		snapshotPath:   prepared.snapshotPath,
		attachmentsDir: prepared.attachmentsDir,
		manifest:       prepared.manifest,
		authority:      prepared.bundle,
	}); writeErr != nil {
		return Manifest{}, writeErr
	}
	archive, err := os.Open(input.archivePath)
	if err != nil {
		return Manifest{}, errors.New("open Backup archive")
	}
	defer func() {
		_ = archive.Close()
	}()
	info, err := archive.Stat()
	if err != nil {
		return Manifest{}, errors.New("open Backup archive")
	}
	if _, err = prepared.Check(ctx, archive, info.Size()); err != nil {
		return Manifest{}, err
	}
	return prepared.Manifest(), nil
}

// PrepareInput selects a closed database snapshot and the Backup that
// PrepareArchive prepares from it.
type PrepareInput struct {
	// DataDir is the data directory whose local certificate authority a
	// Full-Fidelity Backup holds. Empty means no authority.
	DataDir        string
	AttachmentsDir string
	// SnapshotPath is a closed database snapshot that the Backup owns.
	// PrepareArchive changes it: it removes the secrets that the mode
	// excludes.
	SnapshotPath  string
	SchemaVersion int
	Mode          Mode
	// CreatedAt is the time just before the snapshot started.
	CreatedAt     time.Time
	Configuration Configuration
}

// PreparedArchive is a checked snapshot and the Manifest of the archive that
// WriteTo writes from it. Its format methods never show the authority.
type PreparedArchive struct {
	manifest       Manifest
	snapshotPath   string
	attachmentsDir string
	snapshotBytes  int64
	bundle         []byte
	report         CreateReport
}

// Format keeps the authority bytes out of each format verb.
func (prepared *PreparedArchive) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprintf(state, "PreparedArchive{mode: %s, authority: %d bytes}", prepared.manifest.Mode, len(prepared.bundle))
}

// PrepareArchive runs the local part of a Backup on a closed snapshot. It
// reads the Attachment inventory, removes the secrets that the mode
// excludes, runs the checks of an ordinary Restore on the snapshot (P2),
// hashes it, and reads the local certificate authority for a Full-Fidelity
// Backup. It reads no Attachment: WriteTo hashes each one while it writes.
func PrepareArchive(ctx context.Context, input PrepareInput) (*PreparedArchive, error) {
	ctx = systemactor.NewContext(ctx, systemactor.Backup)
	create, err := normalizeCreateInput(CreateInput{
		DataDir:        input.DataDir,
		AttachmentsDir: input.AttachmentsDir,
		Mode:           input.Mode,
		Now:            input.CreatedAt,
		Configuration:  input.Configuration,
	})
	if err != nil {
		return nil, err
	}
	if input.SnapshotPath == "" || input.SchemaVersion <= 0 {
		return nil, errors.New("backup snapshot and schema version are required")
	}
	authority := HostAuthority{State: AuthorityAbsent}
	if create.Mode == FullFidelity && create.DataDir != "" {
		authority = InspectAuthority(create.DataDir)
	}
	return prepareArchive(ctx, prepareInput{
		create:        create,
		snapshotPath:  input.SnapshotPath,
		schemaVersion: input.SchemaVersion,
		authority:     authority,
	})
}

// prepareInput is what prepareArchive needs: a closed database snapshot and
// the state of the host authority.
type prepareInput struct {
	create        CreateInput
	snapshotPath  string
	schemaVersion int
	authority     HostAuthority
}

func prepareArchive(ctx context.Context, input prepareInput) (*PreparedArchive, error) {
	storedAttachments, err := store.BackupAttachmentsFromSnapshot(ctx, input.snapshotPath)
	if err != nil {
		return nil, err
	}
	if input.create.Mode == Sanitized {
		err = store.SanitizeSnapshot(ctx, input.snapshotPath)
	} else {
		err = store.RemoveHostSetupTokens(ctx, input.snapshotPath)
	}
	if err != nil {
		return nil, err
	}
	manifest := Manifest{
		FormatVersion:              formatVersion,
		Mode:                       input.create.Mode,
		SchemaVersion:              input.schemaVersion,
		MinimumReaderSchemaVersion: input.schemaVersion,
		MinimumWriterSchemaVersion: input.schemaVersion,
		CreatedAt:                  input.create.Now.UTC(),
	}
	if !input.create.UpgradeRollback {
		if checkErr := checkPublishedSnapshot(ctx, input.snapshotPath, manifest); checkErr != nil {
			return nil, checkErr
		}
	}
	manifest.DatabaseSHA256, err = fileSHA256(ctx, input.snapshotPath)
	if err != nil {
		return nil, err
	}
	snapshotInfo, err := os.Stat(input.snapshotPath)
	if err != nil {
		return nil, errors.New("inspect Backup database snapshot")
	}
	manifest.Attachments = make([]Attachment, 0, len(storedAttachments))
	for _, stored := range storedAttachments {
		attachment := Attachment{
			StorageKey: stored.StorageKey,
			SHA256:     stored.SHA256,
			SizeBytes:  stored.SizeBytes,
		}
		if _, nameErr := attachmentArchiveName(attachment.StorageKey); nameErr != nil {
			return nil, nameErr
		}
		manifest.Attachments = append(manifest.Attachments, attachment)
	}
	manifest.Configuration, err = normalizeConfiguration(input.create.Configuration)
	if err != nil {
		return nil, err
	}
	manifest.ConfigurationSHA256, err = configurationSHA256(manifest.Configuration)
	if err != nil {
		return nil, err
	}
	prepared := &PreparedArchive{
		snapshotPath:   input.snapshotPath,
		attachmentsDir: input.create.AttachmentsDir,
		snapshotBytes:  snapshotInfo.Size(),
	}
	if input.create.Mode == FullFidelity && input.authority.State == AuthorityValid {
		prepared.bundle = input.authority.parts.bundle()
		manifest.Authority = &AuthorityEntry{
			SHA256:    input.authority.parts.sha256(),
			SizeBytes: int64(len(prepared.bundle)),
		}
	}
	if input.authority.State == AuthorityUnusable {
		prepared.report.AuthorityOmitted = input.authority.Reason
	}
	prepared.manifest = manifest
	return prepared, nil
}

// Manifest returns the Manifest that WriteTo writes.
func (prepared *PreparedArchive) Manifest() Manifest {
	manifest := prepared.manifest
	manifest.Attachments = slices.Clone(manifest.Attachments)
	if manifest.Authority != nil {
		entry := *manifest.Authority
		manifest.Authority = &entry
	}
	return manifest
}

// Report says what the Backup left out.
func (prepared *PreparedArchive) Report() CreateReport {
	return prepared.report
}

// ContentBytes is the size of the content that WriteTo copies: the
// snapshot, the Attachments and the authority. The archive adds its
// metadata to it, and compression can make it smaller.
func (prepared *PreparedArchive) ContentBytes() (uint64, error) {
	total := uint64(max(prepared.snapshotBytes, 0)) + uint64(len(prepared.bundle))
	for _, attachment := range prepared.manifest.Attachments {
		size := uint64(max(attachment.SizeBytes, 0))
		if size > math.MaxUint64-total {
			return 0, errors.New("backup content size overflows")
		}
		total += size
	}
	return total, nil
}

// WriteTo writes the archive to output. It hashes each Attachment while it
// copies it, and fails when an Attachment does not match the inventory of
// the snapshot. It stops when ctx is canceled.
func (prepared *PreparedArchive) WriteTo(ctx context.Context, output io.Writer) error {
	return writeArchiveTo(ctx, output, archiveContent{
		snapshotPath:   prepared.snapshotPath,
		attachmentsDir: prepared.attachmentsDir,
		manifest:       prepared.manifest,
		authority:      prepared.bundle,
	})
}

// Check runs the publication checks on a written archive: it verifies the
// archive (P1), which proves that the archive holds the snapshot that P2
// checked, and that it holds exactly the authority that the build put in
// (P3). It returns the verified Manifest.
func (prepared *PreparedArchive) Check(ctx context.Context, archive io.ReaderAt, size int64) (Manifest, error) {
	verified, err := verifyArchiveReader(ctx, archive, size)
	if err != nil {
		return Manifest{}, err
	}
	if verified.manifest.DatabaseSHA256 != prepared.manifest.DatabaseSHA256 {
		return Manifest{}, errors.New("backup archive does not hold the checked snapshot")
	}
	if !sameAuthority(verified, prepared.manifest.Authority, prepared.bundle) {
		return Manifest{}, errors.New("backup authority entry changed during the Backup")
	}
	return verified.manifest, nil
}

// sameAuthority reports whether the verified archive holds the authority
// entry that the build wrote.
func sameAuthority(verified verifiedArchive, entry *AuthorityEntry, bundle []byte) bool {
	return reflect.DeepEqual(verified.manifest.Authority, entry) &&
		bytes.Equal(verified.authority.bundle(), bundle)
}

// checkPublishedSnapshot runs the checks that an ordinary Restore runs on a
// snapshot, so that Beamers publishes no archive that it cannot restore.
func checkPublishedSnapshot(ctx context.Context, snapshotPath string, manifest Manifest) error {
	checks := errors.Join(
		validateCompatibility(manifest),
		store.ValidateSnapshot(ctx, snapshotPath),
		store.ValidateNoHostSetupTokens(ctx, snapshotPath),
	)
	if manifest.Mode == Sanitized {
		checks = errors.Join(checks, store.ValidateSanitizedSnapshot(ctx, snapshotPath))
	}
	if checks != nil {
		return fmt.Errorf("backup snapshot fails the Restore checks: %w", checks)
	}
	return nil
}

// completionMarkerName holds the timestamp of the most recently completed
// Backup, so diagnostics can report Backup age without scanning for
// archives (which may live outside DataDir, or be rotated away).
const completionMarkerName = ".beamers-last-backup"

// recordCompletion best-effort records that a Backup completed at
// completedAt. A caller without a DataDir (CreateWithStorage may run
// against an installation opened without one) has nowhere durable to
// record completion, so it is skipped rather than treated as an error.
func recordCompletion(dataDir string, completedAt time.Time) error {
	if dataDir == "" {
		return nil
	}
	marker := filepath.Join(dataDir, completionMarkerName)
	content := completedAt.UTC().Format(time.RFC3339Nano) + "\n"
	if err := os.WriteFile(marker, []byte(content), 0o600); err != nil {
		return fmt.Errorf("record Backup completion marker: %w", err)
	}
	return nil
}

// LastCompletedAt reports when the most recent Backup completed for the
// installation at dataDir. The second return value is false when no
// Backup has completed since the marker was introduced.
func LastCompletedAt(dataDir string) (time.Time, bool, error) {
	if dataDir == "" {
		return time.Time{}, false, nil
	}
	content, err := os.ReadFile(filepath.Join(dataDir, completionMarkerName)) //nolint:gosec // Fixed marker name under the configured data directory.
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read Backup completion marker: %w", err)
	}
	completedAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(content)))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse Backup completion marker: %w", err)
	}
	return completedAt, true, nil
}

// backupDiskSpaceMarginBytes covers the ZIP central directory, manifest,
// and filesystem metadata overhead the size estimate below does not
// itself account for.
const backupDiskSpaceMarginBytes = 64 << 20

// preflightDiskSpaceInput names the inputs preflightDiskSpace estimates a
// Backup's disk requirement from. RequireFree is an explicit dependency
// (rather than calling diskspace.RequireFree directly) so tests can
// exercise the refusal path without needing a filesystem that is
// actually full.
type preflightDiskSpaceInput struct {
	DataDir        string
	AttachmentsDir string
	OutputPath     string
	RequireFree    func(path string, neededBytes uint64) error
}

// preflightDiskSpace refuses to start a Backup when the filesystem holding
// its output cannot plausibly hold one. CreateWithStorage stages a full
// database snapshot alongside the archive it streams from that snapshot,
// and both live in the same directory as OutputPath until installArchive
// hardlinks the finished archive into place, so peak usage is one
// database-sized allowance for the snapshot plus a second for the
// archive's database and Attachment Store entries. Sanitized mode never
// grows the database, and ZIP compression is not counted, so this is
// conservative rather than exact.
func preflightDiskSpace(input preflightDiskSpaceInput) error {
	var databasePath string
	if input.DataDir != "" {
		databasePath = filepath.Join(input.DataDir, "beamers.db")
	}
	databaseBytes, err := diskspace.FileSize(databasePath)
	if err != nil {
		return err
	}
	attachmentsBytes, err := diskspace.DirSize(input.AttachmentsDir)
	if err != nil {
		return err
	}
	needed := 2*databaseBytes + attachmentsBytes + backupDiskSpaceMarginBytes
	if err := input.RequireFree(filepath.Dir(input.OutputPath), needed); err != nil {
		return fmt.Errorf("preflight Backup disk space: %w", err)
	}
	return nil
}

func installArchive(staged, output string, syncParent func(string) error) error {
	if err := os.Link(staged, output); err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.New("backup output already exists")
		}
		return fmt.Errorf("install Backup archive: %w", err)
	}
	if err := syncParent(filepath.Dir(output)); err != nil {
		return fmt.Errorf("sync Backup output directory: %w", err)
	}
	return nil
}

// ErrUnsupportedArchiveVersion reports an archive whose format version this
// executable does not read. Verify checks the version before each other
// rule. Use errors.AsType with *UnsupportedArchiveVersionError for the
// versions.
var ErrUnsupportedArchiveVersion = errors.New("backup archive format version is not supported")

// UnsupportedArchiveVersionError names the format version of an archive and
// the version that this executable reads.
type UnsupportedArchiveVersionError struct {
	Found     int
	Supported int
}

func (unsupported *UnsupportedArchiveVersionError) Error() string {
	return fmt.Sprintf(
		"backup archive format version %d is not supported: this executable reads only format version %d",
		unsupported.Found, unsupported.Supported,
	)
}

// Unwrap makes errors.Is match ErrUnsupportedArchiveVersion.
func (*UnsupportedArchiveVersionError) Unwrap() error { return ErrUnsupportedArchiveVersion }

func unsupportedArchiveVersion(found int) error {
	return &UnsupportedArchiveVersionError{Found: found, Supported: formatVersion}
}

// Verify validates one complete Backup without extracting it.
func Verify(ctx context.Context, archivePath string) (Manifest, error) {
	verified, err := verifyArchive(ctx, archivePath)
	return verified.manifest, err
}

// verifiedArchive is a verified manifest and the parsed authority entry. The
// authority is zero when the archive has no entry.
type verifiedArchive struct {
	manifest  Manifest
	authority authorityParts
}

// Format keeps the authority bytes out of each format verb.
func (verified verifiedArchive) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprintf(state, "verifiedArchive{mode: %s, authority: %v}", verified.manifest.Mode, verified.authority)
}

// archiveEntries are the entries of an archive, by role.
type archiveEntries struct {
	database    *zip.File
	authority   *zip.File
	attachments map[string]*zip.File
}

func verifyArchive(ctx context.Context, archivePath string) (verifiedArchive, error) {
	if err := ctx.Err(); err != nil {
		return verifiedArchive{}, err
	}
	input, err := os.Open(archivePath) //nolint:gosec // The caller names the archive to verify.
	if err != nil {
		return verifiedArchive{}, errors.New("open Backup archive")
	}
	defer func() {
		_ = input.Close()
	}()
	info, err := input.Stat()
	if err != nil {
		return verifiedArchive{}, errors.New("open Backup archive")
	}
	return verifyArchiveReader(ctx, input, info.Size())
}

// VerifyReader validates one complete Backup that the caller has open, such
// as a file opened through a directory handle. size is the size of the
// archive in bytes.
func VerifyReader(ctx context.Context, archive io.ReaderAt, size int64) (Manifest, error) {
	verified, err := verifyArchiveReader(ctx, archive, size)
	return verified.manifest, err
}

func verifyArchiveReader(ctx context.Context, input io.ReaderAt, size int64) (verifiedArchive, error) {
	if err := ctx.Err(); err != nil {
		return verifiedArchive{}, err
	}
	if size > MaxArchiveBytes {
		return verifiedArchive{}, errors.New("backup archive exceeds compressed size limit")
	}
	archive, err := zip.NewReader(input, size)
	if err != nil {
		return verifiedArchive{}, errors.New("open Backup archive")
	}
	if resourceErr := validateArchiveResources(archive.File); resourceErr != nil {
		return verifiedArchive{}, resourceErr
	}
	remainingOutputBytes := int64(maxArchiveOutputBytes)
	manifest, err := readArchiveManifest(ctx, archive.File, &remainingOutputBytes)
	if err != nil {
		return verifiedArchive{}, err
	}
	if formatErr := validateFormatEntries(archive.File); formatErr != nil {
		return verifiedArchive{}, formatErr
	}
	entries, err := sortArchiveEntries(archive.File)
	if err != nil {
		return verifiedArchive{}, err
	}
	if manifestErr := validateManifest(manifest); manifestErr != nil {
		return verifiedArchive{}, manifestErr
	}
	if entries.database == nil {
		return verifiedArchive{}, errors.New("backup manifest is invalid")
	}
	manifest.Configuration, err = normalizeConfiguration(manifest.Configuration)
	if err != nil {
		return verifiedArchive{}, errors.New("backup service configuration is invalid")
	}
	if databaseErr := verifyDatabaseEntry(ctx, entries.database, manifest, &remainingOutputBytes); databaseErr != nil {
		return verifiedArchive{}, databaseErr
	}
	if attachmentsErr := verifyAttachmentEntries(ctx, entries.attachments, manifest, &remainingOutputBytes); attachmentsErr != nil {
		return verifiedArchive{}, attachmentsErr
	}
	authority, err := verifyAuthorityEntry(ctx, entries.authority, manifest.Authority, &remainingOutputBytes)
	if err != nil {
		return verifiedArchive{}, err
	}
	return verifiedArchive{manifest: manifest, authority: authority}, nil
}

// readArchiveManifest decodes the one manifest of the archive. It checks the
// format version before each other rule, so an archive of another version
// reports only that. In a Sanitized manifest the authority key must be
// absent. A JSON key matches a field without regard to case, so the check
// does too.
func readArchiveManifest(
	ctx context.Context,
	files []*zip.File,
	remainingOutputBytes *int64,
) (Manifest, error) {
	var manifestFile *zip.File
	for _, file := range files {
		if file.Name != manifestName {
			continue
		}
		if manifestFile != nil {
			return Manifest{}, errors.New("backup archive contains a duplicate manifest")
		}
		manifestFile = file
	}
	if manifestFile == nil {
		return Manifest{}, errors.New("backup manifest is invalid")
	}
	var raw json.RawMessage
	manifestBytes, err := decodeZIPJSON(ctx, manifestFile, &raw)
	if err != nil {
		return Manifest{}, err
	}
	if budgetErr := consumeArchiveOutput(remainingOutputBytes, manifestBytes); budgetErr != nil {
		return Manifest{}, budgetErr
	}
	var version struct {
		FormatVersion int `json:"format_version"`
	}
	if err = json.Unmarshal(raw, &version); err != nil {
		return Manifest{}, errors.New("decode Backup manifest")
	}
	if version.FormatVersion != formatVersion {
		return Manifest{}, unsupportedArchiveVersion(version.FormatVersion)
	}
	var manifest Manifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return Manifest{}, errors.New("decode Backup manifest")
	}
	var keys map[string]json.RawMessage
	if err = json.Unmarshal(raw, &keys); err != nil {
		return Manifest{}, errors.New("decode Backup manifest")
	}
	for key, value := range keys {
		if !strings.EqualFold(key, "authority") {
			continue
		}
		if manifest.Mode != FullFidelity {
			return Manifest{}, errors.New("sanitized Backup manifest names a local certificate authority")
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || manifest.Authority == nil {
			return Manifest{}, errors.New("backup manifest authority is invalid")
		}
	}
	return manifest, nil
}

func sortArchiveEntries(files []*zip.File) (archiveEntries, error) {
	entries := archiveEntries{attachments: make(map[string]*zip.File)}
	for _, file := range files {
		switch file.Name {
		case manifestName:
			// readArchiveManifest has read it.
		case databaseName:
			if entries.database != nil {
				return archiveEntries{}, errors.New("backup archive contains a duplicate database")
			}
			entries.database = file
		case authorityName:
			if entries.authority != nil {
				return archiveEntries{}, errors.New("backup archive contains a duplicate authority entry")
			}
			entries.authority = file
		default:
			if !strings.HasPrefix(file.Name, "attachments/") {
				return archiveEntries{}, errors.New("backup archive contains an unknown entry")
			}
			if _, exists := entries.attachments[file.Name]; exists {
				return archiveEntries{}, errors.New("backup archive contains a duplicate attachment")
			}
			entries.attachments[file.Name] = file
		}
	}
	return entries, nil
}

func validateManifest(manifest Manifest) error {
	if manifest.Mode != Sanitized && manifest.Mode != FullFidelity ||
		manifest.SchemaVersion <= 0 ||
		manifest.MinimumReaderSchemaVersion <= 0 ||
		manifest.MinimumReaderSchemaVersion > manifest.SchemaVersion ||
		manifest.MinimumWriterSchemaVersion <= 0 ||
		manifest.MinimumWriterSchemaVersion > manifest.SchemaVersion ||
		manifest.Configuration.Version != configurationVersion ||
		len(manifest.ConfigurationSHA256) != sha256.Size*2 {
		return errors.New("backup manifest is invalid")
	}
	// readArchiveManifest has refused an authority in a Sanitized manifest.
	configurationHash, err := configurationSHA256(manifest.Configuration)
	if err != nil || configurationHash != manifest.ConfigurationSHA256 {
		return errors.New("backup service configuration integrity check failed")
	}
	return nil
}

func verifyDatabaseEntry(
	ctx context.Context,
	database *zip.File,
	manifest Manifest,
	remainingOutputBytes *int64,
) error {
	foundHash, foundSize, err := zipFileIntegrity(ctx, database, maxDatabaseBytes)
	if err != nil {
		return err
	}
	if uint64(foundSize) != database.UncompressedSize64 { //nolint:gosec // io.Copy sizes are nonnegative.
		return errors.New("backup database size does not match ZIP metadata")
	}
	if err := consumeArchiveOutput(remainingOutputBytes, foundSize); err != nil {
		return err
	}
	if foundHash != manifest.DatabaseSHA256 {
		return errors.New("backup database integrity check failed")
	}
	return nil
}

func verifyAttachmentEntries(
	ctx context.Context,
	archiveAttachments map[string]*zip.File,
	manifest Manifest,
	remainingOutputBytes *int64,
) error {
	seenKeys := make(map[string]struct{}, len(manifest.Attachments))
	for _, attachment := range manifest.Attachments {
		name, nameErr := attachmentArchiveName(attachment.StorageKey)
		if nameErr != nil || attachment.SizeBytes < 0 || len(attachment.SHA256) != sha256.Size*2 {
			return errors.New("backup attachment inventory is invalid")
		}
		if _, exists := seenKeys[attachment.StorageKey]; exists {
			return errors.New("backup attachment inventory contains a duplicate")
		}
		seenKeys[attachment.StorageKey] = struct{}{}
		file, exists := archiveAttachments[name]
		if !exists {
			return errors.New("backup archive is missing an attachment")
		}
		foundHash, foundSize, hashErr := zipFileIntegrity(ctx, file, maxAttachmentBytes)
		if hashErr != nil {
			return hashErr
		}
		if budgetErr := consumeArchiveOutput(remainingOutputBytes, foundSize); budgetErr != nil {
			return budgetErr
		}
		if foundHash != attachment.SHA256 || foundSize != attachment.SizeBytes {
			return errors.New("backup attachment integrity check failed")
		}
		delete(archiveAttachments, name)
	}
	if len(archiveAttachments) != 0 {
		return errors.New("backup archive contains an unreferenced attachment")
	}
	return nil
}

// verifyAuthorityEntry checks that the archive holds the authority entry if
// and only if the manifest names it, that the entry matches the manifest,
// and that it is a usable authority in canonical form.
func verifyAuthorityEntry(
	ctx context.Context,
	file *zip.File,
	entry *AuthorityEntry,
	remainingOutputBytes *int64,
) (authorityParts, error) {
	switch {
	case entry == nil && file == nil:
		return authorityParts{}, nil
	case entry == nil:
		return authorityParts{}, errors.New("backup archive contains an unreferenced authority entry")
	case file == nil:
		return authorityParts{}, errors.New("backup archive is missing its authority entry")
	}
	bundle, err := readZIPEntry(ctx, file, localtls.MaxAuthorityBundleBytes)
	if err != nil {
		return authorityParts{}, err
	}
	if err := consumeArchiveOutput(remainingOutputBytes, int64(len(bundle))); err != nil {
		return authorityParts{}, err
	}
	sum := sha256.Sum256(bundle)
	if hex.EncodeToString(sum[:]) != entry.SHA256 || int64(len(bundle)) != entry.SizeBytes {
		return authorityParts{}, errors.New("backup authority integrity check failed")
	}
	return parseAuthorityBundle(bundle)
}

// readZIPEntry reads one small entry whole. It checks the limit on the bytes
// that decompression gives, not on the ZIP metadata.
func readZIPEntry(ctx context.Context, file *zip.File, limit int64) ([]byte, error) {
	input, err := file.Open()
	if err != nil {
		return nil, errors.New("open Backup entry")
	}
	defer func() {
		_ = input.Close()
	}()
	content, err := io.ReadAll(io.LimitReader(cancelableReader(ctx, input), limit+1))
	if err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		return nil, errors.New("read Backup entry")
	}
	if int64(len(content)) > limit {
		return nil, errors.New("backup entry exceeds size limit")
	}
	if uint64(len(content)) != file.UncompressedSize64 {
		return nil, errors.New("backup entry size does not match ZIP metadata")
	}
	return content, nil
}

func consumeArchiveOutput(remaining *int64, size int64) error {
	if size > *remaining {
		return errors.New("backup archive exceeds expanded size limit")
	}
	*remaining -= size
	return nil
}

func validateArchiveResources(files []*zip.File) error {
	if len(files) > maxArchiveEntries {
		return errors.New("backup archive exceeds entry count limit")
	}
	var compressedBytes, outputBytes uint64
	for _, file := range files {
		switch {
		case file.Name == manifestName && file.UncompressedSize64 > maxManifestBytes:
			return errors.New("backup manifest exceeds size limit")
		case file.Name == databaseName && file.UncompressedSize64 > maxDatabaseBytes:
			return errors.New("backup database exceeds size limit")
		case strings.HasPrefix(file.Name, "attachments/") &&
			file.UncompressedSize64 > maxAttachmentBytes:
			return errors.New("backup Attachment exceeds size limit")
		}
		if file.CompressedSize64 > uint64(MaxArchiveBytes)-compressedBytes {
			return errors.New("backup archive exceeds compressed size limit")
		}
		compressedBytes += file.CompressedSize64
		if file.UncompressedSize64 > maxArchiveOutputBytes-outputBytes {
			return errors.New("backup archive exceeds expanded size limit")
		}
		outputBytes += file.UncompressedSize64
	}
	return nil
}

// validateFormatEntries checks the entry limits of archive format 3 before
// any entry other than the manifest is read. Verify runs it after the
// version check, so an archive of another format reports its version.
func validateFormatEntries(files []*zip.File) error {
	attachmentEntries := 0
	for _, file := range files {
		if file.Name == authorityName && file.UncompressedSize64 > localtls.MaxAuthorityBundleBytes {
			return errors.New("backup authority entry exceeds size limit")
		}
		// The authority entry does not count against the Attachment limit.
		if strings.HasPrefix(file.Name, "attachments/") {
			attachmentEntries++
			if attachmentEntries > maxAttachmentEntries {
				return errors.New("backup archive exceeds Attachment entry limit")
			}
		}
	}
	return nil
}

// Restore prepares and applies one verified Backup without replacing existing state.
func Restore(ctx context.Context, input RestoreInput) (RestoreResult, error) {
	ctx = systemactor.NewContext(ctx, systemactor.Backup)
	plan, err := PrepareRestore(ctx, input)
	if err != nil {
		return RestoreResult{}, err
	}
	return applyHeldRestore(ctx, plan.JournalPath, heldApply{
		options: ApplyOptions{
			AcknowledgeUnsupportedRisks:         input.AcknowledgeUnsupportedRisks,
			AcknowledgeConfigurationDifferences: input.AcknowledgeConfigurationDifferences,
		},
		expected: &plan,
	})
}

func extractRestore(
	ctx context.Context,
	archivePath, dataDir, attachmentsDir string,
	manifest Manifest,
) error {
	archive, err := zip.OpenReader(archivePath)
	if err != nil {
		return errors.New("open staged Restore archive")
	}
	defer func() {
		_ = archive.Close()
	}()
	destinations := map[string]string{
		databaseName: filepath.Join(dataDir, "beamers.db"),
	}
	for _, attachment := range manifest.Attachments {
		name, nameErr := attachmentArchiveName(attachment.StorageKey)
		if nameErr != nil {
			return nameErr
		}
		destinations[name] = filepath.Join(attachmentsDir, attachment.StorageKey)
	}
	remainingOutputBytes := int64(maxArchiveOutputBytes)
	for _, file := range archive.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		destination, wanted := destinations[file.Name]
		if !wanted {
			continue
		}
		limit := int64(maxAttachmentBytes)
		if file.Name == databaseName {
			limit = maxDatabaseBytes
		}
		size, extractErr := extractFile(ctx, file, destination, limit)
		if extractErr != nil {
			return extractErr
		}
		if budgetErr := consumeArchiveOutput(
			&remainingOutputBytes,
			size,
		); budgetErr != nil {
			return budgetErr
		}
		delete(destinations, file.Name)
	}
	if len(destinations) != 0 {
		return errors.New("restore archive is incomplete")
	}
	return nil
}

func extractFile(
	ctx context.Context,
	file *zip.File,
	destination string,
	limit int64,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return 0, errors.New("prepare Restore destination")
	}
	input, err := file.Open()
	if err != nil {
		return 0, errors.New("open Restore entry")
	}
	defer func() {
		_ = input.Close()
	}()
	if file.UncompressedSize64 > uint64(limit) || //nolint:gosec // Fixed positive archive limits.
		file.UncompressedSize64 > math.MaxInt64 {
		return 0, errors.New("restore entry exceeds size limit")
	}
	output, err := os.OpenFile( //nolint:gosec // Fixed names and validated storage keys.
		destination,
		os.O_CREATE|os.O_EXCL|os.O_WRONLY,
		0o600,
	)
	if err != nil {
		return 0, errors.New("create Restore entry")
	}
	size, err := io.CopyN(
		output,
		cancelableReader(ctx, input),
		limit+1,
	)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = output.Close()
		if contextErr := ctx.Err(); contextErr != nil {
			return 0, contextErr
		}
		return 0, errors.New("extract Restore entry")
	}
	if size > limit {
		_ = output.Close()
		return 0, errors.New("restore entry exceeds size limit")
	}
	if size != int64(file.UncompressedSize64) {
		_ = output.Close()
		return 0, errors.New("restore entry size does not match ZIP metadata")
	}
	if err = ctx.Err(); err != nil {
		_ = output.Close()
		return 0, err
	}
	if err = output.Sync(); err != nil {
		_ = output.Close()
		return 0, errors.New("sync Restore entry")
	}
	if err = output.Close(); err != nil {
		return 0, errors.New("close Restore entry")
	}
	return size, nil
}

func requireAbsent(target, description string) error {
	if _, err := os.Stat(target); err == nil {
		return errors.New(description + " already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect %s: %w", description, err)
	}
	return nil
}

func copyFileExclusive(
	ctx context.Context,
	source, destination string,
) (returnErr error) {
	created := false
	defer func() {
		if created && returnErr != nil {
			returnErr = errors.Join(returnErr, os.Remove(destination))
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	input, err := os.Open(source) //nolint:gosec // Explicit host-authorized Backup path.
	if err != nil {
		return errors.New("open Restore archive")
	}
	defer func() {
		returnErr = errors.Join(returnErr, input.Close())
	}()
	info, err := input.Stat()
	if err != nil {
		return errors.New("inspect Restore archive")
	}
	if info.Size() > MaxArchiveBytes {
		return errors.New("restore archive exceeds compressed size limit")
	}
	output, err := os.OpenFile( //nolint:gosec // Private process-owned Restore staging root.
		destination,
		os.O_CREATE|os.O_EXCL|os.O_WRONLY,
		0o600,
	)
	if err != nil {
		return errors.New("create staged Restore archive")
	}
	created = true
	defer func() {
		returnErr = errors.Join(returnErr, output.Close())
	}()
	size, err := io.Copy(
		output,
		io.LimitReader(
			cancelableReader(ctx, input),
			MaxArchiveBytes+1,
		),
	)
	if err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		return errors.New("stage Restore archive")
	}
	if size > MaxArchiveBytes {
		return errors.New("restore archive exceeds compressed size limit")
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	return output.Sync()
}

// archiveContent is what writeArchive puts in an archive. authority is the
// canonical bundle, or nil for no authority entry.
type archiveContent struct {
	archivePath    string
	snapshotPath   string
	attachmentsDir string
	manifest       Manifest
	authority      []byte
}

// Format keeps the authority bytes out of each format verb.
func (content archiveContent) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprintf(state, "archiveContent{archive: %s, authority: %d bytes}", content.archivePath, len(content.authority))
}

// writeArchive writes the archive entries in order. It stops before each
// database or Attachment entry and during each copy when ctx is canceled.
func writeArchive(ctx context.Context, content archiveContent) (returnErr error) {
	output, err := os.OpenFile(
		content.archivePath,
		os.O_WRONLY|os.O_CREATE|os.O_EXCL,
		0o600,
	)
	if err != nil {
		return fmt.Errorf("create Backup archive: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, output.Close())
	}()
	if writeErr := writeArchiveTo(ctx, output, content); writeErr != nil {
		return writeErr
	}
	return output.Sync()
}

// writeArchiveTo writes the archive entries to output in order. The caller
// syncs output.
func writeArchiveTo(ctx context.Context, output io.Writer, content archiveContent) error {
	writer := zip.NewWriter(output)
	manifestEntry, err := writer.CreateHeader(&zip.FileHeader{
		Name: manifestName, Method: zip.Deflate,
	})
	if err != nil {
		return errors.New("create Backup manifest entry")
	}
	if err = json.NewEncoder(manifestEntry).Encode(content.manifest); err != nil {
		return errors.New("encode Backup manifest")
	}
	if databaseErr := writeDatabaseEntry(ctx, writer, content.snapshotPath); databaseErr != nil {
		return databaseErr
	}
	if authorityErr := writeAuthorityEntry(writer, content.authority); authorityErr != nil {
		return authorityErr
	}
	for _, attachment := range content.manifest.Attachments {
		if attachmentErr := writeAttachmentEntry(ctx, writer, content.attachmentsDir, attachment); attachmentErr != nil {
			return attachmentErr
		}
	}
	if err = writer.Close(); err != nil {
		return copyFailure(ctx, "close Backup archive")
	}
	return nil
}

func writeDatabaseEntry(ctx context.Context, writer *zip.Writer, snapshotPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entry, err := writer.CreateHeader(&zip.FileHeader{
		Name: databaseName, Method: zip.Deflate,
	})
	if err != nil {
		return errors.New("create Backup database entry")
	}
	database, err := os.Open(snapshotPath) //nolint:gosec // The snapshot is in the private Backup staging directory.
	if err != nil {
		return errors.New("open Backup database snapshot")
	}
	_, copyErr := io.Copy(entry, cancelableReader(ctx, database))
	closeErr := database.Close()
	if copyErr != nil {
		return copyFailure(ctx, "write Backup database snapshot")
	}
	if closeErr != nil {
		return errors.New("close Backup database snapshot")
	}
	return nil
}

// writeAuthorityEntry writes the authority bundle, if there is one. The
// entry has mode 0600, so that a tool that keeps the modes of an archive
// extracts the signing key as a private file.
func writeAuthorityEntry(writer *zip.Writer, bundle []byte) error {
	if bundle == nil {
		return nil
	}
	header := &zip.FileHeader{Name: authorityName, Method: zip.Deflate}
	header.SetMode(0o600)
	entry, err := writer.CreateHeader(header)
	if err != nil {
		return errors.New("create Backup authority entry")
	}
	if _, err = entry.Write(bundle); err != nil {
		return errors.New("write Backup authority entry")
	}
	return nil
}

func writeAttachmentEntry(
	ctx context.Context,
	writer *zip.Writer,
	attachmentsDir string,
	attachment Attachment,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := attachmentArchiveName(attachment.StorageKey)
	if err != nil {
		return err
	}
	entry, err := writer.CreateHeader(&zip.FileHeader{
		Name: name, Method: zip.Store,
	})
	if err != nil {
		return errors.New("create Backup Attachment entry")
	}
	input, err := openAttachment(attachmentsDir, attachment.StorageKey)
	if err != nil {
		return err
	}
	// Hash the bytes while they are written, so the archive holds what the
	// inventory of the snapshot names.
	digest := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(entry, digest), io.LimitReader(
		cancelableReader(ctx, input), maxAttachmentBytes+1,
	))
	closeErr := input.Close()
	if copyErr != nil {
		return copyFailure(ctx, "write Backup Attachment")
	}
	if closeErr != nil {
		return errors.New("write Backup Attachment")
	}
	if hex.EncodeToString(digest.Sum(nil)) != attachment.SHA256 || size != attachment.SizeBytes {
		return errors.New("Attachment Store integrity check failed")
	}
	return nil
}

// copyFailure returns the cancellation error when ctx is canceled, and the
// message otherwise.
func copyFailure(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(message)
}

func verifyAttachment(ctx context.Context, root string, attachment Attachment) error {
	input, err := openAttachment(root, attachment.StorageKey)
	if err != nil {
		return err
	}
	foundHash, foundSize, hashErr := readerIntegrity(ctx, input)
	closeErr := input.Close()
	if hashErr != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		return errors.New("read Backup Attachment")
	}
	if closeErr != nil {
		return errors.New("read Backup Attachment")
	}
	if foundHash != attachment.SHA256 || foundSize != attachment.SizeBytes {
		return errors.New("Attachment Store integrity check failed")
	}
	return nil
}

func openAttachment(root, storageKey string) (*os.File, error) {
	if _, err := attachmentArchiveName(storageKey); err != nil {
		return nil, err
	}
	attachmentPath := filepath.Join(root, storageKey)
	info, err := os.Lstat(attachmentPath)
	if err != nil {
		return nil, errors.New("open referenced Attachment")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("referenced Attachment is not a regular file")
	}
	input, err := os.Open(attachmentPath) //nolint:gosec // Configured root plus validated logical key.
	if err != nil {
		return nil, errors.New("open referenced Attachment")
	}
	return input, nil
}

func attachmentArchiveName(storageKey string) (string, error) {
	if storageKey == "" ||
		filepath.IsAbs(storageKey) ||
		filepath.Clean(storageKey) != storageKey ||
		slices.Contains(strings.FieldsFunc(storageKey, func(character rune) bool {
			return character == '/' || character == '\\'
		}), "..") {
		return "", errors.New("Attachment storage key is unsafe")
	}
	return pathpkg.Join("attachments", filepath.ToSlash(storageKey)), nil
}

func decodeZIPJSON(
	ctx context.Context,
	file *zip.File,
	destination any,
) (int64, error) {
	input, err := file.Open()
	if err != nil {
		return 0, errors.New("open Backup manifest")
	}
	defer func() {
		_ = input.Close()
	}()
	limited := &io.LimitedReader{
		R: cancelableReader(ctx, input),
		N: maxManifestBytes + 1,
	}
	decoder := json.NewDecoder(limited)
	if err = decoder.Decode(destination); err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return 0, contextErr
		}
		return 0, errors.New("decode Backup manifest")
	}
	if err = decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if contextErr := ctx.Err(); contextErr != nil {
			return 0, contextErr
		}
		return 0, errors.New("backup manifest contains trailing content")
	}
	size := maxManifestBytes + 1 - limited.N
	if size > maxManifestBytes {
		return 0, errors.New("backup manifest exceeds size limit")
	}
	if uint64(size) != file.UncompressedSize64 { //nolint:gosec // LimitedReader sizes are nonnegative.
		return 0, errors.New("backup manifest size does not match ZIP metadata")
	}
	return size, ctx.Err()
}

func fileSHA256(ctx context.Context, filePath string) (string, error) {
	input, err := os.Open(filePath) //nolint:gosec // Private process-owned Backup staging.
	if err != nil {
		return "", errors.New("open Backup database snapshot")
	}
	defer func() {
		_ = input.Close()
	}()
	return readerSHA256(ctx, input)
}

func zipFileIntegrity(
	ctx context.Context,
	file *zip.File,
	limit int64,
) (string, int64, error) {
	input, err := file.Open()
	if err != nil {
		return "", 0, errors.New("open Backup entry")
	}
	defer func() {
		_ = input.Close()
	}()
	limited := &io.LimitedReader{
		R: cancelableReader(ctx, input),
		N: limit + 1,
	}
	digest, size, err := readerIntegrity(ctx, limited)
	if err != nil {
		return "", 0, err
	}
	if size > limit {
		return "", 0, errors.New("backup entry exceeds size limit")
	}
	return digest, size, nil
}

func readerSHA256(ctx context.Context, input io.Reader) (string, error) {
	digest, _, err := readerIntegrity(ctx, input)
	return digest, err
}

func readerIntegrity(ctx context.Context, input io.Reader) (string, int64, error) {
	digest := sha256.New()
	size, err := io.Copy(digest, cancelableReader(ctx, input))
	if err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return "", 0, contextErr
		}
		return "", 0, errors.New("hash Backup content")
	}
	return hex.EncodeToString(digest.Sum(nil)), size, nil
}

func cancelableReader(ctx context.Context, input io.Reader) io.Reader {
	return readerFunc(func(buffer []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		count, err := input.Read(buffer)
		if contextErr := ctx.Err(); contextErr != nil {
			return count, contextErr
		}
		return count, err
	})
}

type readerFunc func([]byte) (int, error)

func (read readerFunc) Read(buffer []byte) (int, error) {
	return read(buffer)
}
