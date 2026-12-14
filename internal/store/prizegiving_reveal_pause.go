package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/displayassignment"
	"github.com/dotwaffle/beamers/ent/displayoverride"
	"github.com/dotwaffle/beamers/ent/installation"
	"github.com/dotwaffle/beamers/ent/prizegiving"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
)

// revealPauseFault is a test seam. When it is set, a reconcile calls it
// after each write, with the Ceremony Session ID and the name of the
// write, and an error from it fails the reconcile.
var revealPauseFault func(sessionID int, write string) error

// errWriterClockMissing means that a writer did not give its clock to the
// reconcile of the Reveal coverage.
var errWriterClockMissing = errors.New("the writer clock is missing")

// reconcilePrizegivingRevealPauses stores the Override coverage at the
// writer instant now for the Program Output Reveal of each Locked plan of
// the Event. Each write that can change the coverage calls it, with the
// clock that the writer reads inside its transaction. Between two such
// writes, coverage can only end at an Override expiry, and the stored
// horizon records that expiry.
func (transaction *CommandTx) reconcilePrizegivingRevealPauses(
	ctx context.Context,
	eventID int,
	now time.Time,
) error {
	if now.IsZero() {
		return opaqueError("reconcile Reveal coverage", errWriterClockMissing)
	}
	plans, err := transaction.transaction.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(eventID),
			prizegiving.LockedEQ(true),
		).
		All(ctx)
	if err != nil {
		return opaqueError("load Prizegiving Reveals for Override coverage", err)
	}
	for _, plan := range plans {
		if err := transaction.reconcilePrizegivingRevealPause(
			ctx,
			plan,
			now,
		); err != nil {
			return err
		}
	}
	return nil
}

// swallowedText returns the text of a swallowed reconcile failure, or an
// empty string when there is none.
func swallowedText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// revealCoverageSavepoint names the savepoint of an Emergency Alert
// reconcile.
const revealCoverageSavepoint = "reveal_coverage"

// reconcileOverrideRevealPauses reconciles the Reveal coverage after a
// write of a Replace Override of kind. An Emergency Alert reconciles in a
// savepoint, so a reconcile failure does not fail the alert. The first
// result is that swallowed failure, and the second result fails the
// command.
func (transaction *CommandTx) reconcileOverrideRevealPauses(
	ctx context.Context,
	eventID int,
	now time.Time,
	kind DisplayOverrideKind,
) (swallowed, fatal error) {
	if kind == DisplayOverrideEmergencyAlert {
		return transaction.reconcileEmergencyRevealPauses(ctx, eventID, now)
	}
	return nil, transaction.reconcilePrizegivingRevealPauses(ctx, eventID, now)
}

// reconcileEmergencyRevealPauses runs the reconcile for an Emergency Alert
// write in a savepoint. A failed reconcile rolls back to the savepoint, so
// the Prizegiving and Session revisions stay equal, and the Emergency
// Alert write continues. The next write that reconciles stores the pause.
// A failure of the savepoint itself fails the command. The first result
// is the reconcile failure that the rollback swallowed. The store does
// not log it, so the caller records it.
func (transaction *CommandTx) reconcileEmergencyRevealPauses(
	ctx context.Context,
	eventID int,
	now time.Time,
) (swallowed, fatal error) {
	if _, err := transaction.transaction.ExecContext(
		ctx, "SAVEPOINT "+revealCoverageSavepoint,
	); err != nil {
		return nil, opaqueError("open the Reveal coverage savepoint", err)
	}
	if reconcileErr := transaction.reconcilePrizegivingRevealPauses(
		ctx, eventID, now,
	); reconcileErr != nil {
		if _, err := transaction.transaction.ExecContext(
			ctx, "ROLLBACK TO "+revealCoverageSavepoint,
		); err != nil {
			return nil, opaqueError("roll back the Reveal coverage savepoint", err)
		}
		swallowed = reconcileErr
	}
	if _, err := transaction.transaction.ExecContext(
		ctx, "RELEASE "+revealCoverageSavepoint,
	); err != nil {
		return nil, opaqueError("release the Reveal coverage savepoint", err)
	}
	return swallowed, nil
}

func (transaction *CommandTx) reconcilePrizegivingRevealPause(
	ctx context.Context,
	plan *ent.Prizegiving,
	now time.Time,
) error {
	foundSession, err := transaction.transaction.Session.Query().
		Where(
			session.IDEQ(plan.CeremonySessionID),
			session.EventIDEQ(plan.EventID),
			session.ProgramOutputKindEQ(session.ProgramOutputKindResult),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return opaqueError("load Prizegiving Reveal for pause update", err)
	}
	// A stored pause always needs the reconcile, also when its horizon has
	// passed. A Reveal with no stored pause that completed by now needs no
	// write.
	index := slices.IndexFunc(
		plan.ItemStates,
		func(state prizegivingvalue.StageState) bool {
			return state.ItemRef == foundSession.ProgramOutputResult.ItemRef &&
				state.Status == prizegivingvalue.StageRevealing &&
				(!state.RevealPausedAt.IsZero() ||
					state.EffectiveAt(now).Status == prizegivingvalue.StageRevealing)
		},
	)
	if index < 0 {
		return nil
	}
	coverage, err := revealCoverageAt(
		ctx,
		transaction.transaction.Client(),
		plan.EventID,
		plan.CeremonySessionID,
		now,
	)
	if err != nil {
		return err
	}
	current := plan.ItemStates[index]
	next := current.WithRevealCoverage(coverage, now)
	if next == current {
		return nil
	}
	if foundSession.ProgramOutputRevision != plan.OperationRevision {
		return ErrProgramRevision
	}
	states := slices.Clone(plan.ItemStates)
	states[index] = next
	if _, err = transaction.transaction.Prizegiving.UpdateOne(plan).
		Where(prizegiving.OperationRevisionEQ(plan.OperationRevision)).
		AddOperationRevision(1).
		SetItemStates(states).
		Save(ctx); err != nil {
		if ent.IsNotFound(err) {
			return ErrProgramRevision
		}
		return opaqueError("save Prizegiving Reveal pause", err)
	}
	if faultErr := injectRevealPauseFault(plan.CeremonySessionID, "plan"); faultErr != nil {
		return faultErr
	}
	if _, err = transaction.transaction.Session.UpdateOne(foundSession).
		Where(session.ProgramOutputRevisionEQ(plan.OperationRevision)).
		SetProgramOutputRevision(plan.OperationRevision + 1).
		Save(ctx); err != nil {
		if ent.IsNotFound(err) {
			return ErrProgramRevision
		}
		return opaqueError("advance Program Output after Reveal pause", err)
	}
	return injectRevealPauseFault(plan.CeremonySessionID, "session")
}

func injectRevealPauseFault(sessionID int, write string) error {
	if revealPauseFault == nil {
		return nil
	}
	return revealPauseFault(sessionID, write)
}

// revealCoverageAt finds the Replace Override coverage of the Program
// Channel of one Ceremony at the writer instant now. It uses the current
// Display Assignments, routing, and Override targets. The consumers are the
// Displays that show the Program Output of the Ceremony. An Event that is
// not the Active Event has no consumers.
func revealCoverageAt(
	ctx context.Context,
	client *ent.Client,
	eventID, sessionID int,
	now time.Time,
) (prizegivingvalue.RevealCoverage, error) {
	active, err := client.Installation.Query().
		Where(installation.ActiveEventIDEQ(eventID)).
		Exist(ctx)
	if err != nil {
		return prizegivingvalue.RevealCoverage{}, opaqueError(
			"load Active Event for Reveal coverage",
			err,
		)
	}
	if !active {
		return prizegivingvalue.RevealCoverage{}, nil
	}
	assignments, err := client.DisplayAssignment.Query().
		Where(
			displayassignment.EventIDEQ(eventID),
			displayassignment.ViewKeyEQ("competition-output"),
		).
		All(ctx)
	if err != nil {
		return prizegivingvalue.RevealCoverage{}, opaqueError(
			"load Program Channel Display consumers",
			err,
		)
	}
	if len(assignments) == 0 {
		return prizegivingvalue.RevealCoverage{}, nil
	}
	routing, err := loadProgramChannelRouting(ctx, client, eventID)
	if err != nil {
		return prizegivingvalue.RevealCoverage{}, err
	}
	consumers := make([]*ent.DisplayAssignment, 0, len(assignments))
	consumerIDs := make([]int, 0, len(assignments))
	for _, assignment := range assignments {
		if routing.channelAt(assignment.LocationID) == sessionID {
			consumers = append(consumers, assignment)
			consumerIDs = append(consumerIDs, assignment.DisplayID)
		}
	}
	if len(consumers) == 0 {
		return prizegivingvalue.RevealCoverage{}, nil
	}
	overrides, err := client.DisplayOverride.Query().
		Where(
			displayoverride.EventIDEQ(eventID),
			displayoverride.PresentationEQ(displayoverride.PresentationReplace),
			displayoverride.ClearedAtIsNil(),
			displayoverride.Or(
				displayoverride.ExpiresAtIsNil(),
				displayoverride.ExpiresAtGT(now),
			),
		).
		All(ctx)
	if err != nil {
		return prizegivingvalue.RevealCoverage{}, opaqueError(
			"load Replace Overrides for Reveal coverage",
			err,
		)
	}
	covering := make([]prizegivingvalue.RevealCoverageOverride, 0, len(overrides))
	for _, candidate := range overrides {
		displayIDs, resolveErr := replaceOverrideDisplayIDs(
			ctx,
			client,
			eventID,
			consumers,
			candidate,
		)
		if resolveErr != nil {
			return prizegivingvalue.RevealCoverage{}, resolveErr
		}
		covering = append(covering, prizegivingvalue.RevealCoverageOverride{
			DisplayIDs: displayIDs,
			ExpiresAt:  timeOrZero(candidate.ExpiresAt),
		})
	}
	return prizegivingvalue.RevealCoverageAt(consumerIDs, covering, now), nil
}

// replaceOverrideDisplayIDs resolves the Displays that one Replace Override
// covers. It counts each matching Override, whichever Override of the same
// kind a Display selects.
func replaceOverrideDisplayIDs(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	consumers []*ent.DisplayAssignment,
	found *ent.DisplayOverride,
) ([]int, error) {
	if found.Kind == displayoverride.KindTechnicalDifficulties {
		displayIDs := make([]int, 0, len(consumers))
		for _, consumer := range consumers {
			if assignmentInDisplayGroup(consumer, found.TargetGroupKey) {
				displayIDs = append(displayIDs, consumer.DisplayID)
			}
		}
		return displayIDs, nil
	}
	targets, err := resolveOverrideTargets(
		ctx,
		client,
		eventID,
		DisplayOverrideTarget{
			Type: DisplayOverrideTargetType(found.TargetType.String()),
			ID:   found.TargetID,
			Key:  found.TargetGroupKey,
		},
	)
	if err != nil {
		return nil, err
	}
	displayIDs := make([]int, 0, len(targets))
	for _, target := range targets {
		displayIDs = append(displayIDs, target.ID)
	}
	return displayIDs, nil
}

func timeOrZero(value *time.Time) time.Time {
	if value == nil {
		return time.Time{}
	}
	return *value
}
