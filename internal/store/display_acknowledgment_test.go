package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/systemactor"
)

// TestFrameAcknowledgmentAcceptsAReplacementAtOnePosition pins D6 and the
// fresh flag of the frame path. A fresh acknowledgment records the whole
// state and AppliedAt, also when nothing changed. A retry records only the
// health. A lower position on the same stream is a regression. The legacy
// path keeps its conflict rule.
func TestFrameAcknowledgmentAcceptsAReplacementAtOnePosition(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installationStore := &SQLite{client: client, reader: client}
	maintenance := hostMaintenanceContext(t.Context())
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)
	credentialHash := strings.Repeat("d", 64)
	start := time.Date(2026, 8, 21, 9, 0, 0, 0, time.UTC)
	display := client.Display.Create().SetName("Hall").SetEnrolledAt(start).SaveX(maintenance)
	client.DisplayCredential.Create().SetDisplayID(display.ID).SetTokenHash(credentialHash).SaveX(maintenance)

	applied := DisplayAcknowledgment{
		DisplayID: display.ID, ProtocolVersion: "v1", AssetVersion: "asset",
		StreamID: "stream", StreamPosition: 5, ActiveEventID: 1, ActivationGeneration: 2,
		PublishedRevision: 3, UrgentNoticeID: 7, UrgentNoticeRevision: 1,
		AppliedAt: start, ClockOffsetMilliseconds: 4, ClockUncertaintyMilliseconds: 9,
	}
	if err := installationStore.RecordDisplayFrameAcknowledgment(ctx, credentialHash, applied, true); err != nil {
		t.Fatalf("record first frame: %v", err)
	}
	stored := func() DisplayAcknowledgment {
		t.Helper()
		return acknowledgment(client.Display.GetX(maintenance, display.ID))
	}
	if got := stored(); !sameAcknowledgment(got, applied) || !got.AppliedAt.Equal(start) {
		t.Fatalf("first frame stored = %+v", got)
	}

	// A replaced Override at the same stream position, through the frame path.
	replaced := applied
	replaced.UrgentNoticeID, replaced.UrgentNoticeRevision = 8, 1
	replaced.AppliedAt = start.Add(time.Second)
	if err := installationStore.RecordDisplayFrameAcknowledgment(ctx, credentialHash, replaced, true); err != nil {
		t.Fatalf("record replaced Override at one position: %v", err)
	}
	if got := stored(); got.UrgentNoticeID != 8 || !got.AppliedAt.Equal(replaced.AppliedAt) {
		t.Fatalf("replacement stored = %+v", got)
	}
	// The legacy path still refuses the same replacement.
	legacy := applied
	legacy.UrgentNoticeID, legacy.UrgentNoticeRevision = 9, 1
	if _, err := installationStore.RecordDisplayAcknowledgment(ctx, credentialHash, legacy); !errors.Is(err, ErrDisplayAcknowledgmentConflict) {
		t.Fatalf("legacy replacement at one position error = %v, want a conflict", err)
	}

	// A fresh frame with an identical state and health renews AppliedAt.
	renewed := replaced
	renewed.AppliedAt = start.Add(2 * time.Second)
	if err := installationStore.RecordDisplayFrameAcknowledgment(ctx, credentialHash, renewed, true); err != nil {
		t.Fatalf("record identical fresh frame: %v", err)
	}
	if got := stored(); !got.AppliedAt.Equal(renewed.AppliedAt) {
		t.Fatalf("identical fresh frame AppliedAt = %v, want %v", got.AppliedAt, renewed.AppliedAt)
	}

	// A retry records the health and the renderer flag only.
	retry := renewed
	retry.UrgentNoticeID = 99
	retry.StreamPosition = 6
	retry.AppliedAt = start.Add(time.Hour)
	retry.ClockOffsetMilliseconds, retry.RendererUnstable = -12, true
	if err := installationStore.RecordDisplayFrameAcknowledgment(ctx, credentialHash, retry, false); err != nil {
		t.Fatalf("record retry: %v", err)
	}
	got := stored()
	if !got.RendererUnstable || got.ClockOffsetMilliseconds != -12 {
		t.Fatalf("retry health = %+v, want the reported health", got)
	}
	if got.UrgentNoticeID != 8 || got.StreamPosition != 5 || !got.AppliedAt.Equal(renewed.AppliedAt) {
		t.Fatalf("retry changed the applied state: %+v", got)
	}

	// A lower position on the same stream is a regression, on another
	// stream it is not.
	lower := renewed
	lower.StreamPosition = 4
	if err := installationStore.RecordDisplayFrameAcknowledgment(ctx, credentialHash, lower, true); !errors.Is(err, ErrDisplayAcknowledgmentRegression) {
		t.Fatalf("lower position error = %v, want a regression", err)
	}
	restarted := lower
	restarted.StreamID = "restarted"
	if err := installationStore.RecordDisplayFrameAcknowledgment(ctx, credentialHash, restarted, true); err != nil {
		t.Fatalf("record frame of a restarted process: %v", err)
	}

	// Another Display's ID with this credential is refused, and so is an
	// unknown credential.
	other := renewed
	other.DisplayID = display.ID + 1
	if err := installationStore.RecordDisplayFrameAcknowledgment(ctx, credentialHash, other, true); !errors.Is(err, ErrDisplayCredential) {
		t.Fatalf("other Display ID error = %v, want ErrDisplayCredential", err)
	}
	if err := installationStore.RecordDisplayFrameAcknowledgment(ctx, strings.Repeat("e", 64), renewed, true); !errors.Is(err, ErrDisplayCredential) {
		t.Fatalf("unknown credential error = %v, want ErrDisplayCredential", err)
	}
}
