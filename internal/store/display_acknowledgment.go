package store

import (
	"context"
	"errors"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/display"
	"github.com/dotwaffle/beamers/ent/displaycredential"
)

var (
	// ErrDisplayAcknowledgmentRegression means a Display reported an older cursor.
	ErrDisplayAcknowledgmentRegression = errors.New("Display acknowledgment regressed")
	// ErrDisplayAcknowledgmentConflict means one cursor was reused for different state.
	ErrDisplayAcknowledgmentConflict = errors.New("Display acknowledgment cursor conflicts")
)

// DisplayAcknowledgment is the latest state one Display reports applying.
type DisplayAcknowledgment struct {
	DisplayID                     int
	ProtocolVersion               string
	AssetVersion                  string
	StreamID                      string
	StreamPosition                int64
	ActiveEventID                 int
	ActivationGeneration          int
	PublishedRevision             int
	StageMessageID                int
	StageMessageRevision          int
	TechnicalDifficultiesID       int
	TechnicalDifficultiesRevision int
	UrgentNoticeID                int
	UrgentNoticeRevision          int
	EmergencyAlertID              int
	EmergencyAlertRevision        int
	AppliedAt                     time.Time
	AppliedStandby                bool
	ClockOffsetMilliseconds       int64
	ClockUncertaintyMilliseconds  int64
	RendererUnstable              bool
}

// RecordDisplayAcknowledgment atomically advances one authenticated Display's applied state.
func (installationStore *SQLite) RecordDisplayAcknowledgment(
	ctx context.Context,
	credentialHash string,
	applied DisplayAcknowledgment,
) (DisplayAcknowledgment, error) {
	if err := requireActor(ctx, "SQLite.RecordDisplayAcknowledgment"); err != nil {
		return DisplayAcknowledgment{}, err
	}

	return withTx(ctx, installationStore.client, "Display acknowledgment", func(transaction *ent.Tx) (DisplayAcknowledgment, error) {
		return recordDisplayAcknowledgment(ctx, transaction, credentialHash, applied)
	})
}

func recordDisplayAcknowledgment(
	ctx context.Context,
	transaction *ent.Tx,
	credentialHash string,
	applied DisplayAcknowledgment,
) (DisplayAcknowledgment, error) {
	credential, err := transaction.DisplayCredential.Query().Where(
		displaycredential.TokenHashEQ(credentialHash),
		displaycredential.RevokedAtIsNil(),
	).WithDisplay().Only(ctx)
	if ent.IsNotFound(err) {
		return DisplayAcknowledgment{}, ErrDisplayCredential
	}
	if err != nil {
		return DisplayAcknowledgment{}, opaqueError("authenticate Display acknowledgment", err)
	}
	found := credential.Edges.Display
	if found == nil {
		return DisplayAcknowledgment{}, opaqueError(
			"load Display acknowledgment owner",
			errors.New("missing Display"),
		)
	}
	applied.DisplayID = found.ID
	if found.AppliedStreamID == applied.StreamID {
		switch {
		case found.AppliedStreamPosition > applied.StreamPosition:
			return DisplayAcknowledgment{}, ErrDisplayAcknowledgmentRegression
		case found.AppliedStreamPosition == applied.StreamPosition:
			current := acknowledgment(found)
			if !sameAppliedState(current, applied) &&
				!sameStateWithExpiredOverrides(current, applied) {
				return DisplayAcknowledgment{}, ErrDisplayAcknowledgmentConflict
			}
			if sameAcknowledgment(current, applied) {
				return current, nil
			}
		}
	}
	updated, err := transaction.Display.Update().Where(
		display.IDEQ(found.ID),
		display.Or(
			display.AppliedStreamIDNEQ(applied.StreamID),
			display.AppliedStreamPositionLT(applied.StreamPosition),
			display.And(
				display.AppliedStreamIDEQ(applied.StreamID),
				display.AppliedStreamPositionEQ(applied.StreamPosition),
			),
		),
	).
		SetAppliedProtocolVersion(applied.ProtocolVersion).
		SetAppliedAssetVersion(applied.AssetVersion).
		SetAppliedStreamID(applied.StreamID).
		SetAppliedStreamPosition(applied.StreamPosition).
		SetAppliedActiveEventID(applied.ActiveEventID).
		SetAppliedActivationGeneration(applied.ActivationGeneration).
		SetAppliedPublishedRevision(applied.PublishedRevision).
		SetAppliedStageMessageID(applied.StageMessageID).
		SetAppliedStageMessageRevision(applied.StageMessageRevision).
		SetAppliedTechnicalDifficultiesID(applied.TechnicalDifficultiesID).
		SetAppliedTechnicalDifficultiesRevision(applied.TechnicalDifficultiesRevision).
		SetAppliedUrgentNoticeID(applied.UrgentNoticeID).
		SetAppliedUrgentNoticeRevision(applied.UrgentNoticeRevision).
		SetAppliedEmergencyAlertID(applied.EmergencyAlertID).
		SetAppliedEmergencyAlertRevision(applied.EmergencyAlertRevision).
		SetAppliedStandby(applied.AppliedStandby).
		SetClockOffsetMilliseconds(applied.ClockOffsetMilliseconds).
		SetClockUncertaintyMilliseconds(applied.ClockUncertaintyMilliseconds).
		SetRendererUnstable(applied.RendererUnstable).
		SetAppliedAt(applied.AppliedAt).
		Save(ctx)
	if err != nil {
		return DisplayAcknowledgment{}, opaqueError("record Display acknowledgment", err)
	}
	if updated != 1 {
		return DisplayAcknowledgment{}, ErrDisplayAcknowledgmentConflict
	}
	return applied, nil
}

// RecordDisplayFrameAcknowledgment records an acknowledgment of a
// server-signed Display frame. The caller has verified the proof and ordered
// the acknowledgment in the per-Display section, so a different state at
// the same stream position is accepted. A lower position on the same stream
// is still a regression.
//
// A fresh acknowledgment records the whole applied state and its AppliedAt.
// Any other acknowledgment records only the clock health and the renderer
// flag, and keeps the applied state and AppliedAt. The authenticated Display
// must be applied.DisplayID.
func (installationStore *SQLite) RecordDisplayFrameAcknowledgment(
	ctx context.Context,
	credentialHash string,
	applied DisplayAcknowledgment,
	fresh bool,
) error {
	if err := requireActor(ctx, "SQLite.RecordDisplayFrameAcknowledgment"); err != nil {
		return err
	}
	_, err := withTx(ctx, installationStore.client, "Display frame acknowledgment", func(transaction *ent.Tx) (struct{}, error) {
		return struct{}{}, recordDisplayFrameAcknowledgment(ctx, transaction, credentialHash, applied, fresh)
	})
	return err
}

func recordDisplayFrameAcknowledgment(
	ctx context.Context,
	transaction *ent.Tx,
	credentialHash string,
	applied DisplayAcknowledgment,
	fresh bool,
) error {
	credential, err := transaction.DisplayCredential.Query().Where(
		displaycredential.TokenHashEQ(credentialHash),
		displaycredential.RevokedAtIsNil(),
	).WithDisplay().Only(ctx)
	if ent.IsNotFound(err) {
		return ErrDisplayCredential
	}
	if err != nil {
		return opaqueError("authenticate Display frame acknowledgment", err)
	}
	found := credential.Edges.Display
	if found == nil || found.ID != applied.DisplayID {
		return ErrDisplayCredential
	}
	update := transaction.Display.UpdateOneID(found.ID).
		SetClockOffsetMilliseconds(applied.ClockOffsetMilliseconds).
		SetClockUncertaintyMilliseconds(applied.ClockUncertaintyMilliseconds).
		SetRendererUnstable(applied.RendererUnstable)
	if fresh {
		if found.AppliedStreamID == applied.StreamID &&
			found.AppliedStreamPosition > applied.StreamPosition {
			return ErrDisplayAcknowledgmentRegression
		}
		update = update.
			SetAppliedProtocolVersion(applied.ProtocolVersion).
			SetAppliedAssetVersion(applied.AssetVersion).
			SetAppliedStreamID(applied.StreamID).
			SetAppliedStreamPosition(applied.StreamPosition).
			SetAppliedActiveEventID(applied.ActiveEventID).
			SetAppliedActivationGeneration(applied.ActivationGeneration).
			SetAppliedPublishedRevision(applied.PublishedRevision).
			SetAppliedStageMessageID(applied.StageMessageID).
			SetAppliedStageMessageRevision(applied.StageMessageRevision).
			SetAppliedTechnicalDifficultiesID(applied.TechnicalDifficultiesID).
			SetAppliedTechnicalDifficultiesRevision(applied.TechnicalDifficultiesRevision).
			SetAppliedUrgentNoticeID(applied.UrgentNoticeID).
			SetAppliedUrgentNoticeRevision(applied.UrgentNoticeRevision).
			SetAppliedEmergencyAlertID(applied.EmergencyAlertID).
			SetAppliedEmergencyAlertRevision(applied.EmergencyAlertRevision).
			SetAppliedStandby(applied.AppliedStandby).
			SetAppliedAt(applied.AppliedAt)
	}
	if _, err := update.Save(ctx); err != nil {
		return opaqueError("record Display frame acknowledgment", err)
	}
	return nil
}

func acknowledgment(found *ent.Display) DisplayAcknowledgment {
	result := DisplayAcknowledgment{
		DisplayID: found.ID, ProtocolVersion: found.AppliedProtocolVersion,
		AssetVersion: found.AppliedAssetVersion,
		StreamID:     found.AppliedStreamID, StreamPosition: found.AppliedStreamPosition,
		ActiveEventID:                 found.AppliedActiveEventID,
		ActivationGeneration:          found.AppliedActivationGeneration,
		PublishedRevision:             found.AppliedPublishedRevision,
		StageMessageID:                found.AppliedStageMessageID,
		StageMessageRevision:          found.AppliedStageMessageRevision,
		TechnicalDifficultiesID:       found.AppliedTechnicalDifficultiesID,
		TechnicalDifficultiesRevision: found.AppliedTechnicalDifficultiesRevision,
		UrgentNoticeID:                found.AppliedUrgentNoticeID,
		UrgentNoticeRevision:          found.AppliedUrgentNoticeRevision,
		EmergencyAlertID:              found.AppliedEmergencyAlertID,
		EmergencyAlertRevision:        found.AppliedEmergencyAlertRevision,
		AppliedStandby:                found.AppliedStandby,
		ClockOffsetMilliseconds:       found.ClockOffsetMilliseconds,
		ClockUncertaintyMilliseconds:  found.ClockUncertaintyMilliseconds,
		RendererUnstable:              found.RendererUnstable,
	}
	if found.AppliedAt != nil {
		result.AppliedAt = *found.AppliedAt
	}
	return result
}

func sameAcknowledgment(first, second DisplayAcknowledgment) bool {
	return first.DisplayID == second.DisplayID &&
		sameAppliedState(first, second) &&
		first.ClockOffsetMilliseconds == second.ClockOffsetMilliseconds &&
		first.ClockUncertaintyMilliseconds == second.ClockUncertaintyMilliseconds &&
		first.RendererUnstable == second.RendererUnstable
}

func sameAppliedState(first, second DisplayAcknowledgment) bool {
	return sameAppliedStateWithoutOverrides(first, second) &&
		first.StageMessageID == second.StageMessageID &&
		first.StageMessageRevision == second.StageMessageRevision &&
		first.TechnicalDifficultiesID == second.TechnicalDifficultiesID &&
		first.TechnicalDifficultiesRevision == second.TechnicalDifficultiesRevision &&
		first.UrgentNoticeID == second.UrgentNoticeID &&
		first.UrgentNoticeRevision == second.UrgentNoticeRevision &&
		first.EmergencyAlertID == second.EmergencyAlertID &&
		first.EmergencyAlertRevision == second.EmergencyAlertRevision
}

func sameStateWithExpiredOverrides(first, second DisplayAcknowledgment) bool {
	return sameAppliedStateWithoutOverrides(first, second) &&
		overrideReferenceClearedOrEqual(
			first.StageMessageID, first.StageMessageRevision,
			second.StageMessageID, second.StageMessageRevision,
		) &&
		overrideReferenceClearedOrEqual(
			first.TechnicalDifficultiesID, first.TechnicalDifficultiesRevision,
			second.TechnicalDifficultiesID, second.TechnicalDifficultiesRevision,
		) &&
		overrideReferenceClearedOrEqual(
			first.UrgentNoticeID, first.UrgentNoticeRevision,
			second.UrgentNoticeID, second.UrgentNoticeRevision,
		) &&
		overrideReferenceClearedOrEqual(
			first.EmergencyAlertID, first.EmergencyAlertRevision,
			second.EmergencyAlertID, second.EmergencyAlertRevision,
		)
}

func overrideReferenceClearedOrEqual(
	firstID, firstRevision, secondID, secondRevision int,
) bool {
	return firstID == secondID && firstRevision == secondRevision ||
		firstID > 0 && secondID == 0 && secondRevision == 0
}

func sameAppliedStateWithoutOverrides(first, second DisplayAcknowledgment) bool {
	return first.ProtocolVersion == second.ProtocolVersion &&
		first.AssetVersion == second.AssetVersion &&
		first.StreamID == second.StreamID &&
		first.ActiveEventID == second.ActiveEventID &&
		first.ActivationGeneration == second.ActivationGeneration &&
		first.PublishedRevision == second.PublishedRevision &&
		first.AppliedStandby == second.AppliedStandby
}
