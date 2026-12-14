package store

import (
	"context"
	"errors"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/displaycredential"
)

// ErrDisplayAcknowledgmentRegression means a Display reported an older cursor.
var ErrDisplayAcknowledgmentRegression = errors.New("Display acknowledgment regressed")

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
//
// The acknowledgment commits in a batch with the acknowledgments of other
// Displays (see acknowledgmentBatcher), and the call returns after that
// batch committed. A refusal fails only this acknowledgment. A nil result
// means that the acknowledgment is durable. When ctx ends before a batch
// takes the acknowledgment, the call returns the error of ctx and nothing is
// stored. Once a batch has taken it, the call returns the outcome of that
// batch, also after ctx ends, so that the caller advances its ledger exactly
// when the store recorded the acknowledgment.
func (view DisplaysReader) RecordDisplayFrameAcknowledgment(
	ctx context.Context,
	credentialHash string,
	applied DisplayAcknowledgment,
	fresh bool,
) error {
	if err := requireActor(ctx, "SQLite.RecordDisplayFrameAcknowledgment"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return opaqueError("record Display frame acknowledgment", err)
	}
	// The statements keep the actor and the trace of the request, but a
	// cancel must not interrupt a statement in a shared transaction.
	recordCtx := context.WithoutCancel(ctx)
	item := &pendingAcknowledgment{
		apply: func(transaction *ent.Tx) error {
			return recordDisplayFrameAcknowledgment(recordCtx, transaction, credentialHash, applied, fresh)
		},
		result: make(chan error, 1),
	}
	// The batch transaction outlives this request, so it does not take ctx.
	//nolint:contextcheck // A cancel of one request must not roll back a batch.
	if err := view.s.enqueueAcknowledgment(item); err != nil {
		return err
	}
	select {
	case err := <-item.result:
		return err
	case <-ctx.Done():
		if view.s.abandonAcknowledgment(item) {
			return opaqueError("record Display frame acknowledgment", ctx.Err())
		}
		// A batch has taken the acknowledgment. Its outcome comes after at
		// most that one batch.
		return <-item.result
	}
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
