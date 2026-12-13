package operations

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/diskspace"
	"github.com/dotwaffle/beamers/internal/store"
)

func TestPreflightUpgradeDiskSpaceRefusesWhenInsufficient(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	config := OpenConfig{DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments")}

	err := preflightUpgradeDiskSpace(config, func(string, uint64) error {
		return fmt.Errorf("stub: %w", diskspace.ErrInsufficientSpace)
	})
	if !errors.Is(err, diskspace.ErrInsufficientSpace) {
		t.Fatalf("preflightUpgradeDiskSpace error = %v, want ErrInsufficientSpace", err)
	}
}

func TestPreflightUpgradeDiskSpaceAllowsSufficientCapacity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := Initialize(ctx, dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	config := OpenConfig{DataDir: dataDir, AttachmentsDir: filepath.Join(dataDir, "attachments")}

	var observedPath string
	var observedNeeded uint64
	err := preflightUpgradeDiskSpace(config, func(path string, needed uint64) error {
		observedPath, observedNeeded = path, needed
		return nil
	})
	if err != nil {
		t.Fatalf("preflightUpgradeDiskSpace: %v", err)
	}
	if observedPath != filepath.Dir(dataDir) {
		t.Fatalf("preflight checked %q, want %q", observedPath, filepath.Dir(dataDir))
	}
	if observedNeeded < upgradeDiskSpaceMarginBytes {
		t.Fatalf("preflight needed %d bytes, want at least the %d byte margin",
			observedNeeded, upgradeDiskSpaceMarginBytes)
	}
}

// TestUpgradeApprovalRefusals guards each approval refusal of an upgrade
// that requires approval. Each refused approval is complete apart from the
// field under test, so that each refusal is tested alone.
func TestUpgradeApprovalRefusals(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*UpgradePlan, *UpgradeApproval)
		want   string
	}{
		{name: "complete host approval", change: func(*UpgradePlan, *UpgradeApproval) {}},
		{
			name: "complete Administrator approval",
			change: func(_ *UpgradePlan, approval *UpgradeApproval) {
				approval.HostAuthority, approval.ActorAccountID = false, 7
			},
		},
		{
			name: "plan that requires no approval",
			change: func(plan *UpgradePlan, approval *UpgradeApproval) {
				plan.RequiresApproval, plan.LiveBlockers = false, nil
				*approval = UpgradeApproval{}
			},
		},
		{
			name: "consequences not approved",
			change: func(_ *UpgradePlan, approval *UpgradeApproval) {
				approval.ApproveConsequences = false
			},
			want: "requires approval of its consequences",
		},
		{
			name: "no down migration not acknowledged",
			change: func(_ *UpgradePlan, approval *UpgradeApproval) {
				approval.AcknowledgeNoDownMigration = false
			},
			want: "acknowledgment that no down migration exists",
		},
		{
			name: "changed preview",
			change: func(_ *UpgradePlan, approval *UpgradeApproval) {
				approval.PreviewDigest = "other-preview"
			},
			want: "does not match the exact preview",
		},
		{
			name: "live state without force-live",
			change: func(_ *UpgradePlan, approval *UpgradeApproval) {
				approval.ForceLive = false
			},
			want: "force-live upgrade requires a mandatory reason",
		},
		{
			name: "force-live without a reason",
			change: func(_ *UpgradePlan, approval *UpgradeApproval) {
				approval.Reason = ""
			},
			want: "force-live upgrade requires a mandatory reason",
		},
		{
			name: "force-live with a blank reason",
			change: func(_ *UpgradePlan, approval *UpgradeApproval) {
				approval.Reason = " \t "
			},
			want: "force-live upgrade requires a mandatory reason",
		},
		{
			name: "no Administrator and no host authority",
			change: func(_ *UpgradePlan, approval *UpgradeApproval) {
				approval.HostAuthority, approval.ActorAccountID = false, 0
			},
			want: "requires an Administrator or host authority",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			plan := UpgradePlan{
				LiveBlockers:     []string{"Live Session"},
				RequiresApproval: true,
				PreviewDigest:    "exact-preview",
			}
			approval := UpgradeApproval{
				ApproveConsequences: true, AcknowledgeNoDownMigration: true,
				ForceLive: true, Reason: "security fix", HostAuthority: true,
				PreviewDigest: plan.PreviewDigest,
			}
			test.change(&plan, &approval)
			err := validateUpgradeApproval(plan, approval)
			if test.want == "" {
				if err != nil {
					t.Fatalf("validate approval: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validate approval: error = %v, want %q", err, test.want)
			}
		})
	}
}

// initializeUpgradeInstallation initializes one installation and returns
// its absolute data directory.
func initializeUpgradeInstallation(t *testing.T) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "installation")
	if err := Initialize(t.Context(), dataDir); err != nil {
		t.Fatalf("initialize installation: %v", err)
	}
	return dataDir
}

// requireInstallationOpens proves that the installation is not left locked
// and that its storage is ready.
func requireInstallationOpens(t *testing.T, dataDir string) {
	t.Helper()
	installation, err := OpenInstallation(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("open installation: %v", err)
	}
	err = errors.Join(
		installation.StartupError(),
		installation.Ready(t.Context()),
	)
	if closeErr := installation.Close(); closeErr != nil {
		t.Fatalf("close installation: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("installation is not ready: %v", err)
	}
}

func TestPrepareUpgradeRequiresADataDirectory(t *testing.T) {
	t.Parallel()
	upgrade, err := PrepareUpgrade(t.Context(), OpenConfig{})
	if err == nil || !strings.Contains(err.Error(), "upgrade data directory is required") {
		_ = upgrade.Close()
		t.Fatalf("prepare upgrade without a data directory: error = %v", err)
	}
}

func TestPrepareUpgradeRefusesAnUninitializedDirectory(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	upgrade, err := PrepareUpgrade(t.Context(), OpenConfig{DataDir: dataDir})
	if !errors.Is(err, ErrUninitialized) {
		_ = upgrade.Close()
		t.Fatalf("prepare upgrade of an empty directory: error = %v, want %v", err, ErrUninitialized)
	}
}

// TestPrepareUpgradeRefusesTheCurrentSchema guards that the upgrade
// refuses an installation that needs no migration, and that the refusal
// releases exclusive access.
func TestPrepareUpgradeRefusesTheCurrentSchema(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeInstallation(t)
	upgrade, err := PrepareUpgrade(t.Context(), OpenConfig{DataDir: dataDir})
	if !errors.Is(err, ErrNoUpgrade) {
		_ = upgrade.Close()
		t.Fatalf("prepare upgrade of the current schema: error = %v, want %v", err, ErrNoUpgrade)
	}
	requireInstallationOpens(t, dataDir)
}

// TestPrepareUpgradeRefusesAnInstallationInUse guards that the upgrade
// takes exclusive access to the configured roots before it opens storage.
func TestPrepareUpgradeRefusesAnInstallationInUse(t *testing.T) {
	t.Parallel()
	dataDir := initializeUpgradeInstallation(t)
	release, err := store.HoldExclusiveAccess(dataDir)
	if err != nil {
		t.Fatalf("hold exclusive access: %v", err)
	}
	upgrade, err := PrepareUpgrade(t.Context(), OpenConfig{DataDir: dataDir})
	releaseErr := release()
	if !errors.Is(err, ErrInstallationInUse) {
		_ = upgrade.Close()
		t.Fatalf("prepare upgrade of an installation in use: error = %v, want %v", err, ErrInstallationInUse)
	}
	if releaseErr != nil {
		t.Fatalf("release exclusive access: %v", releaseErr)
	}
}
