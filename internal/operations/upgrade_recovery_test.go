package operations

import (
	"bytes"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The cutover of an upgrade moves the original database to a quarantine,
// installs the staged database, and validates it. A crash or a failure
// after the Backup leaves the upgrade journal next to the data directory.
// The next open rolls the cutover back, or completes the cleanup of a
// committed upgrade, before it serves (ADR 0051).

// interruptedUpgrade is the state of one cutover that stopped in a phase.
type interruptedUpgrade struct {
	dataDir string
	journal upgradeJournal
}

// stopUpgradeCutover makes the files of a cutover that stopped after
// phase was recorded. The staged database is a copy of the original with
// one more Event, so a count of Events tells the two generations apart.
func stopUpgradeCutover(t *testing.T, phase upgradePhase) interruptedUpgrade {
	t.Helper()
	dataDir := initializeUpgradeInstallation(t)
	parent := filepath.Dir(dataDir)
	databasePath := filepath.Join(dataDir, "beamers.db")
	stagingRoot := filepath.Join(parent, ".installation.beamers-upgrade-staged")
	quarantineRoot := filepath.Join(parent, ".installation.beamers-upgrade-quarantine-staged")
	for _, root := range []string{stagingRoot, quarantineRoot} {
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatalf("create cutover directory: %v", err)
		}
	}
	original, err := os.ReadFile(databasePath)
	if err != nil {
		t.Fatalf("read original database: %v", err)
	}
	journal := upgradeJournal{
		Version:          upgradeJournalVersion,
		Phase:            phase,
		DataDir:          dataDir,
		AttachmentsDir:   filepath.Join(dataDir, "attachments"),
		BackupPath:       filepath.Join(parent, "rollback", "backup.zip"),
		StagingRoot:      stagingRoot,
		StagedDatabase:   filepath.Join(stagingRoot, "beamers.db"),
		QuarantineRoot:   quarantineRoot,
		OriginalDatabase: filepath.Join(quarantineRoot, "original.db"),
		FailedDatabase:   filepath.Join(quarantineRoot, "failed.db"),
	}
	if err = os.WriteFile(journal.StagedDatabase, original, 0o600); err != nil {
		t.Fatalf("stage database: %v", err)
	}
	addStagedEvent(t, journal.StagedDatabase)
	if phase != upgradePrepared {
		if err = os.Rename(databasePath, journal.OriginalDatabase); err != nil {
			t.Fatalf("quarantine original database: %v", err)
		}
	}
	if phase == upgradeInstalled || phase == upgradeCommitted {
		if err = os.Rename(journal.StagedDatabase, databasePath); err != nil {
			t.Fatalf("install staged database: %v", err)
		}
	}
	if err = writeUpgradeJournal(upgradeJournalPath(dataDir), journal, true); err != nil {
		t.Fatalf("write upgrade journal: %v", err)
	}
	return interruptedUpgrade{dataDir: dataDir, journal: journal}
}

func addStagedEvent(t *testing.T, path string) {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open staged database: %v", err)
	}
	if _, err = database.ExecContext(
		t.Context(),
		"INSERT INTO events (name, planned_start_date, planned_end_date, "+
			"timezone, event_locale, event_day_boundary, created_at) "+
			"VALUES ('Staged generation', '2026-08-21', '2026-08-23', "+
			"'Europe/Berlin', 'de-DE', '06:00', CURRENT_TIMESTAMP)",
	); err != nil {
		_ = database.Close()
		t.Fatalf("add staged Event: %v", err)
	}
	if err = database.Close(); err != nil {
		t.Fatalf("close staged database: %v", err)
	}
}

// countEvents returns the Events of the database at path. The original
// generation has none, and the staged generation has one.
func countEvents(t *testing.T, path string) int {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	var count int
	err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM events").Scan(&count)
	if closeErr := database.Close(); closeErr != nil {
		t.Fatalf("close database: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("count Events: %v", err)
	}
	return count
}

func requireAbsent(t *testing.T, path, description string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s remains at %s: %v", description, path, err)
	}
}

// TestOpenInstallationRecoversAnInterruptedUpgrade guards that the open of
// an installation rolls back a cutover that did not commit, keeps the
// failed database for inspection, removes an empty quarantine root, and
// finishes the cleanup of a committed cutover.
func TestOpenInstallationRecoversAnInterruptedUpgrade(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		phase      upgradePhase
		wantEvents int
	}{
		{phase: upgradePrepared, wantEvents: 0},
		{phase: upgradeOriginalQuarantined, wantEvents: 0},
		{phase: upgradeInstalled, wantEvents: 0},
		{phase: upgradeCommitted, wantEvents: 1},
	} {
		t.Run(string(test.phase), func(t *testing.T) {
			t.Parallel()
			stopped := stopUpgradeCutover(t, test.phase)
			requireInstallationOpens(t, stopped.dataDir)
			if got := countEvents(t, filepath.Join(stopped.dataDir, "beamers.db")); got != test.wantEvents {
				t.Errorf("Events of the served database = %d, want %d", got, test.wantEvents)
			}
			requireAbsent(t, upgradeJournalPath(stopped.dataDir), "upgrade journal")
			requireAbsent(t, stopped.journal.StagingRoot, "staging root")
			requireAbsent(t, stopped.journal.OriginalDatabase, "quarantined original database")
			switch test.phase {
			case upgradePrepared, upgradeOriginalQuarantined:
				// No database was installed, so no failed database is kept,
				// and the empty quarantine root is removed.
				requireAbsent(t, stopped.journal.QuarantineRoot, "quarantine root")
			case upgradeInstalled:
				if got := countEvents(t, stopped.journal.FailedDatabase); got != 1 {
					t.Errorf("Events of the kept failed database = %d, want 1", got)
				}
			case upgradeCommitted:
				requireAbsent(t, stopped.journal.QuarantineRoot, "quarantine root")
			}
		})
	}
}

// TestOpenInstallationLogsAKeptFailedDatabase guards that the recovery at
// startup logs the path of a failed database that the rollback kept. A
// rollback that kept no failed database logs nothing.
func TestOpenInstallationLogsAKeptFailedDatabase(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		phase   upgradePhase
		wantLog bool
	}{
		{phase: upgradePrepared, wantLog: false},
		{phase: upgradeInstalled, wantLog: true},
	} {
		t.Run(string(test.phase), func(t *testing.T) {
			t.Parallel()
			stopped := stopUpgradeCutover(t, test.phase)
			var logs bytes.Buffer
			installation, err := OpenInstallationWithConfig(t.Context(), OpenConfig{
				DataDir: stopped.dataDir,
				Logger:  slog.New(slog.NewTextHandler(&logs, nil)),
			})
			if err != nil {
				t.Fatalf("open installation: %v", err)
			}
			startupErr := installation.StartupError()
			if closeErr := installation.Close(); closeErr != nil {
				t.Fatalf("close installation: %v", closeErr)
			}
			if startupErr != nil {
				t.Fatalf("startup error after the recovery: %v", startupErr)
			}
			logged := strings.Contains(logs.String(), "kept the failed database") &&
				strings.Contains(logs.String(), stopped.journal.FailedDatabase)
			if logged != test.wantLog {
				t.Errorf("recovery log = %q, want the failed database logged: %t", logs.String(), test.wantLog)
			}
		})
	}
}

// TestUpgradeRollbackRemovesOnlyAnOwnedQuarantineDirectory guards that a
// rollback removes the quarantine root only when the root is a directory
// with the layout that Apply makes. A journal that names a file, a
// symbolic link, or a directory with another name keeps that path, and the
// recovery reports an error.
func TestUpgradeRollbackRemovesOnlyAnOwnedQuarantineDirectory(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// replace makes the named quarantine root and returns the paths
		// that must stay.
		replace func(t *testing.T, journal *upgradeJournal) []string
		want    string
	}{
		{
			name: "file",
			replace: func(t *testing.T, journal *upgradeJournal) []string {
				t.Helper()
				replaceQuarantineRoot(t, journal.QuarantineRoot)
				if err := os.WriteFile(journal.QuarantineRoot, nil, 0o600); err != nil {
					t.Fatalf("write file: %v", err)
				}
				return []string{journal.QuarantineRoot}
			},
			want: "not a directory",
		},
		{
			name: "symbolic link",
			replace: func(t *testing.T, journal *upgradeJournal) []string {
				t.Helper()
				replaceQuarantineRoot(t, journal.QuarantineRoot)
				target := filepath.Join(filepath.Dir(journal.QuarantineRoot), "link-target")
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatalf("create link target: %v", err)
				}
				if err := os.Symlink(target, journal.QuarantineRoot); err != nil {
					t.Fatalf("create symbolic link: %v", err)
				}
				return []string{journal.QuarantineRoot, target}
			},
			want: "not a directory",
		},
		{
			name: "directory with another name",
			replace: func(t *testing.T, journal *upgradeJournal) []string {
				t.Helper()
				root := filepath.Join(filepath.Dir(journal.QuarantineRoot), "other-directory")
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatalf("create directory: %v", err)
				}
				journal.QuarantineRoot = root
				journal.OriginalDatabase = filepath.Join(root, "original.db")
				journal.FailedDatabase = filepath.Join(root, "failed.db")
				return []string{root}
			},
			want: "layout",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			stopped := stopUpgradeCutover(t, upgradePrepared)
			journal := stopped.journal
			kept := test.replace(t, &journal)
			if err := writeUpgradeJournal(upgradeJournalPath(stopped.dataDir), journal, false); err != nil {
				t.Fatalf("rewrite upgrade journal: %v", err)
			}
			err := RecoverUpgrade(stopped.dataDir, nil)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("recovery error = %v, want %q", err, test.want)
			}
			for _, path := range kept {
				if _, statErr := os.Lstat(path); statErr != nil {
					t.Errorf("path that the journal names: %v", statErr)
				}
			}
		})
	}
}

// replaceQuarantineRoot removes the empty quarantine root at path, so that
// a test can put another kind of file there.
func replaceQuarantineRoot(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove quarantine root: %v", err)
	}
}

// TestFailedRecoveryReportsTheKeptFailedDatabase guards that a rollback
// which moved the installed database to the failed database path, and then
// cannot put the original database back, still reports the failed
// database. The original database is in a directory without write
// permission, so its rename fails.
func TestFailedRecoveryReportsTheKeptFailedDatabase(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("the superuser ignores directory permissions")
	}
	stopped := stopUpgradeCutover(t, upgradeInstalled)
	blocked := filepath.Join(filepath.Dir(stopped.dataDir), ".installation.blocked")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatalf("create blocked directory: %v", err)
	}
	journal := stopped.journal
	original := filepath.Join(blocked, "original.db")
	if err := os.Rename(journal.OriginalDatabase, original); err != nil {
		t.Fatalf("move original database: %v", err)
	}
	journal.OriginalDatabase = original
	if err := writeUpgradeJournal(upgradeJournalPath(stopped.dataDir), journal, false); err != nil {
		t.Fatalf("rewrite upgrade journal: %v", err)
	}
	if err := os.Chmod(blocked, 0o500); err != nil {
		t.Fatalf("protect blocked directory: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o700) })

	var logs bytes.Buffer
	err := RecoverUpgrade(stopped.dataDir, slog.New(slog.NewTextHandler(&logs, nil)))
	if err == nil {
		t.Fatal("recovery that cannot put the original database back succeeded")
	}
	if _, statErr := os.Stat(journal.FailedDatabase); statErr != nil {
		t.Fatalf("failed database: %v", statErr)
	}
	if !strings.Contains(logs.String(), "kept the failed database") ||
		!strings.Contains(logs.String(), journal.FailedDatabase) {
		t.Errorf("recovery log = %q, want the path of the failed database", logs.String())
	}
}

// TestPrepareUpgradeRecoversAnInterruptedUpgradeFirst guards that a new
// upgrade rolls back an interrupted cutover before it plans, so that it
// does not plan from the staged database.
func TestPrepareUpgradeRecoversAnInterruptedUpgradeFirst(t *testing.T) {
	t.Parallel()
	stopped := stopUpgradeCutover(t, upgradeInstalled)
	upgrade, err := PrepareUpgrade(t.Context(), OpenConfig{DataDir: stopped.dataDir})
	if !errors.Is(err, ErrNoUpgrade) {
		_ = upgrade.Close()
		t.Fatalf("prepare upgrade after an interrupted cutover: error = %v, want %v", err, ErrNoUpgrade)
	}
	if got := countEvents(t, filepath.Join(stopped.dataDir, "beamers.db")); got != 0 {
		t.Errorf("Events of the planned database = %d, want 0", got)
	}
	requireAbsent(t, upgradeJournalPath(stopped.dataDir), "upgrade journal")
}

// TestUpgradeRecoveryRefusesAnUnusableJournal guards that a journal that
// cannot be decoded, or that names another installation, stops the normal
// open and the upgrade, and that the journal stays for the operator.
func TestUpgradeRecoveryRefusesAnUnusableJournal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		write func(t *testing.T, stopped interruptedUpgrade)
		want  string
	}{
		{
			name: "undecodable journal",
			write: func(t *testing.T, stopped interruptedUpgrade) {
				t.Helper()
				if err := os.WriteFile(upgradeJournalPath(stopped.dataDir), []byte("{"), 0o600); err != nil {
					t.Fatalf("write undecodable journal: %v", err)
				}
			},
			want: "decode upgrade journal",
		},
		{
			name: "journal of another installation",
			write: func(t *testing.T, stopped interruptedUpgrade) {
				t.Helper()
				journal := stopped.journal
				journal.DataDir = filepath.Join(filepath.Dir(stopped.dataDir), "other")
				if err := writeUpgradeJournal(upgradeJournalPath(stopped.dataDir), journal, false); err != nil {
					t.Fatalf("write journal of another installation: %v", err)
				}
			},
			want: "does not match its installation",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			stopped := stopUpgradeCutover(t, upgradeInstalled)
			test.write(t, stopped)

			upgrade, err := PrepareUpgrade(t.Context(), OpenConfig{DataDir: stopped.dataDir})
			if err == nil || !strings.Contains(err.Error(), "recover interrupted upgrade") ||
				!strings.Contains(err.Error(), test.want) {
				_ = upgrade.Close()
				t.Fatalf("prepare upgrade: error = %v, want %q", err, test.want)
			}
			installation, err := OpenInstallation(t.Context(), stopped.dataDir)
			if err != nil {
				t.Fatalf("open installation: %v", err)
			}
			startupErr := installation.StartupError()
			if closeErr := installation.Close(); closeErr != nil {
				t.Fatalf("close installation: %v", closeErr)
			}
			if startupErr == nil || !strings.Contains(startupErr.Error(), test.want) {
				t.Fatalf("startup error = %v, want %q", startupErr, test.want)
			}
			if _, err = os.Stat(upgradeJournalPath(stopped.dataDir)); err != nil {
				t.Fatalf("upgrade journal after the refusal: %v", err)
			}
			if _, err = os.Stat(stopped.journal.OriginalDatabase); err != nil {
				t.Fatalf("quarantined original database after the refusal: %v", err)
			}
		})
	}
}
