package server

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/frontend"
)

func TestTheInstallationPageShowsTheAuthorityOfAPreparedRestore(t *testing.T) {
	plan := backup.RestorePlan{
		AuthoritySource:  backup.AuthorityFromArchive,
		AuthorityWarning: "the local certificate authority has expired",
		Manifest:         backup.Manifest{Mode: backup.FullFidelity},
	}
	prepared, err := preparedRestoreView(plan, true, nil)
	if err != nil {
		t.Fatalf("view of a prepared Restore: %v", err)
	}
	page := renderInstallationPage(t, prepared)
	for _, want := range []string{
		"Local certificate authority: installs the authority of the Backup",
		"the local certificate authority has expired",
		"Contains authentication secrets and the signing key of the local certificate authority.",
		"I will protect this unencrypted Backup and the signing key of the local certificate authority in it outside Beamers",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("installation page lacks %q", want)
		}
	}
	if strings.Contains(page, "Replication") {
		t.Error("the Restore preview shows replication")
	}
}

func TestTheInstallationPageShowsAPlanOfAnEarlierVersionWithTheCancelForm(t *testing.T) {
	prepared, err := preparedRestoreView(
		backup.RestorePlan{}, true, backup.ErrRestorePreparedByEarlierVersion,
	)
	if err != nil {
		t.Fatalf("view of an earlier plan: %v", err)
	}
	page := renderInstallationPage(t, prepared)
	if !strings.Contains(page, "An earlier version of Beamers prepared this Restore") ||
		!strings.Contains(page, `value="cancel-restore"`) ||
		strings.Contains(page, "Validation:") {
		t.Fatalf("installation page for an earlier plan = %s", page)
	}

	// Each other inspection error stays an error of the page.
	damaged := errors.New("prepared Restore is damaged")
	if _, err = preparedRestoreView(backup.RestorePlan{}, true, damaged); !errors.Is(err, damaged) {
		t.Fatalf("view of a damaged plan error = %v", err)
	}
}

func renderInstallationPage(t *testing.T, prepared frontend.PreparedRestore) string {
	t.Helper()
	var page bytes.Buffer
	if err := frontend.Installation(frontend.InstallationPage{Prepared: prepared}).Render(t.Context(), &page); err != nil {
		t.Fatalf("render installation page: %v", err)
	}
	return page.String()
}
