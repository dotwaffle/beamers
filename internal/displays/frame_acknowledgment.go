package displays

import (
	"context"
	"errors"
	"math"

	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// ErrStaleFrame means an acknowledgment names an older frame than the one
// recorded, or its proof expired.
var ErrStaleFrame = errors.New("Display frame is stale")

// FrameSequencer runs the acknowledgment section of one Display. The Display
// stream hub implements it.
type FrameSequencer interface {
	SequenceAcknowledgment(
		ctx context.Context,
		state displaystream.ProofState,
		record func(displaystream.AcknowledgmentOrder) (advance bool, err error),
	) error
}

// FrameHealth is the clock and renderer health that a Display reports with
// an acknowledgment.
type FrameHealth struct {
	ClockOffset      int64
	ClockUncertainty uint64
	RendererUnstable bool
}

// FrameAcknowledgmentOutcome names what an accepted acknowledgment did.
type FrameAcknowledgmentOutcome string

const (
	// FrameAcknowledgmentFresh recorded a newer frame and renewed AppliedAt.
	FrameAcknowledgmentFresh FrameAcknowledgmentOutcome = "ok"
	// FrameAcknowledgmentRetry repeated the recorded frame and wrote nothing.
	FrameAcknowledgmentRetry FrameAcknowledgmentOutcome = "retry"
	// FrameAcknowledgmentUnstable recorded only the reported renderer
	// failure and health.
	FrameAcknowledgmentUnstable FrameAcknowledgmentOutcome = "unstable"
)

// AcknowledgeFrame records that the Display of credential applied the frame
// of a verified proof. The proof must name the authenticated Display.
//
// The sequencer orders the acknowledgments of one Display:
//
//   - a newer frame with an unexpired proof records the whole state and
//     renews AppliedAt;
//   - the recorded frame again is a retry, and writes nothing;
//   - an older frame is refused with ErrStaleFrame;
//   - an expired proof is refused with ErrStaleFrame.
//
// A report of an unstable renderer is an exception for a retry and an
// expired proof: it records the flag and the health, and keeps AppliedAt.
func (service *Service) AcknowledgeFrame(
	ctx context.Context,
	credential string,
	proof displaystream.ProofState,
	health FrameHealth,
	sequencer FrameSequencer,
) (FrameAcknowledgmentOutcome, error) {
	if !validDisplayToken(credential) {
		return "", ErrDisplayAuthentication
	}
	if sequencer == nil {
		return "", errors.New("display acknowledgment sequencer is required")
	}
	if health.ClockOffset < -maxClockHealthMillis || health.ClockOffset > maxClockHealthMillis ||
		health.ClockUncertainty > uint64(maxClockHealthMillis) ||
		proof.StreamPosition > math.MaxInt64 {
		return "", ErrInvalidAcknowledgment
	}
	ctx = systemactor.NewContext(ctx, systemactor.Display)
	credentialHash := digest(credential)
	found, err := service.storage.Displays().FindDisplayByCredential(ctx, credentialHash)
	if errors.Is(err, store.ErrDisplayCredential) {
		return "", ErrDisplayAuthentication
	}
	if err != nil {
		return "", err
	}
	if int64(found.ID) != proof.DisplayID {
		return "", ErrInvalidAcknowledgment
	}
	var outcome FrameAcknowledgmentOutcome
	err = sequencer.SequenceAcknowledgment(ctx, proof, func(order displaystream.AcknowledgmentOrder) (bool, error) {
		// The clock is read inside the section. An acknowledgment that
		// waited behind another one is judged at the time it records,
		// and AppliedAt never goes back within one Display.
		now := service.now().UTC()
		expired := !now.Before(proof.ValidUntil)
		applied := frameAcknowledgment(found.ID, proof, health)
		applied.AppliedAt = now
		switch {
		case order == displaystream.AcknowledgmentLower:
			return false, ErrStaleFrame
		case order == displaystream.AcknowledgmentHigher && !expired:
			outcome = FrameAcknowledgmentFresh
			return true, service.recordFrameAcknowledgment(ctx, credentialHash, applied, true)
		case health.RendererUnstable:
			outcome = FrameAcknowledgmentUnstable
			return false, service.recordFrameAcknowledgment(ctx, credentialHash, applied, false)
		case expired:
			return false, ErrStaleFrame
		default:
			outcome = FrameAcknowledgmentRetry
			return false, nil
		}
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

func (service *Service) recordFrameAcknowledgment(
	ctx context.Context,
	credentialHash string,
	applied store.DisplayAcknowledgment,
	fresh bool,
) error {
	err := service.storage.Displays().RecordDisplayFrameAcknowledgment(ctx, credentialHash, applied, fresh)
	switch {
	case errors.Is(err, store.ErrDisplayCredential):
		return ErrDisplayAuthentication
	case errors.Is(err, store.ErrDisplayAcknowledgmentRegression):
		return ErrStaleFrame
	}
	return err
}

func frameAcknowledgment(
	displayID int,
	proof displaystream.ProofState,
	health FrameHealth,
) store.DisplayAcknowledgment {
	return store.DisplayAcknowledgment{
		DisplayID: displayID, ProtocolVersion: proof.ProtocolVersion,
		AssetVersion: proof.AssetVersion, StreamID: proof.StreamID,
		StreamPosition:                int64(proof.StreamPosition), //nolint:gosec // AcknowledgeFrame bounds it.
		ActiveEventID:                 int(proof.ActiveEventID),
		ActivationGeneration:          int(proof.ActivationGeneration),
		PublishedRevision:             int(proof.PublishedRevision),
		StageMessageID:                int(proof.StageMessageID),
		StageMessageRevision:          int(proof.StageMessageRevision),
		TechnicalDifficultiesID:       int(proof.TechnicalDifficultiesID),
		TechnicalDifficultiesRevision: int(proof.TechnicalDifficultiesRevision),
		UrgentNoticeID:                int(proof.UrgentNoticeID),
		UrgentNoticeRevision:          int(proof.UrgentNoticeRevision),
		EmergencyAlertID:              int(proof.EmergencyAlertID),
		EmergencyAlertRevision:        int(proof.EmergencyAlertRevision),
		AppliedStandby:                proof.Standby,
		ClockOffsetMilliseconds:       health.ClockOffset,
		ClockUncertaintyMilliseconds:  int64(health.ClockUncertainty), //nolint:gosec // AcknowledgeFrame bounds it.
		RendererUnstable:              health.RendererUnstable,
	}
}
