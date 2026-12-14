package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/operations"
)

// TestUpgradeCommandRefusesInvalidArguments guards the argument checks of
// the upgrade command, which run before it touches an installation.
func TestUpgradeCommandRefusesInvalidArguments(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{args: []string{}, want: "upgrade requires preview or apply"},
		{args: []string{"migrate"}, want: "upgrade requires preview or apply"},
		{args: []string{"preview", "extra"}, want: "upgrade preview accepts no positional arguments"},
		{args: []string{"apply", "extra"}, want: "upgrade apply accepts no positional arguments"},
		{args: []string{"apply", "--force"}, want: "flag provided but not defined"},
	} {
		t.Run("upgrade "+strings.Join(test.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runUpgrade(t.Context(), test.args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("upgrade %q: error = %v, want %q", test.args, err, test.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("upgrade %q wrote %q", test.args, stdout.String())
			}
		})
	}
}

// TestUpgradeCommandRefusesTheCurrentSchema guards that preview and apply
// refuse an installation that needs no migration, write no result, and
// leave the installation usable. Pre-v1 the committed history holds only
// the baseline (ADR 0034), so this is the answer for each initialized
// installation.
func TestUpgradeCommandRefusesTheCurrentSchema(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	for _, args := range [][]string{
		{"preview", "--data-dir", dataDir},
		{
			"apply", "--data-dir", dataDir, "--approve-consequences",
			"--acknowledge-no-down-migration",
		},
	} {
		var stdout, stderr bytes.Buffer
		err := runUpgrade(t.Context(), args, &stdout, &stderr)
		if !errors.Is(err, operations.ErrNoUpgrade) {
			t.Fatalf("upgrade %q: error = %v, want %v", args, err, operations.ErrNoUpgrade)
		}
		if stdout.Len() != 0 {
			t.Fatalf("upgrade %q wrote %q", args, stdout.String())
		}
	}
	installation, err := operations.OpenInstallation(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("open installation after the refusals: %v", err)
	}
	err = errors.Join(installation.StartupError(), installation.Ready(t.Context()))
	if closeErr := installation.Close(); closeErr != nil {
		t.Fatalf("close installation: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("installation after the refusals: %v", err)
	}
}

// TestUpgradeCommandReportsAKeptFailedDatabase guards that preview and apply
// warn on stderr with the path of a failed database that the recovery of an
// interrupted upgrade kept. Without the warning, nothing reports the path:
// the recovery removes the journal.
func TestUpgradeCommandReportsAKeptFailedDatabase(t *testing.T) {
	for _, command := range []string{"preview", "apply"} {
		t.Run(command, func(t *testing.T) {
			dataDir, failedDatabase := interruptInstalledUpgrade(t)
			var stdout, stderr bytes.Buffer
			err := runUpgrade(t.Context(), []string{command, "--data-dir", dataDir}, &stdout, &stderr)
			if !errors.Is(err, operations.ErrNoUpgrade) {
				t.Fatalf("upgrade %s: error = %v, want %v", command, err, operations.ErrNoUpgrade)
			}
			if _, statErr := os.Stat(failedDatabase); statErr != nil {
				t.Fatalf("kept failed database: %v", statErr)
			}
			warning := stderr.String()
			if !strings.Contains(warning, "level=WARN") ||
				!strings.Contains(warning, "kept the failed database") ||
				!strings.Contains(warning, failedDatabase) {
				t.Errorf("upgrade %s stderr = %q, want a warning with %s", command, warning, failedDatabase)
			}
		})
	}
}

// interruptInstalledUpgrade makes an installation whose upgrade cutover
// stopped after it installed the staged database. It returns the data
// directory and the path where the recovery keeps the failed database.
func interruptInstalledUpgrade(t *testing.T) (dataDir, failedDatabase string) {
	t.Helper()
	dataDir = filepath.Join(t.TempDir(), "installation")
	if err := operations.Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	parent := filepath.Dir(dataDir)
	stagingRoot := filepath.Join(parent, ".installation.beamers-upgrade-staged")
	quarantineRoot := filepath.Join(parent, ".installation.beamers-upgrade-quarantine-staged")
	for _, root := range []string{stagingRoot, quarantineRoot} {
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatalf("create cutover directory: %v", err)
		}
	}
	databasePath := filepath.Join(dataDir, "beamers.db")
	content, err := os.ReadFile(databasePath)
	if err != nil {
		t.Fatalf("read database: %v", err)
	}
	originalDatabase := filepath.Join(quarantineRoot, "original.db")
	if err = os.Rename(databasePath, originalDatabase); err != nil {
		t.Fatalf("quarantine original database: %v", err)
	}
	if err = os.WriteFile(databasePath, content, 0o600); err != nil {
		t.Fatalf("install staged database: %v", err)
	}
	failedDatabase = filepath.Join(quarantineRoot, "failed.db")
	journal, err := json.Marshal(map[string]any{
		"version": 1, "phase": "installed",
		"data_dir": dataDir, "attachments_dir": filepath.Join(dataDir, "attachments"),
		"plan":            operations.UpgradePlan{},
		"backup_path":     filepath.Join(parent, "rollback", "backup.zip"),
		"staging_root":    stagingRoot,
		"staged_database": filepath.Join(stagingRoot, "beamers.db"),
		"quarantine_root": quarantineRoot, "original_database": originalDatabase,
		"failed_database": failedDatabase,
	})
	if err != nil {
		t.Fatalf("encode upgrade journal: %v", err)
	}
	if err = os.WriteFile(dataDir+".beamers-upgrade.json", journal, 0o600); err != nil {
		t.Fatalf("write upgrade journal: %v", err)
	}
	return dataDir, failedDatabase
}
