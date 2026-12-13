package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent/auditentry"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestCommandConflictAuditHoldsLongestCommandID proves that the Audit Entry
// of a refused Command ID reuse holds a Command ID of 200 four-byte
// characters, the longest that command.ValidateID accepts.
func TestCommandConflictAuditHoldsLongestCommandID(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	now := time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC)
	administrator := bootstrapEventTestAdministrator(t, installation, now)
	ctx := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: administrator.ID, Administrator: true,
	})
	commandID := strings.Repeat("\U00020000", 200)
	params := CreateEventParams{
		ActorAccountID: administrator.ID, CommandID: commandID,
		PayloadHash: strings.Repeat("a", 64), Name: "Revision 2026",
		PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-23",
		Timezone: "Europe/Berlin", EventLocale: "de-DE", EventDayBoundary: "00:00", Now: now,
	}
	if _, err := createEventCommand(t, installation, ctx, params); err != nil {
		t.Fatalf("create Event with the longest Command ID: %v", err)
	}
	params.PayloadHash = strings.Repeat("b", 64)
	if _, err := createEventCommand(t, installation, ctx, params); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("reuse the longest Command ID: error = %v, want %v", err, ErrCommandConflict)
	}
	count, err := installation.client.AuditEntry.Query().
		Where(
			auditentry.TargetTypeEQ("Command"),
			auditentry.TargetIDEQ(commandID),
			auditentry.ReasonEQ("command_id_conflict"),
		).
		Count(ctx)
	if err != nil {
		t.Fatalf("count conflict Audit Entries: %v", err)
	}
	if count != 1 {
		t.Errorf("conflict Audit Entries for the longest Command ID = %d, want 1", count)
	}
}

// TestUpgradeAuditHoldsLongestReason proves that the storage upgrade Audit
// Entry holds a reason of MaxAuditReasonCharacters four-byte characters,
// the limit that the upgrade approval checks.
func TestUpgradeAuditHoldsLongestReason(t *testing.T) {
	t.Parallel()
	installation := openEventTestInstallation(t)
	ctx := hostMaintenanceContext(t.Context())
	reason := strings.Repeat("\U00020000", MaxAuditReasonCharacters)
	if err := installation.RecordUpgradeAudit(ctx, UpgradeAudit{
		HostAuthority: true, FromVersion: 1, ToVersion: 2,
		BackupPath: "/backups/backup.zip", Reason: reason, ForcedLive: true,
		Now: time.Date(2026, time.July, 22, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("record upgrade Audit Entry with the longest reason: %v", err)
	}
	count, err := installation.client.AuditEntry.Query().
		Where(auditentry.ActionEQ("ForceLiveStorageUpgrade"), auditentry.ReasonEQ(reason)).
		Count(ctx)
	if err != nil || count != 1 {
		t.Fatalf("upgrade Audit Entries with the longest reason = %d, %v; want 1", count, err)
	}
}
