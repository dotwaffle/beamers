package main

import (
	"bytes"
	"errors"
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
