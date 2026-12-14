package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/competitionentry"
	"github.com/dotwaffle/beamers/ent/eventawardsdraft"
	"github.com/dotwaffle/beamers/ent/prizegiving"
	"github.com/dotwaffle/beamers/ent/prizegivingcompetition"
	"github.com/dotwaffle/beamers/ent/resultspublication"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
)

var (
	// ErrCompetitionPrizegivingAssignment means a Competition already belongs
	// to another Prizegiving or crosses an Event/type boundary.
	ErrCompetitionPrizegivingAssignment = errors.New("invalid Competition Prizegiving assignment")
	// ErrPrizegivingPlanRevision means a command used stale Prizegiving plan state.
	ErrPrizegivingPlanRevision = errors.New("Prizegiving plan revision conflict")
	// ErrPrizegivingLocked means Preflight has frozen the Prizegiving plan.
	ErrPrizegivingLocked = errors.New("Prizegiving plan is locked")
)

// PrizegivingResultItemRef identifies one ordered Result Item.
type PrizegivingResultItemRef struct {
	Kind                 prizegivingvalue.ItemKind `json:"kind"`
	CompetitionSessionID int                       `json:"competition_session_id,omitempty"`
	AwardKey             string                    `json:"award_key,omitempty"`
	DisplayOrder         int                       `json:"display_order"`
}

// PrizegivingResultItem adds presentation configuration.
type PrizegivingResultItem struct {
	Kind                 prizegivingvalue.ItemKind     `json:"kind"`
	CompetitionSessionID int                           `json:"competition_session_id,omitempty"`
	AwardKey             string                        `json:"award_key,omitempty"`
	DisplayOrder         int                           `json:"display_order"`
	RevealMethod         prizegivingvalue.RevealMethod `json:"reveal_method"`
}

// PrizegivingResultsTextTemplate is one exact template revision.
type PrizegivingResultsTextTemplate struct {
	Revision int    `json:"revision"`
	Source   string `json:"source"`
}

// PrizegivingCompetitionLock identifies one immutable Results Draft.
type PrizegivingCompetitionLock struct {
	SessionID     int    `json:"session_id"`
	DraftID       int    `json:"draft_id"`
	DraftRevision int    `json:"draft_revision"`
	Disposition   string `json:"disposition"`
}

// PrizegivingLockedResultItem binds one item to a Reveal Seed.
type PrizegivingLockedResultItem struct {
	PrizegivingResultItem
	RevealSeed uint64 `json:"reveal_seed"`
}

// PrizegivingPreflightLock is one immutable successful Preflight snapshot.
type PrizegivingPreflightLock struct {
	PlanRevision             int                            `json:"plan_revision"`
	ReleasePolicy            prizegivingvalue.ReleasePolicy `json:"release_policy"`
	CompetitionSources       []PrizegivingCompetitionLock   `json:"competition_sources"`
	EventAwardsDraftRevision int                            `json:"event_awards_draft_revision"`
	EventAwardsPathRevision  int                            `json:"event_awards_path_revision"`
	Sequence                 []PrizegivingLockedResultItem  `json:"sequence"`
	PublicationOrder         []PrizegivingResultItemRef     `json:"publication_order"`
	Template                 PrizegivingResultsTextTemplate `json:"template"`
	RenderSource             json.RawMessage                `json:"render_source,omitempty"`
}

// PrizegivingPlan is one editable or Preflight-locked release plan.
type PrizegivingPlan struct {
	ID                    int                            `json:"id"`
	EventID               int                            `json:"event_id"`
	CeremonySessionID     int                            `json:"ceremony_session_id"`
	Revision              int                            `json:"revision"`
	CompetitionSessionIDs []int                          `json:"competition_session_ids"`
	Sequence              []PrizegivingResultItem        `json:"sequence"`
	PublicationOrder      []PrizegivingResultItemRef     `json:"publication_order"`
	ReleasePolicy         prizegivingvalue.ReleasePolicy `json:"release_policy"`
	Template              PrizegivingResultsTextTemplate `json:"template"`
	Locked                bool                           `json:"locked"`
	Lock                  PrizegivingPreflightLock       `json:"lock"`
	LockedByAccountID     int                            `json:"locked_by_account_id,omitempty"`
	LockedAt              time.Time                      `json:"locked_at,omitzero"`
	CreatedByAccountID    int                            `json:"created_by_account_id"`
	CreatedAt             time.Time                      `json:"created_at"`
}

// SavePrizegivingPlanParams contains one whole editable plan snapshot.
type SavePrizegivingPlanParams struct {
	EventID, CeremonySessionID int
	ExpectedRevision           int
	CompetitionSessionIDs      []int
	Sequence                   []PrizegivingResultItem
	PublicationOrder           []PrizegivingResultItemRef
	ReleasePolicy              prizegivingvalue.ReleasePolicy
	Template                   PrizegivingResultsTextTemplate
}

// PrizegivingCompetitionPreflightState contains one assigned Competition source.
type PrizegivingCompetitionPreflightState struct {
	Draft              CompetitionResultsDraft
	ResolutionRequired bool
}

// PrizegivingEventAwardsPreflightState contains the assigned Award path source.
type PrizegivingEventAwardsPreflightState struct {
	DraftRevision int
	PathRevision  int
	Ready         bool
	Awards        []EventAward
}

// PrizegivingPreflightState is the complete current state for domain review.
type PrizegivingPreflightState struct {
	Plan         PrizegivingPlan
	Competitions []PrizegivingCompetitionPreflightState
	EventAwards  PrizegivingEventAwardsPreflightState
}

// PrizegivingPreviewState contains the exact immutable sources locked by Preflight.
type PrizegivingPreviewState struct {
	Plan               PrizegivingPlan
	CompetitionResults []CompetitionResultsDraft
	EventAwards        []EventAward
}

// PrizegivingCompetitionOrderState is source state for one default item group.
type PrizegivingCompetitionOrderState struct {
	SessionID    int
	PlannedStart time.Time
	Draft        CompetitionResultsDraft
}

// PrizegivingDefaultOrderState contains source state for initial ordering.
type PrizegivingDefaultOrderState struct {
	Competitions []PrizegivingCompetitionOrderState
	EventAwards  []EventAward
}

// LoadStandaloneResultsReleaseState returns one unassigned Competition's draft.
func (view ResultsTx) LoadStandaloneResultsReleaseState(
	ctx context.Context,
	eventID, competitionSessionID int,
) (PrizegivingCompetitionPreflightState, error) {
	if err := requireActor(ctx, "CommandTx.LoadStandaloneResultsReleaseState"); err != nil {
		return PrizegivingCompetitionPreflightState{}, err
	}

	found, err := view.tx.transaction.Session.Query().
		Where(
			session.IDEQ(competitionSessionID),
			session.EventIDEQ(eventID),
		).
		Only(ctx)
	if err != nil {
		return PrizegivingCompetitionPreflightState{}, ErrCompetitionPrizegivingAssignment
	}
	version, err := found.QueryPublishedVersions().
		Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).
		First(ctx)
	if err != nil || version.Type != sessionpublishedversion.TypeCompetition {
		return PrizegivingCompetitionPreflightState{}, ErrCompetitionPrizegivingAssignment
	}
	assigned, err := view.tx.transaction.PrizegivingCompetition.Query().
		Where(
			prizegivingcompetition.CompetitionSessionIDEQ(competitionSessionID),
		).
		Exist(ctx)
	if err != nil {
		return PrizegivingCompetitionPreflightState{}, opaqueError(
			"check standalone Competition assignment",
			err,
		)
	}
	if assigned {
		return PrizegivingCompetitionPreflightState{}, ErrCompetitionPrizegivingAssignment
	}
	draft, err := view.tx.LoadCompetitionResultsDraft(
		ctx,
		eventID,
		competitionSessionID,
	)
	if err != nil {
		return PrizegivingCompetitionPreflightState{}, err
	}
	resolutionRequired, err := view.tx.transaction.CompetitionEntry.Query().
		Where(
			competitionentry.EventIDEQ(eventID),
			competitionentry.CompetitionSessionIDEQ(competitionSessionID),
			competitionentry.ResolutionRequiredEQ(true),
		).
		Exist(ctx)
	if err != nil {
		return PrizegivingCompetitionPreflightState{}, opaqueError(
			"load standalone Results required resolutions",
			err,
		)
	}
	return PrizegivingCompetitionPreflightState{
		Draft: draft, ResolutionRequired: resolutionRequired,
	}, nil
}

// LoadPrizegivingPlan returns one designated Prizegiving's current plan.
func (view ResultsReader) LoadPrizegivingPlan(
	ctx context.Context,
	eventID, ceremonySessionID int,
) (PrizegivingPlan, error) {
	if err := requireActor(ctx, "SQLite.LoadPrizegivingPlan"); err != nil {
		return PrizegivingPlan{}, err
	}

	found, err := view.s.client.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(eventID),
			prizegiving.CeremonySessionIDEQ(ceremonySessionID),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return PrizegivingPlan{}, ErrPrizegivingSession
	}
	if err != nil {
		return PrizegivingPlan{}, opaqueError("load Prizegiving plan", err)
	}
	return storedPrizegivingPlan(found), nil
}

// LoadPrizegivingPreview returns the exact immutable sources locked by Preflight.
func (view ResultsReader) LoadPrizegivingPreview(
	ctx context.Context,
	eventID, ceremonySessionID int,
) (PrizegivingPreviewState, error) {
	if err := requireActor(ctx, "SQLite.LoadPrizegivingPreview"); err != nil {
		return PrizegivingPreviewState{}, err
	}

	plan, err := view.LoadPrizegivingPlan(ctx, eventID, ceremonySessionID)
	if err != nil {
		return PrizegivingPreviewState{}, err
	}
	state := PrizegivingPreviewState{Plan: plan}
	if !plan.Locked {
		return state, nil
	}
	state.CompetitionResults = make(
		[]CompetitionResultsDraft,
		0,
		len(plan.Lock.CompetitionSources),
	)
	for _, source := range plan.Lock.CompetitionSources {
		draft, loadErr := loadCompetitionResultsDraftByID(
			ctx,
			view.s.client,
			source.DraftID,
		)
		if loadErr != nil {
			return PrizegivingPreviewState{}, loadErr
		}
		if draft.EventID != eventID ||
			draft.SessionID != source.SessionID ||
			draft.Revision != source.DraftRevision {
			return PrizegivingPreviewState{}, errors.New(
				"locked Competition Results source does not match Prizegiving",
			)
		}
		state.CompetitionResults = append(state.CompetitionResults, draft)
	}
	if plan.Lock.EventAwardsDraftRevision == 0 {
		return state, nil
	}
	awardsDraft, err := view.s.client.EventAwardsDraft.Query().
		Where(
			eventawardsdraft.EventIDEQ(eventID),
			eventawardsdraft.RevisionEQ(plan.Lock.EventAwardsDraftRevision),
		).
		Only(ctx)
	if err != nil {
		return PrizegivingPreviewState{}, opaqueError(
			"load locked Event Awards Draft",
			err,
		)
	}
	state.EventAwards = eventAwardsForPath(
		eventAwardsDraft(awardsDraft).Awards,
		AwardReleasePath{
			Kind: "Prizegiving", PrizegivingSessionID: ceremonySessionID,
		},
	)
	return state, nil
}

// LoadPrizegivingPlan returns the current plan inside a command transaction.
func (view ResultsTx) LoadPrizegivingPlan(
	ctx context.Context,
	eventID, ceremonySessionID int,
) (PrizegivingPlan, error) {
	if err := requireActor(ctx, "CommandTx.LoadPrizegivingPlan"); err != nil {
		return PrizegivingPlan{}, err
	}

	found, err := view.tx.transaction.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(eventID),
			prizegiving.CeremonySessionIDEQ(ceremonySessionID),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return PrizegivingPlan{}, ErrPrizegivingSession
	}
	if err != nil {
		return PrizegivingPlan{}, opaqueError("load Prizegiving plan", err)
	}
	return storedPrizegivingPlan(found), nil
}

// LoadPrizegivingPreflightState returns every source reviewed by Preflight.
func (view ResultsTx) LoadPrizegivingPreflightState(
	ctx context.Context,
	eventID, ceremonySessionID int,
) (PrizegivingPreflightState, error) {
	if err := requireActor(ctx, "CommandTx.LoadPrizegivingPreflightState"); err != nil {
		return PrizegivingPreflightState{}, err
	}

	plan, err := view.LoadPrizegivingPlan(ctx, eventID, ceremonySessionID)
	if err != nil {
		return PrizegivingPreflightState{}, err
	}
	ceremony, err := view.tx.transaction.Session.Get(ctx, ceremonySessionID)
	if err != nil {
		return PrizegivingPreflightState{}, ErrPrizegivingSession
	}
	version, err := ceremony.QueryPublishedVersions().
		Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).
		First(ctx)
	if err != nil || version.Type != sessionpublishedversion.TypeCeremony {
		return PrizegivingPreflightState{}, ErrPrizegivingSession
	}
	state := PrizegivingPreflightState{
		Plan: plan,
		Competitions: make(
			[]PrizegivingCompetitionPreflightState,
			0,
			len(plan.CompetitionSessionIDs),
		),
	}
	for _, competitionSessionID := range plan.CompetitionSessionIDs {
		draft, loadErr := view.tx.LoadCompetitionResultsDraft(
			ctx,
			eventID,
			competitionSessionID,
		)
		if loadErr != nil {
			return PrizegivingPreflightState{}, loadErr
		}
		resolutionRequired, resolutionErr := view.tx.transaction.CompetitionEntry.Query().
			Where(
				competitionentry.EventIDEQ(eventID),
				competitionentry.CompetitionSessionIDEQ(competitionSessionID),
				competitionentry.ResolutionRequiredEQ(true),
			).
			Exist(ctx)
		if resolutionErr != nil {
			return PrizegivingPreflightState{}, opaqueError(
				"load Prizegiving required resolutions",
				resolutionErr,
			)
		}
		state.Competitions = append(
			state.Competitions,
			PrizegivingCompetitionPreflightState{
				Draft: draft, ResolutionRequired: resolutionRequired,
			},
		)
	}
	eventAwards, err := view.LoadEventAwardsDraft(ctx, eventID)
	if err != nil {
		return PrizegivingPreflightState{}, err
	}
	path := AwardReleasePath{
		Kind: "Prizegiving", PrizegivingSessionID: ceremonySessionID,
	}
	state.EventAwards.DraftRevision = eventAwards.Revision
	state.EventAwards.Awards = eventAwardsForPath(eventAwards.Awards, path)
	for _, pathState := range eventAwards.PathStates {
		if pathState.ReleasePath == path {
			state.EventAwards.PathRevision = pathState.Revision
			state.EventAwards.Ready = pathState.Ready
			break
		}
	}
	return state, nil
}

// LoadPrizegivingDefaultOrderState loads explicit source state for the command layer.
func (view ResultsTx) LoadPrizegivingDefaultOrderState(
	ctx context.Context,
	eventID, ceremonySessionID int,
	competitionSessionIDs []int,
) (PrizegivingDefaultOrderState, error) {
	if err := requireActor(ctx, "CommandTx.LoadPrizegivingDefaultOrderState"); err != nil {
		return PrizegivingDefaultOrderState{}, err
	}

	state := PrizegivingDefaultOrderState{
		Competitions: make(
			[]PrizegivingCompetitionOrderState,
			0,
			len(competitionSessionIDs),
		),
	}
	for _, sessionID := range competitionSessionIDs {
		version, err := view.tx.transaction.SessionPublishedVersion.Query().
			Where(sessionpublishedversion.SessionIDEQ(sessionID)).
			Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).
			First(ctx)
		if err != nil {
			return PrizegivingDefaultOrderState{}, opaqueError(
				"load Competition order for Prizegiving",
				err,
			)
		}
		draft, err := view.tx.LoadCompetitionResultsDraft(
			ctx,
			eventID,
			sessionID,
		)
		if err != nil {
			return PrizegivingDefaultOrderState{}, err
		}
		state.Competitions = append(
			state.Competitions,
			PrizegivingCompetitionOrderState{
				SessionID: sessionID, PlannedStart: version.PlannedStart, Draft: draft,
			},
		)
	}
	eventAwards, err := view.LoadEventAwardsDraft(ctx, eventID)
	if err != nil {
		return PrizegivingDefaultOrderState{}, err
	}
	state.EventAwards = eventAwardsForPath(eventAwards.Awards, AwardReleasePath{
		Kind: "Prizegiving", PrizegivingSessionID: ceremonySessionID,
	})
	return state, nil
}

// SavePrizegivingPlan atomically replaces assignments and editable ordering.
func (view ResultsTx) SavePrizegivingPlan(
	ctx context.Context,
	params SavePrizegivingPlanParams,
) (PrizegivingPlan, error) {
	if err := requireActor(ctx, "CommandTx.SavePrizegivingPlan"); err != nil {
		return PrizegivingPlan{}, err
	}

	if params.ReleasePolicy == "" {
		params.ReleasePolicy = prizegivingvalue.ReleaseProgressiveOnReveal
	}
	found, err := view.tx.transaction.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(params.EventID),
			prizegiving.CeremonySessionIDEQ(params.CeremonySessionID),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return PrizegivingPlan{}, ErrPrizegivingSession
	}
	if err != nil {
		return PrizegivingPlan{}, opaqueError("load Prizegiving plan for update", err)
	}
	if found.Locked {
		return storedPrizegivingPlan(found), ErrPrizegivingLocked
	}
	if found.Revision != params.ExpectedRevision {
		return storedPrizegivingPlan(found), ErrPrizegivingPlanRevision
	}
	if assignmentErr := view.tx.validatePrizegivingCompetitionAssignments(
		ctx,
		found,
		params.CompetitionSessionIDs,
	); assignmentErr != nil {
		return PrizegivingPlan{}, assignmentErr
	}
	currentAssignments, err := view.tx.transaction.PrizegivingCompetition.Query().
		Where(prizegivingcompetition.PrizegivingIDEQ(found.ID)).
		All(ctx)
	if err != nil {
		return PrizegivingPlan{}, opaqueError("load Prizegiving Competition assignments", err)
	}
	for _, assignment := range currentAssignments {
		if err = view.tx.transaction.PrizegivingCompetition.DeleteOne(assignment).
			Exec(ctx); err != nil {
			return PrizegivingPlan{}, opaqueError("replace Prizegiving Competition assignments", err)
		}
	}
	if len(params.CompetitionSessionIDs) != 0 {
		builders := make([]*ent.PrizegivingCompetitionCreate, 0, len(params.CompetitionSessionIDs))
		for _, competitionSessionID := range params.CompetitionSessionIDs {
			builders = append(builders, view.tx.transaction.PrizegivingCompetition.Create().
				SetEventID(params.EventID).
				SetPrizegivingID(found.ID).
				SetCompetitionSessionID(competitionSessionID))
		}
		if _, err = view.tx.transaction.PrizegivingCompetition.CreateBulk(builders...).
			Save(ctx); err != nil {
			if ent.IsConstraintError(err) {
				return PrizegivingPlan{}, ErrCompetitionPrizegivingAssignment
			}
			return PrizegivingPlan{}, opaqueError("assign Prizegiving Competitions", err)
		}
	}
	updated, err := view.tx.transaction.Prizegiving.UpdateOne(found).
		Where(
			prizegiving.RevisionEQ(params.ExpectedRevision),
			prizegiving.LockedEQ(false),
		).
		SetRevision(params.ExpectedRevision + 1).
		SetCompetitionSessionIds(slices.Clone(params.CompetitionSessionIDs)).
		SetSequence(prizegivingItemValues(params.Sequence)).
		SetPublicationOrder(prizegivingItemRefValues(params.PublicationOrder)).
		SetReleasePolicy(prizegiving.ReleasePolicy(params.ReleasePolicy)).
		SetResultsTextTemplate(prizegivingTemplateValue(params.Template)).
		Save(ctx)
	if ent.IsNotFound(err) {
		return PrizegivingPlan{}, ErrPrizegivingPlanRevision
	}
	if err != nil {
		return PrizegivingPlan{}, opaqueError("save Prizegiving plan", err)
	}
	return storedPrizegivingPlan(updated), nil
}

func (transaction *CommandTx) validatePrizegivingCompetitionAssignments(
	ctx context.Context,
	found *ent.Prizegiving,
	competitionSessionIDs []int,
) error {
	seen := make(map[int]struct{}, len(competitionSessionIDs))
	for _, competitionSessionID := range competitionSessionIDs {
		if competitionSessionID <= 0 {
			return ErrCompetitionPrizegivingAssignment
		}
		if _, duplicate := seen[competitionSessionID]; duplicate {
			return ErrCompetitionPrizegivingAssignment
		}
		seen[competitionSessionID] = struct{}{}
	}
	if len(competitionSessionIDs) == 0 {
		return nil
	}
	assignedElsewhere, err := transaction.transaction.PrizegivingCompetition.Query().
		Where(
			prizegivingcompetition.CompetitionSessionIDIn(competitionSessionIDs...),
			prizegivingcompetition.PrizegivingIDNEQ(found.ID),
		).
		Exist(ctx)
	if err != nil {
		return opaqueError("check Competition Prizegiving assignment", err)
	}
	if assignedElsewhere {
		return ErrCompetitionPrizegivingAssignment
	}
	publishedStandalone, err := transaction.transaction.ResultsPublication.Query().
		Where(
			resultspublication.EventIDEQ(found.EventID),
			resultspublication.ScopeEQ(resultspublication.ScopeStandalone),
			resultspublication.ScopeSessionIDIn(competitionSessionIDs...),
		).
		Exist(ctx)
	if err != nil {
		return opaqueError("check standalone Results Publication", err)
	}
	if publishedStandalone {
		return ErrCompetitionPrizegivingAssignment
	}
	competitions, err := transaction.transaction.Session.Query().
		Where(
			session.EventIDEQ(found.EventID),
			session.IDIn(competitionSessionIDs...),
		).
		All(ctx)
	if err != nil {
		return opaqueError("load Prizegiving Competitions", err)
	}
	if len(competitions) != len(competitionSessionIDs) {
		return ErrCompetitionPrizegivingAssignment
	}
	for _, competition := range competitions {
		version, versionErr := competition.QueryPublishedVersions().
			Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).
			First(ctx)
		if versionErr != nil || version.Type != sessionpublishedversion.TypeCompetition {
			return ErrCompetitionPrizegivingAssignment
		}
	}
	return nil
}

// LockPrizegivingPlan freezes one exact successful Preflight snapshot. A
// Locked Ceremony can drive a Program Channel, so the lock changes routing.
// The Reveal coverage reconcile uses writerAt, the clock that the writer
// reads inside the transaction.
func (view ResultsTx) LockPrizegivingPlan(
	ctx context.Context,
	eventID, ceremonySessionID, expectedRevision int,
	lock PrizegivingPreflightLock,
	lockedByAccountID int,
	lockedAt, writerAt time.Time,
) (PrizegivingPlan, error) {
	if err := requireActor(ctx, "CommandTx.LockPrizegivingPlan"); err != nil {
		return PrizegivingPlan{}, err
	}

	found, err := view.tx.transaction.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(eventID),
			prizegiving.CeremonySessionIDEQ(ceremonySessionID),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return PrizegivingPlan{}, ErrPrizegivingSession
	}
	if err != nil {
		return PrizegivingPlan{}, opaqueError("load Prizegiving plan for lock", err)
	}
	if found.Locked {
		return storedPrizegivingPlan(found), ErrPrizegivingLocked
	}
	if found.Revision != expectedRevision {
		return storedPrizegivingPlan(found), ErrPrizegivingPlanRevision
	}
	updated, err := view.tx.transaction.Prizegiving.UpdateOne(found).
		Where(
			prizegiving.RevisionEQ(expectedRevision),
			prizegiving.LockedEQ(false),
		).
		SetLocked(true).
		SetPreflightLock(prizegivingLockValue(lock)).
		SetLockedByAccountID(lockedByAccountID).
		SetLockedAt(lockedAt).
		Save(ctx)
	if ent.IsNotFound(err) {
		return PrizegivingPlan{}, ErrPrizegivingPlanRevision
	}
	if err != nil {
		return PrizegivingPlan{}, opaqueError("lock Prizegiving plan", err)
	}
	if pauseErr := view.tx.reconcilePrizegivingRevealPauses(ctx, eventID, writerAt); pauseErr != nil {
		return PrizegivingPlan{}, pauseErr
	}
	return storedPrizegivingPlan(updated), nil
}

func storedPrizegivingPlan(found *ent.Prizegiving) PrizegivingPlan {
	result := PrizegivingPlan{
		ID: found.ID, EventID: found.EventID,
		CeremonySessionID: found.CeremonySessionID, Revision: found.Revision,
		CompetitionSessionIDs: slices.Clone(found.CompetitionSessionIds),
		Sequence:              prizegivingItems(found.Sequence),
		PublicationOrder:      prizegivingItemRefs(found.PublicationOrder),
		ReleasePolicy:         prizegivingvalue.ReleasePolicy(found.ReleasePolicy),
		Template:              prizegivingTemplate(found.ResultsTextTemplate),
		Locked:                found.Locked,
		Lock:                  prizegivingLock(found.PreflightLock),
		CreatedByAccountID:    found.CreatedByAccountID,
		CreatedAt:             found.CreatedAt,
	}
	if found.LockedByAccountID != nil {
		result.LockedByAccountID = *found.LockedByAccountID
	}
	if found.LockedAt != nil {
		result.LockedAt = *found.LockedAt
	}
	return result
}

func prizegivingItemRefValue(value PrizegivingResultItemRef) prizegivingvalue.ItemRef {
	return prizegivingvalue.ItemRef{
		Kind: value.Kind, CompetitionSessionID: value.CompetitionSessionID,
		AwardKey: value.AwardKey, DisplayOrder: value.DisplayOrder,
	}
}

func prizegivingItemRefValues(values []PrizegivingResultItemRef) []prizegivingvalue.ItemRef {
	result := make([]prizegivingvalue.ItemRef, 0, len(values))
	for _, value := range values {
		result = append(result, prizegivingItemRefValue(value))
	}
	return result
}

func prizegivingItemRefs(values []prizegivingvalue.ItemRef) []PrizegivingResultItemRef {
	result := make([]PrizegivingResultItemRef, 0, len(values))
	for _, value := range values {
		result = append(result, PrizegivingResultItemRef{
			Kind: value.Kind, CompetitionSessionID: value.CompetitionSessionID,
			AwardKey: value.AwardKey, DisplayOrder: value.DisplayOrder,
		})
	}
	return result
}

func prizegivingItemValues(values []PrizegivingResultItem) []prizegivingvalue.Item {
	result := make([]prizegivingvalue.Item, 0, len(values))
	for _, value := range values {
		result = append(result, prizegivingvalue.Item{
			ItemRef: prizegivingItemRefValue(PrizegivingResultItemRef{
				Kind: value.Kind, CompetitionSessionID: value.CompetitionSessionID,
				AwardKey: value.AwardKey, DisplayOrder: value.DisplayOrder,
			}),
			RevealMethod: value.RevealMethod,
		})
	}
	return result
}

func prizegivingItems(values []prizegivingvalue.Item) []PrizegivingResultItem {
	result := make([]PrizegivingResultItem, 0, len(values))
	for _, value := range values {
		result = append(result, PrizegivingResultItem{
			Kind: value.Kind, CompetitionSessionID: value.CompetitionSessionID,
			AwardKey: value.AwardKey, DisplayOrder: value.DisplayOrder,
			RevealMethod: value.RevealMethod,
		})
	}
	return result
}

func prizegivingTemplateValue(
	value PrizegivingResultsTextTemplate,
) prizegivingvalue.Template {
	return prizegivingvalue.Template{Revision: value.Revision, Source: value.Source}
}

func prizegivingTemplate(
	value prizegivingvalue.Template,
) PrizegivingResultsTextTemplate {
	return PrizegivingResultsTextTemplate{Revision: value.Revision, Source: value.Source}
}

func prizegivingLockValue(value PrizegivingPreflightLock) prizegivingvalue.Lock {
	result := prizegivingvalue.Lock{
		PlanRevision:             value.PlanRevision,
		ReleasePolicy:            value.ReleasePolicy,
		EventAwardsDraftRevision: value.EventAwardsDraftRevision,
		EventAwardsPathRevision:  value.EventAwardsPathRevision,
		PublicationOrder:         prizegivingItemRefValues(value.PublicationOrder),
		Template:                 prizegivingTemplateValue(value.Template),
		RenderSource:             slices.Clone(value.RenderSource),
	}
	for _, source := range value.CompetitionSources {
		result.CompetitionSources = append(
			result.CompetitionSources,
			prizegivingvalue.CompetitionLock{
				SessionID: source.SessionID, DraftID: source.DraftID,
				DraftRevision: source.DraftRevision, Disposition: source.Disposition,
			},
		)
	}
	for _, item := range value.Sequence {
		result.Sequence = append(result.Sequence, prizegivingvalue.LockedItem{
			Item:       prizegivingItemValues([]PrizegivingResultItem{item.PrizegivingResultItem})[0],
			RevealSeed: item.RevealSeed,
		})
	}
	return result
}

func prizegivingLock(value prizegivingvalue.Lock) PrizegivingPreflightLock {
	result := PrizegivingPreflightLock{
		PlanRevision:             value.PlanRevision,
		ReleasePolicy:            value.ReleasePolicy,
		EventAwardsDraftRevision: value.EventAwardsDraftRevision,
		EventAwardsPathRevision:  value.EventAwardsPathRevision,
		PublicationOrder:         prizegivingItemRefs(value.PublicationOrder),
		Template:                 prizegivingTemplate(value.Template),
		RenderSource:             slices.Clone(value.RenderSource),
	}
	for _, source := range value.CompetitionSources {
		result.CompetitionSources = append(
			result.CompetitionSources,
			PrizegivingCompetitionLock{
				SessionID: source.SessionID, DraftID: source.DraftID,
				DraftRevision: source.DraftRevision, Disposition: source.Disposition,
			},
		)
	}
	for _, item := range value.Sequence {
		result.Sequence = append(result.Sequence, PrizegivingLockedResultItem{
			PrizegivingResultItem: prizegivingItems(
				[]prizegivingvalue.Item{item.Item},
			)[0],
			RevealSeed: item.RevealSeed,
		})
	}
	return result
}
