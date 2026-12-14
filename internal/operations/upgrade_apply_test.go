package operations

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/diskspace"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// Before the first version-one release the committed history holds only
// 0001_baseline.sql (ADR 0034). PrepareUpgrade then refuses each database:
// the current schema needs no migration, and no older prefix is managed.
// Apply is not reachable through PrepareUpgrade, so these tests build the
// coordinator around a current installation with its empty plan. Apply
// then runs its real Backup, verification, Audit Entry, snapshot, staged
// migration check, cutover, and validation. No migration SQL runs.

// currentSchemaUpgrade holds exclusive access to an installation at the
// current schema and opens it as the source of an upgrade with an empty
// plan, as PrepareUpgrade would do for a plan with steps.
func currentSchemaUpgrade(
	t *testing.T,
	dataDir string,
	requiresApproval bool,
	blockers []string,
) *Upgrade {
	t.Helper()
	upgrade, err := PrepareCurrentSchemaUpgradeForTest(
		t.Context(),
		OpenConfig{DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments")},
		requiresApproval,
		blockers,
	)
	if err != nil {
		t.Fatalf("prepare current-schema upgrade: %v", err)
	}
	return upgrade
}

// upgradeLeftovers returns the names that an upgrade left next to the data
// directory, apart from the rollback Backup. It includes the upgrade
// journal, which a reopen would recover and remove.
func upgradeLeftovers(t *testing.T, dataDir string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(
		filepath.Dir(dataDir),
		"."+filepath.Base(dataDir)+".beamers-upgrade*",
	))
	if err != nil {
		t.Fatalf("list upgrade files: %v", err)
	}
	leftovers := make([]string, 0, len(found)+1)
	for _, path := range found {
		if !strings.Contains(filepath.Base(path), ".beamers-upgrade-backup-") {
			leftovers = append(leftovers, filepath.Base(path))
		}
	}
	journal := upgradeJournalPath(dataDir)
	if _, err = os.Lstat(journal); err == nil {
		leftovers = append(leftovers, filepath.Base(journal))
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspect upgrade journal: %v", err)
	}
	return leftovers
}

// requireUpgradeLocksHeld proves that the coordinator still holds both
// locks of the installation: the exclusive access to its roots, and the
// installation lock of the store. It probes each lock alone.
func requireUpgradeLocksHeld(t *testing.T, dataDir string) {
	t.Helper()
	release, err := store.HoldExclusiveAccess(dataDir)
	if err == nil {
		_ = release()
	}
	if !errors.Is(err, store.ErrInstallationInUse) {
		t.Errorf("exclusive access after the refusal: error = %v, want %v", err, store.ErrInstallationInUse)
	}
	ctx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	source, err := store.Open(ctx, dataDir)
	if source != nil {
		_ = source.Close()
	}
	if !errors.Is(err, store.ErrInstallationInUse) {
		t.Errorf("store open after the refusal: error = %v, want %v", err, store.ErrInstallationInUse)
	}
}

func upgradeBackupRoots(t *testing.T, dataDir string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(
		filepath.Dir(dataDir),
		"."+filepath.Base(dataDir)+".beamers-upgrade-backup-*",
	))
	if err != nil {
		t.Fatalf("list upgrade Backups: %v", err)
	}
	return found
}

// requireVerifiedRollbackBackup proves that the rollback Backup of result
// exists outside the data directory and verifies to its manifest.
func requireVerifiedRollbackBackup(t *testing.T, dataDir string, result UpgradeResult) {
	t.Helper()
	if result.BackupPath == "" {
		t.Fatal("upgrade result names no rollback Backup")
	}
	if strings.HasPrefix(result.BackupPath, dataDir+string(filepath.Separator)) {
		t.Fatalf("rollback Backup %s is inside the data directory", result.BackupPath)
	}
	verified, err := backup.Verify(t.Context(), result.BackupPath)
	if err != nil {
		t.Fatalf("verify rollback Backup: %v", err)
	}
	if !reflect.DeepEqual(verified, result.Manifest) {
		t.Fatalf("verified rollback Backup manifest = %+v, want %+v", verified, result.Manifest)
	}
	if result.Manifest.SchemaVersion != result.FromVersion {
		t.Fatalf("rollback Backup schema = %d, want %d", result.Manifest.SchemaVersion, result.FromVersion)
	}
}

// TestApplyUpgradeKeepsARestorableRollbackBackup guards the success path:
// a Sanitized rollback Backup of the original database and Attachments is
// kept outside the data directory, the cutover leaves no state behind, the
// installation opens with its data, and the Backup restores that data.
func TestApplyUpgradeKeepsARestorableRollbackBackup(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeInstallation(t)
	addStagedEvent(t, filepath.Join(dataDir, "beamers.db"))
	content := []byte("slides of the original generation")
	attachment := addStoredAttachment(t, dataDir, content)
	upgrade := currentSchemaUpgrade(t, dataDir, false, nil)
	result, err := upgrade.Apply(t.Context(), UpgradeApproval{})
	if err != nil {
		t.Fatalf("apply upgrade: %v", err)
	}
	requireVerifiedRollbackBackup(t, dataDir, result)
	if result.Manifest.Mode != backup.Sanitized {
		t.Errorf("rollback Backup mode = %q, want %q", result.Manifest.Mode, backup.Sanitized)
	}
	if !reflect.DeepEqual(result.Manifest.Attachments, []backup.Attachment{attachment}) {
		t.Errorf("rollback Backup Attachments = %+v, want %+v", result.Manifest.Attachments, attachment)
	}
	if leftovers := upgradeLeftovers(t, dataDir); len(leftovers) != 0 {
		t.Errorf("upgrade left %q", leftovers)
	}
	requireAbsent(t, upgradeJournalPath(dataDir), "upgrade journal")
	requireInstallationOpens(t, dataDir)
	if got := countEvents(t, filepath.Join(dataDir, "beamers.db")); got != 1 {
		t.Errorf("Events after the upgrade = %d, want 1", got)
	}

	restoredDir := filepath.Join(t.TempDir(), "restored")
	configuration, err := backup.LoadConfiguration(restoredDir, "")
	if err != nil {
		t.Fatalf("load Restore configuration: %v", err)
	}
	if _, err = backup.Restore(t.Context(), backup.RestoreInput{
		InputPath:                           result.BackupPath,
		DataDir:                             restoredDir,
		Configuration:                       configuration,
		AcknowledgeConfigurationDifferences: true,
	}); err != nil {
		t.Fatalf("restore rollback Backup: %v", err)
	}
	requireInstallationOpens(t, restoredDir)
	if got := countEvents(t, filepath.Join(restoredDir, "beamers.db")); got != 1 {
		t.Errorf("Events of the restored rollback Backup = %d, want 1", got)
	}
	restored, err := os.ReadFile(filepath.Join(restoredDir, "attachments", attachment.StorageKey))
	if err != nil || !bytes.Equal(restored, content) {
		t.Errorf("restored Attachment = %q, %v; want %q", restored, err, content)
	}
	if got := countLinkedAttachmentVersions(t, filepath.Join(restoredDir, "beamers.db"), attachment.StorageKey); got != 1 {
		t.Errorf("restored Attachment versions with their Attachment = %d, want 1", got)
	}
}

// TestApplyApprovedUpgradeRecordsItsAuditEntry guards that an upgrade that
// requires approval keeps a Full-Fidelity rollback Backup and records the
// approval in an Audit Entry that the installed database keeps. A
// force-live upgrade records its own action.
func TestApplyApprovedUpgradeRecordsItsAuditEntry(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		blockers   []string
		forceLive  bool
		wantAction string
	}{
		{name: "approval", wantAction: "ApproveStorageUpgrade"},
		{
			name:     "force-live approval",
			blockers: []string{"Live Session"}, forceLive: true,
			wantAction: "ForceLiveStorageUpgrade",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dataDir := initializeUpgradeInstallation(t)
			upgrade := currentSchemaUpgrade(t, dataDir, true, test.blockers)
			result, err := upgrade.Apply(t.Context(), UpgradeApproval{
				ApproveConsequences: true, AcknowledgeNoDownMigration: true,
				ForceLive: test.forceLive, Reason: "  planned maintenance  ",
				HostAuthority: true, PreviewDigest: upgrade.Plan().PreviewDigest,
			})
			if err != nil {
				t.Fatalf("apply approved upgrade: %v", err)
			}
			requireVerifiedRollbackBackup(t, dataDir, result)
			if result.Manifest.Mode != backup.FullFidelity {
				t.Errorf("rollback Backup mode = %q, want %q", result.Manifest.Mode, backup.FullFidelity)
			}
			database, err := sql.Open("sqlite", filepath.Join(dataDir, "beamers.db"))
			if err != nil {
				t.Fatalf("open installed database: %v", err)
			}
			var action, actorKind, reason, note string
			err = database.QueryRowContext(
				t.Context(),
				"SELECT action, actor_kind, reason, note FROM audit_entries "+
					"WHERE action LIKE '%StorageUpgrade'",
			).Scan(&action, &actorKind, &reason, &note)
			if closeErr := database.Close(); closeErr != nil {
				t.Fatalf("close installed database: %v", closeErr)
			}
			if err != nil {
				t.Fatalf("read upgrade Audit Entry: %v", err)
			}
			if action != test.wantAction || actorKind != "Host" ||
				reason != "planned maintenance" ||
				!strings.Contains(note, "verified Backup "+filepath.Base(result.BackupPath)) {
				t.Errorf("upgrade Audit Entry = %q/%q/%q/%q, want action %q",
					action, actorKind, reason, note, test.wantAction)
			}
		})
	}
}

// TestApplyRefusesAnIncompleteApprovalBeforeTheBackup guards that a
// refused approval takes no Backup and changes nothing. The coordinator
// stays prepared: it keeps exclusive access, and a later complete approval
// applies it.
func TestApplyRefusesAnIncompleteApprovalBeforeTheBackup(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeInstallation(t)
	upgrade := currentSchemaUpgrade(t, dataDir, true, nil)
	t.Cleanup(func() { _ = upgrade.Close() })
	_, err := upgrade.Apply(t.Context(), UpgradeApproval{
		ApproveConsequences: true, HostAuthority: true,
		PreviewDigest: upgrade.Plan().PreviewDigest,
	})
	if !errors.Is(err, ErrUpgradeNotStarted) || !strings.Contains(err.Error(), "no down migration") {
		t.Fatalf("apply with an incomplete approval: error = %v, want %v", err, ErrUpgradeNotStarted)
	}
	if roots := upgradeBackupRoots(t, dataDir); len(roots) != 0 {
		t.Errorf("refused upgrade took a Backup: %q", roots)
	}
	if leftovers := upgradeLeftovers(t, dataDir); len(leftovers) != 0 {
		t.Errorf("refused upgrade left %q", leftovers)
	}
	requireUpgradeLocksHeld(t, dataDir)

	result, err := upgrade.Apply(t.Context(), UpgradeApproval{
		ApproveConsequences: true, AcknowledgeNoDownMigration: true, HostAuthority: true,
		PreviewDigest: upgrade.Plan().PreviewDigest,
	})
	if err != nil {
		t.Fatalf("apply after the refusal: %v", err)
	}
	requireVerifiedRollbackBackup(t, dataDir, result)
	requireInstallationOpens(t, dataDir)
}

// TestApplyRefusesInsufficientDiskSpaceBeforeTheBackup guards that the
// disk space check refuses before Apply takes ownership. The coordinator
// stays prepared, and it applies when the space is available.
func TestApplyRefusesInsufficientDiskSpaceBeforeTheBackup(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeInstallation(t)
	upgrade := currentSchemaUpgrade(t, dataDir, false, nil)
	t.Cleanup(func() { _ = upgrade.Close() })
	upgrade.requireFree = func(string, uint64) error { return diskspace.ErrInsufficientSpace }
	_, err := upgrade.Apply(t.Context(), UpgradeApproval{})
	if !errors.Is(err, ErrUpgradeNotStarted) || !errors.Is(err, diskspace.ErrInsufficientSpace) {
		t.Fatalf("apply without disk space: error = %v, want %v", err, ErrUpgradeNotStarted)
	}
	if roots := upgradeBackupRoots(t, dataDir); len(roots) != 0 {
		t.Errorf("refused upgrade took a Backup: %q", roots)
	}
	requireUpgradeLocksHeld(t, dataDir)
	upgrade.requireFree = func(string, uint64) error { return nil }
	if _, err = upgrade.Apply(t.Context(), UpgradeApproval{}); err != nil {
		t.Fatalf("apply with disk space: %v", err)
	}
	requireInstallationOpens(t, dataDir)
}

// TestApplyKeepsTheOriginalWhenTheStagedMigrationFails guards a failure
// after the Backup and before the cutover: the staged migration refuses a
// plan that changed after the preview. The original database file stays
// in place, the rollback Backup is kept and named, and no staging state
// stays.
func TestApplyKeepsTheOriginalWhenTheStagedMigrationFails(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeInstallation(t)
	databasePath := filepath.Join(dataDir, "beamers.db")
	addStagedEvent(t, databasePath)
	original, err := os.Stat(databasePath)
	if err != nil {
		t.Fatalf("inspect original database: %v", err)
	}
	upgrade := currentSchemaUpgrade(t, dataDir, false, nil)
	upgrade.plan.Migration.Safety = store.MigrationUnclassified
	result, err := upgrade.Apply(t.Context(), UpgradeApproval{})
	if err == nil || !strings.Contains(err.Error(), "no longer matches its preview") {
		t.Fatalf("apply with a changed plan: error = %v", err)
	}
	if installed, statErr := os.Stat(databasePath); statErr != nil || !os.SameFile(installed, original) {
		t.Errorf("database file after the failed upgrade is not the original file: %v", statErr)
	}
	requireVerifiedRollbackBackup(t, dataDir, result)
	if leftovers := upgradeLeftovers(t, dataDir); len(leftovers) != 0 {
		t.Errorf("failed upgrade left %q", leftovers)
	}
	requireInstallationOpens(t, dataDir)
	if got := countEvents(t, databasePath); got != 1 {
		t.Errorf("Events after the failed upgrade = %d, want 1", got)
	}
}

// TestApplyRemovesAFailedBackup guards that a Backup that fails stops the
// upgrade before the snapshot, removes its partial output, and leaves the
// installation as it was. The Backup fails because the database names an
// Attachment that the Attachment Store does not hold.
func TestApplyRemovesAFailedBackup(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeInstallation(t)
	databasePath := filepath.Join(dataDir, "beamers.db")
	addMissingAttachment(t, databasePath)
	upgrade := currentSchemaUpgrade(t, dataDir, false, nil)
	result, err := upgrade.Apply(t.Context(), UpgradeApproval{})
	if err == nil || !strings.Contains(err.Error(), "open referenced Attachment") {
		t.Fatalf("apply with a missing Attachment: error = %v, want a Backup failure", err)
	}
	if result.BackupPath != "" {
		t.Errorf("failed Backup is named as the rollback Backup: %s", result.BackupPath)
	}
	if roots := upgradeBackupRoots(t, dataDir); len(roots) != 0 {
		t.Errorf("failed Backup left %q", roots)
	}
	if leftovers := upgradeLeftovers(t, dataDir); len(leftovers) != 0 {
		t.Errorf("failed upgrade left %q", leftovers)
	}
	requireInstallationOpens(t, dataDir)
}

func addMissingAttachment(t *testing.T, path string) {
	t.Helper()
	hash := strings.Repeat("a", 64)
	addAttachmentVersion(t, path, backup.Attachment{
		StorageKey: "sha256/" + hash, SHA256: hash, SizeBytes: 4,
	}, false)
}

// addStoredAttachment writes one Attachment to the Attachment Store of the
// installation, and records it and its version in the database. The
// Attachment belongs to the first Event, which must exist.
func addStoredAttachment(t *testing.T, dataDir string, content []byte) backup.Attachment {
	t.Helper()
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	attachment := backup.Attachment{
		StorageKey: "sha256/" + hash, SHA256: hash, SizeBytes: int64(len(content)),
	}
	stored := filepath.Join(dataDir, "attachments", attachment.StorageKey)
	if err := os.MkdirAll(filepath.Dir(stored), 0o700); err != nil {
		t.Fatalf("create Attachment directory: %v", err)
	}
	if err := os.WriteFile(stored, content, 0o600); err != nil {
		t.Fatalf("write Attachment: %v", err)
	}
	addAttachmentVersion(t, filepath.Join(dataDir, "beamers.db"), attachment, true)
	return attachment
}

// addAttachmentVersion records one Attachment Version. With withParent it
// also records its Attachment for the first Event. Without it, the version
// names an Attachment that does not exist. The connection does not enforce
// foreign keys.
func addAttachmentVersion(t *testing.T, path string, attachment backup.Attachment, withParent bool) {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	// One connection keeps last_insert_rowid() of the parent.
	database.SetMaxOpenConns(1)
	parent := "999"
	if withParent {
		if _, err = database.ExecContext(
			t.Context(),
			"INSERT INTO attachments (event_id, owner_type, owner_id, name, created_at) "+
				"SELECT id, 'Presentation', 1, 'Slides', CURRENT_TIMESTAMP "+
				"FROM events ORDER BY id LIMIT 1",
		); err != nil {
			_ = database.Close()
			t.Fatalf("add Attachment: %v", err)
		}
		parent = "last_insert_rowid()"
	}
	if _, err = database.ExecContext(
		t.Context(),
		"INSERT INTO attachment_versions (version, original_filename, size_bytes, "+
			"sha256, storage_key, uploader_type, uploader_id, created_at, attachment_id) "+
			"VALUES (1, 'slides.pdf', ?, ?, ?, 'Account', 1, CURRENT_TIMESTAMP, "+parent+")",
		attachment.SizeBytes, attachment.SHA256, attachment.StorageKey,
	); err != nil {
		_ = database.Close()
		t.Fatalf("add Attachment version: %v", err)
	}
	if err = database.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}
}

// countLinkedAttachmentVersions counts the versions with storageKey whose
// Attachment exists and belongs to an Event of the database.
func countLinkedAttachmentVersions(t *testing.T, path, storageKey string) int {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	var count int
	err = database.QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM attachment_versions AS version "+
			"JOIN attachments AS attachment ON attachment.id = version.attachment_id "+
			"JOIN events AS event ON event.id = attachment.event_id "+
			"WHERE version.storage_key = ? AND attachment.name = 'Slides'",
		storageKey,
	).Scan(&count)
	if closeErr := database.Close(); closeErr != nil {
		t.Fatalf("close database: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("count linked Attachment versions: %v", err)
	}
	return count
}

// TestApplyRollsBackWhenTheInstalledDatabaseFailsValidation guards a
// failure after the cutover. The source gets a second installation
// identity after it opens, so the installed database fails the startup
// validation. The upgrade must put the original database file back, keep
// the failed database for inspection and name it in the result, remove the
// journal, and keep the rollback Backup.
func TestApplyRollsBackWhenTheInstalledDatabaseFailsValidation(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeInstallation(t)
	databasePath := filepath.Join(dataDir, "beamers.db")
	upgrade := currentSchemaUpgrade(t, dataDir, false, nil)
	original, err := os.Stat(databasePath)
	if err != nil {
		_ = upgrade.Close()
		t.Fatalf("inspect original database: %v", err)
	}
	database, err := sql.Open("sqlite", databasePath)
	if err != nil {
		_ = upgrade.Close()
		t.Fatalf("open database: %v", err)
	}
	_, err = database.ExecContext(
		t.Context(),
		"INSERT INTO installations (created_at) VALUES (CURRENT_TIMESTAMP)",
	)
	if closeErr := database.Close(); closeErr != nil || err != nil {
		_ = upgrade.Close()
		t.Fatalf("add second installation identity: %v, %v", err, closeErr)
	}

	result, err := upgrade.Apply(t.Context(), UpgradeApproval{})
	if err == nil || !strings.Contains(err.Error(), "installation identity records") {
		t.Fatalf("apply with an invalid installed database: error = %v", err)
	}
	requireVerifiedRollbackBackup(t, dataDir, result)
	if installed, statErr := os.Stat(databasePath); statErr != nil || !os.SameFile(installed, original) {
		t.Errorf("database file after the rollback is not the original file: %v", statErr)
	}
	requireAbsent(t, upgradeJournalPath(dataDir), "upgrade journal")
	quarantines, err := filepath.Glob(filepath.Join(
		filepath.Dir(dataDir),
		"."+filepath.Base(dataDir)+".beamers-upgrade-quarantine-*",
	))
	if err != nil || len(quarantines) != 1 {
		t.Fatalf("quarantines after the rollback = %q, %v; want one", quarantines, err)
	}
	failedDatabase := filepath.Join(quarantines[0], "failed.db")
	if _, err = os.Stat(failedDatabase); err != nil {
		t.Errorf("failed database after the rollback: %v", err)
	}
	if result.FailedDatabase != failedDatabase {
		t.Errorf("result names failed database %q, want %q", result.FailedDatabase, failedDatabase)
	}
}
