package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/installation"
	"github.com/dotwaffle/beamers/ent/prizegiving"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
)

// ErrTimedRevealFloor means a Result Item that a host pass publishes is not
// stored as Revealed at the clock of the pass, so the pass must roll back.
var ErrTimedRevealFloor = errors.New("published Result Item is not stored as Revealed")

// stageStateFault is a test seam. When it is set, each derivation of a
// stored Result Item state of a Ceremony calls it first, and an error from
// it fails that derivation.
var stageStateFault func(sessionID int) error

// TimedRevealScanParams selects the clock of one scan for timed Reveals
// and the Ceremonies that the scan must not load.
type TimedRevealScanParams struct {
	// At is the clock at which the scan derives each Result Item state.
	At time.Time
	// Deferred holds the Session IDs of the Ceremonies whose retry time has
	// not come. The scan returns them as deferred and loads nothing for them.
	Deferred map[int]bool
}

// TimedRevealScan is one scan of the eligible Ceremonies of the Active
// Event.
type TimedRevealScan struct {
	// EventID is the Active Event, or zero when no Event is active.
	EventID int
	// Ceremonies holds one entry for each Ceremony Session of the Active
	// Event that is Live and has a Locked Prizegiving plan.
	Ceremonies []TimedRevealCeremony
}

// TimedRevealCeremony is the scan entry of one eligible Ceremony.
type TimedRevealCeremony struct {
	SessionID int
	// Deferred is true when the caller deferred the Ceremony. The other
	// fields are then empty.
	Deferred bool
	// Err is the failure to load this Ceremony. The other fields are then
	// empty.
	Err error
	// ReleasePolicy is the policy of the Locked plan.
	ReleasePolicy prizegivingvalue.ReleasePolicy
	// PublicationOrder is the publication order of the lock that the next
	// publication uses: the lock of the current publication when one
	// exists, otherwise the lock of the plan.
	PublicationOrder []PrizegivingResultItemRef
	// Publication is the current Prizegiving publication. Its revision is
	// zero when none exists.
	Publication TimedRevealPublication
	// States holds each stored Result Item state, derived at the scan clock.
	States []PrizegivingStageState
}

// TimedRevealPublication holds the parts of one Prizegiving publication
// that a scan needs.
type TimedRevealPublication struct {
	Revision int
	Status   ResultsPublicationStatus
	Items    []PrizegivingResultItemRef
}

// LoadTimedRevealCandidates returns each eligible Ceremony of the Active
// Event with its Result Item states derived at params.At. It reads in one
// read transaction. A failure in one Ceremony goes into the entry of that
// Ceremony, and the scan continues with the next Ceremony.
func (view ProgramReader) LoadTimedRevealCandidates(
	ctx context.Context,
	params TimedRevealScanParams,
) (TimedRevealScan, error) {
	if err := requireActor(ctx, "SQLite.LoadTimedRevealCandidates"); err != nil {
		return TimedRevealScan{}, err
	}
	return withReadTx(
		ctx, view.s.readClient(), "load timed Reveal candidates",
		func(transaction *ent.Tx) (TimedRevealScan, error) {
			return loadTimedRevealCandidates(ctx, transaction.Client(), params)
		},
	)
}

func loadTimedRevealCandidates(
	ctx context.Context,
	client *ent.Client,
	params TimedRevealScanParams,
) (TimedRevealScan, error) {
	active, err := client.Installation.Query().
		Where(installation.ActiveEventIDNotNil()).
		Only(ctx)
	if ent.IsNotFound(err) {
		return TimedRevealScan{}, nil
	}
	if err != nil {
		return TimedRevealScan{}, opaqueError("load Active Event for timed Reveals", err)
	}
	eventID := *active.ActiveEventID
	ceremonyIDs, err := client.Session.Query().
		Where(
			session.EventIDEQ(eventID),
			session.LifecycleEQ(session.LifecycleLive),
		).
		IDs(ctx)
	if err != nil {
		return TimedRevealScan{}, opaqueError("load Live Sessions for timed Reveals", err)
	}
	// The scan selects only the Ceremony IDs first, so a plan whose stored
	// values do not decode fails only the entry of its Ceremony.
	planIDs, err := client.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(eventID),
			prizegiving.LockedEQ(true),
			prizegiving.CeremonySessionIDIn(ceremonyIDs...),
		).
		Order(ent.Asc(prizegiving.FieldCeremonySessionID)).
		Select(prizegiving.FieldCeremonySessionID).
		Ints(ctx)
	if err != nil {
		return TimedRevealScan{}, opaqueError("load Locked Prizegiving plans for timed Reveals", err)
	}
	scan := TimedRevealScan{EventID: eventID}
	for _, sessionID := range planIDs {
		entry := TimedRevealCeremony{SessionID: sessionID}
		switch {
		case params.Deferred[sessionID]:
			entry.Deferred = true
		default:
			loaded, loadErr := loadTimedRevealPlan(ctx, client, eventID, sessionID, params.At)
			if loadErr != nil {
				entry.Err = loadErr
			} else {
				entry = loaded
			}
		}
		scan.Ceremonies = append(scan.Ceremonies, entry)
	}
	return scan, nil
}

// loadTimedRevealPlan loads the Locked plan of one Ceremony and derives its
// Result Item states at at.
func loadTimedRevealPlan(
	ctx context.Context,
	client *ent.Client,
	eventID, sessionID int,
	at time.Time,
) (TimedRevealCeremony, error) {
	plan, err := client.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(eventID),
			prizegiving.CeremonySessionIDEQ(sessionID),
			prizegiving.LockedEQ(true),
		).
		Only(ctx)
	if err != nil {
		return TimedRevealCeremony{}, opaqueError("load the Locked Prizegiving plan for timed Reveals", err)
	}
	return loadTimedRevealCeremony(ctx, client, plan, at)
}

func loadTimedRevealCeremony(
	ctx context.Context,
	client *ent.Client,
	plan *ent.Prizegiving,
	at time.Time,
) (TimedRevealCeremony, error) {
	current, found, err := loadResultsPublication(
		ctx, client, plan.EventID, ResultsPublicationPrizegiving, plan.CeremonySessionID,
	)
	if err != nil {
		return TimedRevealCeremony{}, err
	}
	lock := prizegivingLock(plan.PreflightLock)
	order := lock.PublicationOrder
	if found {
		order = current.Lock.PublicationOrder
	}
	entry := TimedRevealCeremony{
		SessionID:        plan.CeremonySessionID,
		ReleasePolicy:    prizegivingvalue.ReleasePolicy(plan.ReleasePolicy),
		PublicationOrder: slices.Clone(order),
		Publication: TimedRevealPublication{
			Revision: current.Revision,
			Status:   current.Status,
			Items:    slices.Clone(current.Items),
		},
		States: make([]PrizegivingStageState, 0, len(plan.ItemStates)),
	}
	for _, value := range plan.ItemStates {
		derived, deriveErr := prizegivingStageStateAt(
			ctx, client, plan.EventID, plan.CeremonySessionID, value, at,
		)
		if deriveErr != nil {
			return TimedRevealCeremony{}, deriveErr
		}
		entry.States = append(entry.States, prizegivingStageState(derived))
	}
	return entry, nil
}

// SettleTimedRevealsParams names the Result Items that one host pass
// publishes, and the clock of that pass.
type SettleTimedRevealsParams struct {
	EventID, SessionID int
	// Items are the published Result Items. Only their identity counts: the
	// Kind, the Competition Session, and the Award key.
	Items      []PrizegivingResultItemRef
	ObservedAt time.Time
}

// SettleTimedReveals stores each named Result Item as its state derived at
// params.ObservedAt, so a later step back of the clock cannot show a
// published Result as Revealing. It finds each stored state by identity and
// keeps its stored ref. It changes no revision, because the derived state at
// ObservedAt does not change. Each named item must then be stored as
// Revealed, otherwise it returns ErrTimedRevealFloor. It returns the stored
// state of each named item, in the order of params.Items.
func (view ResultsTx) SettleTimedReveals(
	ctx context.Context,
	params SettleTimedRevealsParams,
) ([]PrizegivingStageState, error) {
	if err := requireActor(ctx, "CommandTx.SettleTimedReveals"); err != nil {
		return nil, err
	}
	client := view.tx.transaction.Client()
	plan, err := client.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(params.EventID),
			prizegiving.CeremonySessionIDEQ(params.SessionID),
			prizegiving.LockedEQ(true),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil, ErrTimedRevealFloor
	}
	if err != nil {
		return nil, opaqueError("load Prizegiving stage state to settle", err)
	}
	states := slices.Clone(plan.ItemStates)
	changed := false
	settled := make([]PrizegivingStageState, 0, len(params.Items))
	for _, ref := range params.Items {
		index := slices.IndexFunc(states, func(value prizegivingvalue.StageState) bool {
			return sameResultItemIdentity(value.ItemRef, prizegivingItemRefValue(ref))
		})
		if index < 0 {
			return nil, ErrTimedRevealFloor
		}
		stored := states[index]
		if stored.Status == prizegivingvalue.StageRevealing {
			derived, deriveErr := prizegivingStageStateAt(
				ctx, client, params.EventID, params.SessionID, stored, params.ObservedAt,
			)
			if deriveErr != nil {
				return nil, deriveErr
			}
			derived.ItemRef = stored.ItemRef
			states[index] = derived
			changed = true
		}
		if states[index].Status != prizegivingvalue.StageRevealed {
			return nil, ErrTimedRevealFloor
		}
		settled = append(settled, prizegivingStageState(states[index]))
	}
	if !changed {
		return settled, nil
	}
	if _, err := client.Prizegiving.UpdateOne(plan).SetItemStates(states).Save(ctx); err != nil {
		return nil, opaqueError("settle published Prizegiving Reveals", err)
	}
	return settled, nil
}

// sameResultItemIdentity compares two Result Item refs by identity. The
// display order is a position, not part of the identity.
func sameResultItemIdentity(left, right prizegivingvalue.ItemRef) bool {
	return left.Kind == right.Kind &&
		left.CompetitionSessionID == right.CompetitionSessionID &&
		left.AwardKey == right.AwardKey
}
