package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/attachment"
	"github.com/dotwaffle/beamers/ent/attachmentversion"
	"github.com/dotwaffle/beamers/ent/competitionentry"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestCompetitionPreflightProjectsTheSoleFinalVersionAsPrimary pins the
// Preflight rule for an Entry with several Attachment Versions and no
// Primary: the one Final Version becomes the projected Primary, and the
// read-only Preflight leaves the stored readiness as it is.
func TestCompetitionPreflightProjectsTheSoleFinalVersionAsPrimary(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	if err := Initialize(hostMaintenanceContext(t.Context()), dataDir); err != nil {
		t.Fatalf("initialize Competition Preflight database: %v", err)
	}
	installation, err := Open(hostMaintenanceContext(t.Context()), dataDir)
	if err != nil {
		t.Fatalf("open Competition Preflight database: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := installation.Close(); closeErr != nil {
			t.Errorf("close Competition Preflight database: %v", closeErr)
		}
	})
	client := installation.client
	fixtureContext := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	competition := client.Session.Create().
		SetEventID(event.ID).
		SetFileDeliveryRequired(true).
		SaveX(fixtureContext)
	client.SessionPublishedVersion.Create().
		SetSessionID(competition.ID).
		SetPublishedRevision(1).
		SetTitle("Primary Competition").
		SetType(sessionpublishedversion.TypeCompetition).
		SetAudienceVisibility(sessionpublishedversion.AudienceVisibilityPublic).
		SetPlannedStart(time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)).
		SetPlannedEnd(time.Date(2026, 8, 21, 13, 0, 0, 0, time.UTC)).
		SetTimingPolicy(sessionpublishedversion.TimingPolicyFixedEnd).
		SetMinimumDurationSeconds(1800).
		SetStartBoundary(sessionpublishedversion.StartBoundaryHard).
		SetEndBoundary(sessionpublishedversion.EndBoundaryHard).
		SaveX(fixtureContext)
	entry := client.CompetitionEntry.Create().
		SetEventID(event.ID).
		SetCompetitionSessionID(competition.ID).
		SetName("Two Versions").
		SetDisposition(competitionentry.DispositionIncluded).
		SaveX(fixtureContext)
	logical := client.Attachment.Create().
		SetEventID(event.ID).
		SetOwnerType(attachment.OwnerTypeEntry).
		SetOwnerID(entry.ID).
		SetName("entry").
		SaveX(fixtureContext)
	version := func(number int, final bool) *ent.AttachmentVersion {
		return client.AttachmentVersion.Create().
			SetAttachmentID(logical.ID).
			SetVersion(number).
			SetOriginalFilename("entry.zip").
			SetMediaType("application/zip").
			SetSizeBytes(1).
			SetSha256("00").
			SetStorageKey(fmt.Sprintf("entry-%d", number)).
			SetUploaderType(attachmentversion.UploaderTypeCrew).
			SetUploaderID(1).
			SetFinal(final).
			SaveX(fixtureContext)
	}
	draft, final := version(1, false), version(2, true)

	producerContext := viewer.NewContext(fixtureContext, viewer.Identity{
		AccountID: 1, EventRoles: map[int]viewer.Role{event.ID: viewer.Producer},
	})
	preflight, err := installation.Competition().PreflightCompetitionStart(producerContext, event.ID, competition.ID)
	if err != nil {
		t.Fatalf("Competition Preflight: %v", err)
	}
	if len(preflight.Blockers) != 0 || len(preflight.Attachments) != 2 {
		t.Fatalf("Competition Preflight = %+v, want two Attachment Versions and no blocker", preflight)
	}
	for _, projected := range preflight.Attachments {
		switch projected.AttachmentVersionID {
		case final.ID:
			if !projected.Primary || !projected.Final || projected.ReadinessRevision != final.ReadinessRevision+1 {
				t.Errorf("projected Final Version = %+v, want Primary and Final at readiness revision %d",
					projected, final.ReadinessRevision+1)
			}
		case draft.ID:
			if projected.Primary || projected.Final || projected.ReadinessRevision != draft.ReadinessRevision {
				t.Errorf("projected other Version = %+v, want it unchanged", projected)
			}
		default:
			t.Errorf("Competition Preflight projects unknown Attachment Version %+v", projected)
		}
	}
	for _, stored := range []*ent.AttachmentVersion{draft, final} {
		current := client.AttachmentVersion.GetX(fixtureContext, stored.ID)
		if current.Primary != stored.Primary || current.Final != stored.Final ||
			current.ReadinessRevision != stored.ReadinessRevision {
			t.Errorf("stored Attachment Version %d = Primary %t Final %t revision %d after Preflight, want unchanged",
				stored.ID, current.Primary, current.Final, current.ReadinessRevision)
		}
	}
}
