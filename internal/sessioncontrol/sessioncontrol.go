// Package sessioncontrol owns durable Session progression commands.
package sessioncontrol

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/sessionrules"
	"github.com/dotwaffle/beamers/internal/sessiontarget"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/timingripple"
)

var (
	// ErrOperatorRequired means the actor lacks baseline live-control authority.
	ErrOperatorRequired = errors.New("operator authority required")
	// ErrProducerRequired means the actor lacks Producer authority.
	ErrProducerRequired = errors.New("producer authority required")
	// ErrSessionNotFound means the target is not a Published Session in the Event.
	ErrSessionNotFound = store.ErrSessionNotFound
	// ErrLiveStateRevisionConflict means the command observed stale Session state.
	ErrLiveStateRevisionConflict = store.ErrLiveStateRevisionConflict
	// ErrSessionLifecycleTransition means the command is invalid for the current lifecycle.
	ErrSessionLifecycleTransition = store.ErrSessionLifecycleTransition
	// ErrEventNotActive means a live command targeted an inactive Event.
	ErrEventNotActive = store.ErrEventNotActive
	// ErrSessionScopeRequired means an Operator lacks one or more Session Lanes.
	ErrSessionScopeRequired = store.ErrSessionScopeRequired
	// ErrCompetitionPreflightBlocked means configured Entry readiness rules failed.
	ErrCompetitionPreflightBlocked = store.ErrCompetitionPreflightBlocked
	// ErrDeferredEntriesConfirmation means Ending requires warned confirmation.
	ErrDeferredEntriesConfirmation = store.ErrDeferredEntriesConfirmation
	// ErrDeferredEntriesPreviewStale means deferred Entries changed after preflight.
	ErrDeferredEntriesPreviewStale = store.ErrDeferredEntriesPreviewStale
	// ErrPrizegivingResultsUnresolved means Results still block Ceremony End.
	ErrPrizegivingResultsUnresolved = store.ErrPrizegivingResultsUnresolved
	// ErrCommandConflict means a Command ID was reused for different work.
	ErrCommandConflict = store.ErrCommandConflict
	// ErrTimedRevealSettlement means the host could not publish completed
	// timed Results before a Ceremony End. No receipt records the End.
	ErrTimedRevealSettlement = results.ErrTimedRevealSettlement
	// ErrLiveDetailConfirmation means a correction was not explicitly confirmed.
	ErrLiveDetailConfirmation = errors.New("live detail correction requires confirmation")
	// ErrLiveDetailFields means a correction selected unsupported or invalid detail fields.
	ErrLiveDetailFields = errors.New("invalid Live Detail Correction fields")
	// ErrCancelConfirmation means cancellation lacked explicit confirmation.
	ErrCancelConfirmation = errors.New("Cancel Session requires confirmation")
	// ErrCancellationText means cancellation text exceeds its supported bound.
	ErrCancellationText = errors.New("invalid Session cancellation text")
	// ErrTargetPreviewStale means live timing changed after the Operator's preview.
	ErrTargetPreviewStale = store.ErrTargetPreviewStale
	// ErrTargetConfirmation means the Operator did not explicitly confirm the preview.
	ErrTargetConfirmation = store.ErrTargetConfirmation
	// ErrHardBoundaryConfirmation means a Hard Boundary override was not explicitly confirmed.
	ErrHardBoundaryConfirmation = store.ErrHardBoundaryConfirmation
	// ErrPullForwardPreviewStale means timing changed after the Operator's preview.
	ErrPullForwardPreviewStale = store.ErrPullForwardPreviewStale
	// ErrPullForwardConfirmation means Pull Forward lacked explicit confirmation.
	ErrPullForwardConfirmation = store.ErrPullForwardConfirmation
	// ErrReinstatePreviewStale means placement changed after preview.
	ErrReinstatePreviewStale = store.ErrReinstatePreviewStale
	// ErrReinstateConfirmation means reinstatement lacked explicit confirmation.
	ErrReinstateConfirmation = store.ErrReinstateConfirmation
	// ErrReinstatePlacement means the proposed Lane, Location, or time is invalid.
	ErrReinstatePlacement = store.ErrReinstatePlacement
	// ErrPresetNotConfigured means a preset is not part of the Event configuration.
	ErrPresetNotConfigured = sessiontarget.ErrPresetNotConfigured
	// ErrTargetBeforeNow directs the Operator to End Now instead.
	ErrTargetBeforeNow = sessiontarget.ErrTargetBeforeNow
	// ErrNoCountdownTarget means the Session uses Manual End.
	ErrNoCountdownTarget = sessiontarget.ErrNoCountdownTarget
	// ErrAdjustmentDuration means the Target adjustment is out of range.
	ErrAdjustmentDuration = sessiontarget.ErrAdjustmentDuration
)

// StartInput is one exact Start Session command.
type StartInput struct {
	EventID                   int    `json:"event_id"`
	SessionID                 int    `json:"session_id"`
	CommandID                 string `json:"command_id"`
	ExpectedLiveStateRevision int    `json:"expected_live_state_revision"`
}

// EndInput is one exact End Session command.
type EndInput struct {
	EventID                    int    `json:"event_id"`
	SessionID                  int    `json:"session_id"`
	CommandID                  string `json:"command_id"`
	ExpectedLiveStateRevision  int    `json:"expected_live_state_revision"`
	ConfirmedDeferredEntries   bool   `json:"confirmed_deferred_entries"`
	DeferredEntriesFingerprint string `json:"deferred_entries_fingerprint,omitempty"`
}

// CancelInput is one exact confirmed Cancel Session command.
type CancelInput struct {
	EventID                   int    `json:"event_id"`
	SessionID                 int    `json:"session_id"`
	CommandID                 string `json:"command_id"`
	ExpectedLiveStateRevision int    `json:"expected_live_state_revision"`
	Confirmed                 bool   `json:"confirmed"`
	PublicCancellationMessage string `json:"public_cancellation_message,omitempty"`
	CrewNotes                 string `json:"crew_notes,omitempty"`
}

// TargetAdjustment is one preset or custom signed target change.
type TargetAdjustment struct {
	Duration time.Duration `json:"duration"`
	Preset   bool          `json:"preset"`
}

// PreviewAdjustTargetInput requests a read-only downstream impact decision.
type PreviewAdjustTargetInput struct {
	EventID    int
	SessionID  int
	Adjustment TargetAdjustment
}

// AdjustTargetInput confirms one exact preview.
type AdjustTargetInput struct {
	EventID                   int              `json:"event_id"`
	SessionID                 int              `json:"session_id"`
	CommandID                 string           `json:"command_id"`
	ExpectedLiveStateRevision int              `json:"expected_live_state_revision"`
	Adjustment                TargetAdjustment `json:"adjustment"`
	PreviewFingerprint        string           `json:"preview_fingerprint"`
	Confirmed                 bool             `json:"confirmed"`
	HardBoundaryConfirmed     bool             `json:"hard_boundary_confirmed"`
}

// TargetEffect is one downstream overlap exposed before confirmation.
type TargetEffect struct {
	SessionID             int
	CurrentForecastStart  time.Time
	CurrentForecastEnd    time.Time
	ProposedForecastStart time.Time
	ProposedForecastEnd   time.Time
	CurrentOverlap        time.Duration
	ProposedOverlap       time.Duration
}

// TargetPreview is the complete current Adjust Target decision.
type TargetPreview struct {
	CurrentTarget                    time.Time
	ProposedTarget                   time.Time
	Adjustment                       time.Duration
	Effects                          []TargetEffect
	RequiresHardBoundaryConfirmation bool
	Fingerprint                      string
	ConfiguredPresets                []time.Duration
}

// TargetAdjustmentResult is one committed Forecast target.
type TargetAdjustmentResult struct {
	State       State
	ForecastEnd time.Time
	Adjustment  time.Duration
	AdjustedAt  time.Time
	Changes     []ForecastChange
}

// ForecastChange is one committed Session Forecast interval.
type ForecastChange struct {
	SessionID     int
	ForecastStart time.Time
	ForecastEnd   time.Time
}

// PreviewPullForwardInput requests a read-only early-finish recalculation.
type PreviewPullForwardInput struct {
	EventID   int
	SessionID int
}

// PullForwardInput confirms one exact early-finish preview.
type PullForwardInput struct {
	EventID                   int    `json:"event_id"`
	SessionID                 int    `json:"session_id"`
	CommandID                 string `json:"command_id"`
	ExpectedLiveStateRevision int    `json:"expected_live_state_revision"`
	PreviewFingerprint        string `json:"preview_fingerprint"`
	Confirmed                 bool   `json:"confirmed"`
}

// PullForwardPreview is the complete current early-finish decision.
type PullForwardPreview struct {
	Effects     []TargetEffect
	Changes     []ForecastChange
	Fingerprint string
}

// PullForwardResult is one committed early-finish recalculation.
type PullForwardResult struct {
	State   State
	Changes []ForecastChange
}

// PreviewReinstateInput requests one read-only Placement Preview.
type PreviewReinstateInput struct {
	EventID       int
	SessionID     int
	ForecastStart time.Time
	LaneIDs       []int
	LocationIDs   []int
}

// ReinstateInput confirms one exact Placement Preview.
type ReinstateInput struct {
	EventID                   int       `json:"event_id"`
	SessionID                 int       `json:"session_id"`
	CommandID                 string    `json:"command_id"`
	ExpectedLiveStateRevision int       `json:"expected_live_state_revision"`
	ForecastStart             time.Time `json:"forecast_start"`
	LaneIDs                   []int     `json:"lane_ids"`
	LocationIDs               []int     `json:"location_ids"`
	PreviewFingerprint        string    `json:"preview_fingerprint"`
	Confirmed                 bool      `json:"confirmed"`
	HardBoundaryConfirmed     bool      `json:"hard_boundary_confirmed"`
}

// ReinstatePreview is the complete current placement decision.
type ReinstatePreview struct {
	Effects                          []TargetEffect
	Changes                          []ForecastChange
	CurrentLaneIDs                   []int
	ProposedLaneIDs                  []int
	CurrentLocationIDs               []int
	ProposedLocationIDs              []int
	RequiresHardBoundaryConfirmation bool
	Fingerprint                      string
}

// ReinstateResult is one committed Session placement.
type ReinstateResult struct {
	State                 State
	Changes               []ForecastChange
	PreviousForecastStart time.Time
}

// CorrectLiveDetailsInput is one confirmed descriptive correction.
type CorrectLiveDetailsInput struct {
	EventID                   int      `json:"event_id"`
	SessionID                 int      `json:"session_id"`
	CommandID                 string   `json:"command_id"`
	ExpectedLiveStateRevision int      `json:"expected_live_state_revision"`
	Confirmed                 bool     `json:"confirmed"`
	Title                     string   `json:"title,omitempty"`
	Speaker                   string   `json:"speaker,omitempty"`
	PublicDetails             string   `json:"public_details,omitempty"`
	UpdateFields              []string `json:"update_fields"`
}

// Details are the correctable public facts for one Session.
type Details struct {
	Title         string
	Speaker       string
	PublicDetails string
}

// Correction is one committed Live Detail Correction.
type Correction struct {
	State       State
	AmendmentID int
	Details     Details
}

// Amendment is immutable correction evidence for one Run.
type Amendment struct {
	ID            int
	Details       Details
	ChangedFields []string
	CreatedAt     time.Time
}

// RunSnapshot is the immutable Published execution context captured at Start.
type RunSnapshot struct {
	PublishedRevision      int
	Title                  string
	Speaker                string
	Type                   string
	PublicDetails          string
	PlannedStart           time.Time
	PlannedEnd             time.Time
	TimingPolicy           string
	MinimumDurationSeconds int
	StartBoundary          string
	EndBoundary            string
	LaneIDs                []int
	LocationIDs            []int
	TrackIDs               []int
	LockedEntryOrderIDs    []int
}

// RunHistory exposes one immutable Run Snapshot with later amendments.
type RunHistory struct {
	ID          int
	ActualStart time.Time
	ActualEnd   *time.Time
	// TargetAdjustedAt is the time of the latest Target adjustment. It is
	// zero when no adjustment is recorded.
	TargetAdjustedAt time.Time
	Snapshot         RunSnapshot
	Outcome          string
	Amendments       []Amendment
}

// CancellationHistory exposes immutable cancellation evidence to crew.
type CancellationHistory struct {
	ID                        int
	SessionRunID              *int
	PublicCancellationMessage string
	CrewNotes                 string
	ForecastStart             time.Time
	CanceledAt                time.Time
}

// HistoryResult contains complete Run and cancellation history.
type HistoryResult struct {
	Runs          []RunHistory
	Cancellations []CancellationHistory
}

// State is one committed Session lifecycle state.
type State struct {
	SessionID         int
	SessionRunID      int
	Lifecycle         string
	LiveStateRevision int
	ActualStart       time.Time
	ActualEnd         *time.Time
}

// RevisionConflictError returns the current Session state with a stale-command rejection.
type RevisionConflictError struct {
	Current State
}

// Error implements error.
func (err *RevisionConflictError) Error() string {
	return ErrLiveStateRevisionConflict.Error()
}

// Unwrap preserves stable stale-command classification.
func (err *RevisionConflictError) Unwrap() error {
	return ErrLiveStateRevisionConflict
}

// Service owns Session progression command lifecycle.
type Service struct {
	storage        *store.SQLite
	publications   *results.Service
	now            func() time.Time
	notifyDisplays func()
	notifySchedule func()
}

// New creates a Session control service with explicit persistence and clock dependencies.
func New(
	storage *store.SQLite,
	publications *results.Service,
	now func() time.Time,
	notifyDisplays func(),
	notifySchedule func(),
) (*Service, error) {
	if storage == nil {
		return nil, errors.New("session control storage is required")
	}
	if publications == nil {
		return nil, errors.New("results publication service is required")
	}
	if now == nil {
		return nil, errors.New("session control clock is required")
	}
	return &Service{
		storage: storage, publications: publications, now: now,
		notifyDisplays: notifyDisplays, notifySchedule: notifySchedule,
	}, nil
}

// Start creates one immutable Run and advances a Scheduled Session to Live.
func (service *Service) Start(
	ctx context.Context,
	actor auth.Account,
	input StartInput,
) (State, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return State{}, err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return State{}, errors.New("encode Start Session command")
	}
	return service.execute(
		ctx, actor,
		sessionCommand{EventID: input.EventID, SessionID: input.SessionID, CommandID: input.CommandID,
			Action: "StartSession", Payload: string(payload)},
		func(transaction *store.CommandTx, now time.Time) (store.LiveSessionState, error) {
			// The Actual Start is the arrival. The Reveal coverage
			// reconcile uses the clock that Apply reads after the writer is
			// held.
			return transaction.Sessions().StartSession(
				actor.Context(ctx), input.EventID, input.SessionID, input.ExpectedLiveStateRevision,
				now, service.now().UTC(),
			)
		},
	)
}

// End records Actual End without moving later Sessions.
func (service *Service) End(
	ctx context.Context,
	actor auth.Account,
	input EndInput,
) (State, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return State{}, err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return State{}, errors.New("encode End Session command")
	}
	// Each attempt is the same command: the identity time is the arrival.
	end := sessionCommand{
		EventID: input.EventID, SessionID: input.SessionID, CommandID: input.CommandID,
		Action: "EndSession", Payload: string(payload),
		ArrivedAt: service.now().UTC(), clockInApply: true,
	}
	return results.SettleDue(ctx, service.publications, results.SettleRequest{
		EventID: input.EventID, SessionID: input.SessionID,
		Caller: results.CallerEnd, CommandID: input.CommandID,
	}, func(bool) (State, error) {
		return service.execute(ctx, actor, end, func(
			transaction *store.CommandTx,
			now time.Time,
		) (store.LiveSessionState, error) {
			return service.endTransition(ctx, actor, input, transaction, now)
		})
	})
}

// endTransition ends one Session at the writer clock. Before it writes, the
// host publishes each Result that completed by time.
func (service *Service) endTransition(
	ctx context.Context,
	actor auth.Account,
	input EndInput,
	transaction *store.CommandTx,
	now time.Time,
) (store.LiveSessionState, error) {
	if dueErr := service.publications.RequireTimedRevealsSettled(
		actor.Context(ctx), transaction, input.EventID, input.SessionID, now, results.InspectionReturn,
	); dueErr != nil {
		return store.LiveSessionState{}, dueErr
	}
	ended, endErr := transaction.Sessions().EndSession(
		actor.Context(ctx),
		input.EventID,
		input.SessionID,
		input.ExpectedLiveStateRevision,
		input.ConfirmedDeferredEntries,
		input.DeferredEntriesFingerprint,
		now,
	)
	if endErr != nil {
		return ended, endErr
	}
	_, _, publicationErr := service.publications.CompletePrizegivingPublication(
		actor.Context(ctx),
		actor,
		transaction,
		results.CompletePrizegivingPublicationInput{
			EventID: input.EventID, CeremonySessionID: input.SessionID, Now: now,
		},
	)
	if publicationErr != nil {
		return store.LiveSessionState{}, publicationErr
	}
	return ended, nil
}

// Cancel immediately cancels a Scheduled or Live Session.
func (service *Service) Cancel(
	ctx context.Context,
	actor auth.Account,
	input CancelInput,
) (State, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return State{}, err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return State{}, errors.New("encode Cancel Session command")
	}
	// Each attempt is the same command: the identity time is the arrival.
	arrivedAt := service.now().UTC()
	return results.SettleDue(ctx, service.publications, results.SettleRequest{
		EventID: input.EventID, SessionID: input.SessionID,
		Caller: results.CallerCancel, CommandID: input.CommandID,
		Final: true, Reserve: cancelSettlementReserve, MinimumPass: cancelMinimumPass,
	}, func(final bool) (State, error) {
		// loss is the set of completed Results that the final attempt
		// leaves unpublished. Only a committed Cancel reports it.
		var loss cancelLoss
		cancel := sessionCommand{
			EventID: input.EventID, SessionID: input.SessionID,
			CommandID: input.CommandID, Action: "CancelSession", Payload: string(payload),
			ArrivedAt: arrivedAt, clockInApply: true,
		}
		if final {
			cancel.applied = func() {
				service.publications.RecordCancelLoss(
					ctx, input.EventID, input.SessionID, input.CommandID, loss.items, loss.known,
				)
			}
		}
		return service.execute(ctx, actor, cancel, func(
			transaction *store.CommandTx,
			now time.Time,
		) (store.LiveSessionState, error) {
			return service.cancelTransition(ctx, actor, cancelAttempt{
				input: input, transaction: transaction, now: now, final: final, loss: &loss,
			})
		})
	})
}

const (
	// cancelSettlementReserve is the time before the request deadline that
	// Cancel keeps for its final attempt.
	cancelSettlementReserve = 3 * time.Second
	// cancelMinimumPass is the least time that Cancel gives one host pass.
	cancelMinimumPass = time.Second
)

// cancelLoss is the set of completed Results that a final Cancel attempt
// found unpublished. known is false when the attempt could not inspect
// them.
type cancelLoss struct {
	items []results.ResultItemRef
	known bool
}

// cancelAttempt is the context of one Cancel attempt.
type cancelAttempt struct {
	input       CancelInput
	transaction *store.CommandTx
	now         time.Time
	final       bool
	loss        *cancelLoss
}

// cancelTransition cancels one Session at the writer clock. A first attempt
// refuses, unrecorded, when the host must publish completed Results first.
// The final attempt cancels and keeps what is left unpublished.
func (service *Service) cancelTransition(
	ctx context.Context,
	actor auth.Account,
	attempt cancelAttempt,
) (store.LiveSessionState, error) {
	input := attempt.input
	if !input.Confirmed {
		return store.LiveSessionState{}, ErrCancelConfirmation
	}
	if utf8.RuneCountInString(input.PublicCancellationMessage) > 10000 ||
		utf8.RuneCountInString(input.CrewNotes) > 10000 {
		return store.LiveSessionState{}, ErrCancellationText
	}
	if attempt.final {
		due, dueErr := service.publications.TimedRevealsDue(
			actor.Context(ctx), attempt.transaction, input.EventID, input.SessionID, attempt.now,
		)
		*attempt.loss = cancelLoss{items: due, known: dueErr == nil}
	} else if dueErr := service.publications.RequireTimedRevealsSettled(
		actor.Context(ctx), attempt.transaction,
		input.EventID, input.SessionID, attempt.now, results.InspectionFallback,
	); dueErr != nil {
		return store.LiveSessionState{}, dueErr
	}
	return attempt.transaction.Sessions().CancelSession(actor.Context(ctx), store.CancelSessionParams{
		EventID: input.EventID, SessionID: input.SessionID,
		ExpectedLiveStateRevision: input.ExpectedLiveStateRevision,
		PublicMessage:             input.PublicCancellationMessage,
		CrewNotes:                 input.CrewNotes,
		Now:                       attempt.now,
	})
}

// PreviewAdjustTarget returns all effects without mutating live state.
func (service *Service) PreviewAdjustTarget(
	ctx context.Context,
	actor auth.Account,
	input PreviewAdjustTargetInput,
) (TargetPreview, error) {
	if !authz.Holds(actor.Identity(), input.EventID, authz.OperateSession) {
		return TargetPreview{}, ErrOperatorRequired
	}
	found, err := service.storage.Sessions().PreviewSessionTarget(
		actor.Context(ctx), input.EventID, input.SessionID,
		sessiontarget.Adjustment{
			Duration: input.Adjustment.Duration,
			Preset:   input.Adjustment.Preset,
		},
		service.now().UTC(),
	)
	if err != nil {
		return TargetPreview{}, err
	}
	return targetPreview(found), nil
}

// AdjustTarget revalidates and atomically commits a previewed Forecast target.
func (service *Service) AdjustTarget(
	ctx context.Context,
	actor auth.Account,
	input AdjustTargetInput,
) (TargetAdjustmentResult, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return TargetAdjustmentResult{}, err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return TargetAdjustmentResult{}, errors.New("encode Adjust Target command")
	}
	identity := store.CommandIdentity{
		ActorAccountID: actor.ID, CommandID: input.CommandID,
		PayloadHash: command.PayloadHash(string(payload)), Action: "AdjustTarget",
		TargetType: "Session", TargetID: strconv.Itoa(input.SessionID), Now: service.now().UTC(),
	}
	ctx = actor.Context(ctx)
	return command.Execute(ctx, command.Plan[TargetAdjustmentResult]{
		Storage: service.storage, Identity: identity, Notify: service.notifyLive,
		Authorization: command.Authorization{
			EventID: input.EventID,
			LoadFacts: func(ctx context.Context, transaction *store.CommandTx) (authz.Facts, error) {
				return transaction.Sessions().AdjustSessionTargetLaneScope(
					ctx, input.EventID, input.SessionID,
					sessiontarget.Adjustment{
						Duration: input.Adjustment.Duration,
						Preset:   input.Adjustment.Preset,
					},
					identity.Now,
				)
			},
			Refusals: sessionAuthorizationRejections,
		},
		Replay: func(outcome string) (TargetAdjustmentResult, error) {
			var stored store.SessionTargetAdjustment
			if decodeErr := store.DecodeCommandReceipt(outcome, &stored); decodeErr != nil {
				return TargetAdjustmentResult{}, restoreTimingRejection(
					decodeErr, "adjust target unavailable",
				)
			}
			return targetAdjustmentResult(stored), nil
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[TargetAdjustmentResult], error) {
			stored, adjustErr := transaction.Sessions().AdjustSessionTarget(
				actor.Context(ctx),
				store.AdjustSessionTargetParams{
					EventID: input.EventID, SessionID: input.SessionID,
					ExpectedRevision: input.ExpectedLiveStateRevision,
					Adjustment: sessiontarget.Adjustment{
						Duration: input.Adjustment.Duration,
						Preset:   input.Adjustment.Preset,
					},
					PreviewFingerprint: input.PreviewFingerprint,
					Confirmed:          input.Confirmed, HardBoundaryConfirmed: input.HardBoundaryConfirmed,
					Now: identity.Now,
				},
			)
			if adjustErr != nil {
				code, rejected := timingRejectionCode(adjustErr)
				if !rejected {
					return command.Execution[TargetAdjustmentResult]{}, adjustErr
				}
				current := targetAdjustmentResult(stored)
				return timingCommandRejection(
					current, current.State, stored.State, code, adjustErr,
				)
			}
			encoded, encodeErr := json.Marshal(stored)
			if encodeErr != nil {
				return command.Execution[TargetAdjustmentResult]{}, errors.New("encode Adjust Target outcome")
			}
			return command.Success(targetAdjustmentResult(stored), string(encoded)), nil
		},
	})
}

// PreviewPullForward returns eligible later Soft-Boundary movement without mutation.
func (service *Service) PreviewPullForward(
	ctx context.Context,
	actor auth.Account,
	input PreviewPullForwardInput,
) (PullForwardPreview, error) {
	if !authz.Holds(actor.Identity(), input.EventID, authz.OperateSession) {
		return PullForwardPreview{}, ErrOperatorRequired
	}
	found, err := service.storage.Sessions().PreviewPullForward(
		actor.Context(ctx), input.EventID, input.SessionID,
	)
	if err != nil {
		return PullForwardPreview{}, err
	}
	return pullForwardPreview(found), nil
}

// PullForward revalidates and atomically commits one early-finish preview.
func (service *Service) PullForward(
	ctx context.Context,
	actor auth.Account,
	input PullForwardInput,
) (PullForwardResult, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return PullForwardResult{}, err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return PullForwardResult{}, errors.New("encode Pull Forward command")
	}
	identity := store.CommandIdentity{
		ActorAccountID: actor.ID, CommandID: input.CommandID,
		PayloadHash: command.PayloadHash(string(payload)), Action: "PullForward",
		TargetType: "Session", TargetID: strconv.Itoa(input.SessionID), Now: service.now().UTC(),
	}
	ctx = actor.Context(ctx)
	return command.Execute(ctx, command.Plan[PullForwardResult]{
		Storage: service.storage, Identity: identity, Notify: service.notifyLive,
		Authorization: command.Authorization{
			EventID: input.EventID,
			// The full ripple-Lanes semantics this row is judged against live
			// in PullForwardLaneScope's doc comment.
			LoadFacts: func(ctx context.Context, transaction *store.CommandTx) (authz.Facts, error) {
				return transaction.Sessions().PullForwardLaneScope(ctx, input.EventID, input.SessionID)
			},
			Refusals: sessionAuthorizationRejections,
		},
		Replay: func(outcome string) (PullForwardResult, error) {
			var stored store.PullForwardAdjustment
			if decodeErr := store.DecodeCommandReceipt(outcome, &stored); decodeErr != nil {
				return PullForwardResult{}, restoreTimingRejection(
					decodeErr, "pull forward unavailable",
				)
			}
			return pullForwardResult(stored), nil
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[PullForwardResult], error) {
			stored, pullErr := transaction.Sessions().PullForward(actor.Context(ctx), store.PullForwardParams{
				EventID: input.EventID, SessionID: input.SessionID,
				ExpectedRevision:   input.ExpectedLiveStateRevision,
				PreviewFingerprint: input.PreviewFingerprint, Confirmed: input.Confirmed,
			})
			if pullErr != nil {
				code, rejected := timingRejectionCode(pullErr)
				if !rejected {
					return command.Execution[PullForwardResult]{}, pullErr
				}
				current := pullForwardResult(stored)
				return timingCommandRejection(
					current, current.State, stored.State, code, pullErr,
				)
			}
			encoded, encodeErr := json.Marshal(stored)
			if encodeErr != nil {
				return command.Execution[PullForwardResult]{}, errors.New("encode Pull Forward outcome")
			}
			return command.Success(pullForwardResult(stored), string(encoded)), nil
		},
	})
}

// PreviewReinstate returns placement, collision, and ripple effects without mutation.
func (service *Service) PreviewReinstate(
	ctx context.Context,
	actor auth.Account,
	input PreviewReinstateInput,
) (ReinstatePreview, error) {
	if !authz.Holds(actor.Identity(), input.EventID, authz.OperateSession) {
		return ReinstatePreview{}, ErrOperatorRequired
	}
	found, err := service.storage.Sessions().PreviewReinstateSession(
		actor.Context(ctx), input.EventID, input.SessionID,
		input.ForecastStart, input.LaneIDs, input.LocationIDs,
	)
	if err != nil {
		return ReinstatePreview{}, err
	}
	return reinstatePreview(found), nil
}

// Reinstate revalidates and atomically commits one Placement Preview.
func (service *Service) Reinstate(
	ctx context.Context,
	actor auth.Account,
	input ReinstateInput,
) (ReinstateResult, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return ReinstateResult{}, err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return ReinstateResult{}, errors.New("encode Reinstate Session command")
	}
	identity := store.CommandIdentity{
		ActorAccountID: actor.ID, CommandID: input.CommandID,
		PayloadHash: command.PayloadHash(string(payload)), Action: "ReinstateSession",
		TargetType: "Session", TargetID: strconv.Itoa(input.SessionID), Now: service.now().UTC(),
	}
	ctx = actor.Context(ctx)
	return command.Execute(ctx, command.Plan[ReinstateResult]{
		Storage: service.storage, Identity: identity, Notify: service.notifyLive,
		Authorization: command.Authorization{
			EventID: input.EventID,
			LoadFacts: func(ctx context.Context, transaction *store.CommandTx) (authz.Facts, error) {
				return transaction.Sessions().ReinstateLaneScope(
					ctx, input.EventID, input.SessionID,
					input.ForecastStart, input.LaneIDs, input.LocationIDs,
				)
			},
			Refusals: sessionAuthorizationRejections,
		},
		Replay: func(outcome string) (ReinstateResult, error) {
			var stored store.ReinstateSessionResult
			if decodeErr := store.DecodeCommandReceipt(outcome, &stored); decodeErr != nil {
				return ReinstateResult{}, restoreTimingRejection(
					decodeErr, "Reinstate Session unavailable",
				)
			}
			return reinstateResult(stored), nil
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[ReinstateResult], error) {
			stored, reinstateErr := transaction.Sessions().ReinstateSession(
				actor.Context(ctx),
				store.ReinstateSessionParams{
					EventID: input.EventID, SessionID: input.SessionID,
					ExpectedLiveStateRevision: input.ExpectedLiveStateRevision,
					ForecastStart:             input.ForecastStart,
					LaneIDs:                   input.LaneIDs,
					LocationIDs:               input.LocationIDs,
					PreviewFingerprint:        input.PreviewFingerprint,
					Confirmed:                 input.Confirmed,
					HardBoundaryConfirmed:     input.HardBoundaryConfirmed,
					// The clock is read after BEGIN IMMEDIATE holds the writer.
					WriterAt: service.now().UTC(),
				},
			)
			if reinstateErr != nil {
				code, rejected := timingRejectionCode(reinstateErr)
				if !rejected {
					return command.Execution[ReinstateResult]{}, reinstateErr
				}
				current := reinstateResult(stored)
				return timingCommandRejection(
					current, current.State, stored.State, code, reinstateErr,
				)
			}
			encoded, encodeErr := json.Marshal(stored)
			if encodeErr != nil {
				return command.Execution[ReinstateResult]{}, errors.New("encode Reinstate Session outcome")
			}
			return command.Success(reinstateResult(stored), string(encoded)), nil
		},
	})
}

// CorrectLiveDetails applies confirmed descriptive facts without rewriting the Run Snapshot.
func (service *Service) CorrectLiveDetails(
	ctx context.Context,
	actor auth.Account,
	input CorrectLiveDetailsInput,
) (Correction, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return Correction{}, err
	}
	input.Title = strings.TrimSpace(input.Title)
	input.Speaker = strings.TrimSpace(input.Speaker)
	payload, err := json.Marshal(input)
	if err != nil {
		return Correction{}, errors.New("encode Live Detail Correction command")
	}
	identity := store.CommandIdentity{
		ActorAccountID: actor.ID, CommandID: input.CommandID,
		PayloadHash: command.PayloadHash(string(payload)), Action: "CorrectLiveDetails",
		TargetType: "Session", TargetID: strconv.Itoa(input.SessionID), Now: service.now().UTC(),
	}
	ctx = actor.Context(ctx)
	return command.Execute(ctx, command.Plan[Correction]{
		Storage: service.storage, Identity: identity, Notify: service.notifyLive,
		Authorization: command.Authorization{
			EventID: input.EventID,
			LoadFacts: func(ctx context.Context, transaction *store.CommandTx) (authz.Facts, error) {
				return transaction.SessionLaneScope(ctx, input.EventID, input.SessionID)
			},
			Refusals: sessionAuthorizationRejections,
		},
		Replay: func(outcome string) (Correction, error) {
			var stored store.LiveDetailCorrection
			if decodeErr := store.DecodeCommandReceipt(outcome, &stored); decodeErr != nil {
				return Correction{}, restoreCorrectionRejection(decodeErr)
			}
			return correction(stored), nil
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[Correction], error) {
			if !input.Confirmed {
				return correctionRejection(
					Correction{}, store.LiveDetailCorrection{},
					"live_detail_confirmation_required", ErrLiveDetailConfirmation,
				)
			}
			if validateErr := validateLiveDetailFields(input); validateErr != nil {
				return correctionRejection(
					Correction{}, store.LiveDetailCorrection{},
					"live_detail_fields_invalid", validateErr,
				)
			}
			stored, correctionErr := transaction.Sessions().CorrectLiveDetails(actor.Context(ctx), store.LiveDetailCorrectionParams{
				EventID: input.EventID, SessionID: input.SessionID, ActorAccountID: actor.ID,
				ExpectedRevision: input.ExpectedLiveStateRevision, Fields: input.UpdateFields,
				Details: store.SessionDetails{Title: input.Title, Speaker: input.Speaker, PublicDetails: input.PublicDetails},
				Now:     identity.Now,
			})
			if ruleErr, broken := errors.AsType[*store.SessionRuleError](correctionErr); broken {
				// The store refuses a rule breach before its first write.
				return correctionRejection(
					Correction{}, store.LiveDetailCorrection{},
					"live_detail_fields_invalid", liveDetailRuleError(ruleErr),
				)
			}
			if correctionErr != nil {
				code, rejected := rejectionCode(correctionErr)
				if !rejected {
					return command.Execution[Correction]{}, correctionErr
				}
				return correctionRejection(correction(stored), stored, code, correctionErr)
			}
			encoded, encodeErr := json.Marshal(stored)
			if encodeErr != nil {
				return command.Execution[Correction]{}, errors.New("encode Live Detail Correction outcome")
			}
			return command.Success(correction(stored), string(encoded)), nil
		},
	})
}

// History returns immutable Run history to authorized Event crew.
func (service *Service) History(
	ctx context.Context,
	actor auth.Account,
	eventID int,
	sessionID int,
) (HistoryResult, error) {
	if _, allowed := actor.EventRoles[eventID]; !allowed {
		return HistoryResult{}, ErrSessionNotFound
	}
	stored, err := service.storage.Sessions().LoadSessionHistory(actor.Context(ctx), eventID, sessionID)
	if err != nil {
		return HistoryResult{}, err
	}
	result := HistoryResult{Runs: make([]RunHistory, 0, len(stored.Runs))}
	for _, run := range stored.Runs {
		found := RunHistory{
			ID: run.ID, ActualStart: run.ActualStart, ActualEnd: run.ActualEnd,
			TargetAdjustedAt: run.TargetAdjustedAt, Outcome: run.Outcome,
			Snapshot: RunSnapshot{
				PublishedRevision: run.Snapshot.PublishedRevision,
				Title:             run.Snapshot.Title, Speaker: run.Snapshot.Speaker, Type: run.Snapshot.Type,
				PublicDetails: run.Snapshot.PublicDetails,
				PlannedStart:  run.Snapshot.PlannedStart, PlannedEnd: run.Snapshot.PlannedEnd,
				TimingPolicy:           run.Snapshot.TimingPolicy,
				MinimumDurationSeconds: run.Snapshot.MinimumDurationSeconds,
				StartBoundary:          run.Snapshot.StartBoundary, EndBoundary: run.Snapshot.EndBoundary,
				LaneIDs: run.Snapshot.LaneIDs, LocationIDs: run.Snapshot.LocationIDs,
				TrackIDs: run.Snapshot.TrackIDs, LockedEntryOrderIDs: run.Snapshot.LockedEntryOrderIDs,
			},
		}
		for _, amendment := range run.Amendments {
			found.Amendments = append(found.Amendments, Amendment{
				ID:            amendment.ID,
				Details:       Details{Title: amendment.Details.Title, Speaker: amendment.Details.Speaker, PublicDetails: amendment.Details.PublicDetails},
				ChangedFields: amendment.ChangedFields, CreatedAt: amendment.CreatedAt,
			})
		}
		result.Runs = append(result.Runs, found)
	}
	for _, cancellation := range stored.Cancellations {
		result.Cancellations = append(result.Cancellations, CancellationHistory{
			ID: cancellation.ID, SessionRunID: cancellation.SessionRunID,
			PublicCancellationMessage: cancellation.PublicMessage,
			CrewNotes:                 cancellation.CrewNotes,
			ForecastStart:             cancellation.ForecastStart,
			CanceledAt:                cancellation.CanceledAt,
		})
	}
	return result, nil
}

func validateLiveDetailFields(input CorrectLiveDetailsInput) error {
	if len(input.UpdateFields) == 0 {
		return ErrLiveDetailFields
	}
	seen := make(map[string]struct{}, len(input.UpdateFields))
	for _, field := range input.UpdateFields {
		if _, duplicate := seen[field]; duplicate || !slices.Contains([]string{"title", "speaker", "public_details"}, field) {
			return ErrLiveDetailFields
		}
		seen[field] = struct{}{}
	}
	// The corrected values are the only facts that these rules read.
	corrected := sessionrules.ValidateScalars(sessionrules.Session{
		Title: input.Title, Speaker: input.Speaker, PublicDetails: input.PublicDetails,
	})
	for _, violation := range corrected {
		if len(violation.Facts) == 1 && slices.Contains(input.UpdateFields, violation.Facts[0]) {
			return &LiveDetailRuleError{
				SessionID: input.SessionID, Rule: violation.Rule, Facts: violation.Facts,
				Message: violation.Message, Corrected: true,
			}
		}
	}
	return nil
}

func correction(stored store.LiveDetailCorrection) Correction {
	return Correction{
		State: state(stored.State), AmendmentID: stored.AmendmentID,
		Details: Details{Title: stored.Details.Title, Speaker: stored.Details.Speaker, PublicDetails: stored.Details.PublicDetails},
	}
}

func targetPreview(stored store.SessionTargetPreview) TargetPreview {
	result := TargetPreview{
		CurrentTarget: stored.Result.CurrentTarget, ProposedTarget: stored.Result.ProposedTarget,
		Adjustment:                       stored.Result.Adjustment,
		RequiresHardBoundaryConfirmation: stored.Result.RequiresHardBoundaryConfirmation,
		Fingerprint:                      stored.Result.Fingerprint, ConfiguredPresets: stored.Presets,
	}
	result.Effects = targetEffects(stored.Result.Effects)
	return result
}

func targetAdjustmentResult(stored store.SessionTargetAdjustment) TargetAdjustmentResult {
	result := TargetAdjustmentResult{
		State: state(stored.State), ForecastEnd: stored.ForecastEnd,
		Adjustment: stored.Adjustment, AdjustedAt: stored.AdjustedAt,
	}
	result.Changes = forecastChanges(stored.Changes)
	return result
}

func pullForwardPreview(stored store.PullForwardPreview) PullForwardPreview {
	result := PullForwardPreview{Fingerprint: stored.Result.Fingerprint}
	result.Effects = targetEffects(stored.Result.Effects)
	for _, change := range stored.Result.Changes {
		result.Changes = append(result.Changes, ForecastChange{
			SessionID: change.SessionID, ForecastStart: change.ForecastStart,
			ForecastEnd: change.ForecastEnd,
		})
	}
	return result
}

func pullForwardResult(stored store.PullForwardAdjustment) PullForwardResult {
	return PullForwardResult{
		State: state(stored.State), Changes: forecastChanges(stored.Changes),
	}
}

func reinstatePreview(stored store.ReinstatePreview) ReinstatePreview {
	result := ReinstatePreview{
		CurrentLaneIDs:                   slices.Clone(stored.CurrentLaneIDs),
		ProposedLaneIDs:                  slices.Clone(stored.ProposedLaneIDs),
		CurrentLocationIDs:               slices.Clone(stored.CurrentLocationIDs),
		ProposedLocationIDs:              slices.Clone(stored.ProposedLocationIDs),
		RequiresHardBoundaryConfirmation: stored.RequiresHardBoundaryConfirmation,
		Fingerprint:                      stored.Fingerprint,
	}
	result.Effects = targetEffects(stored.Plan.Effects)
	for _, change := range stored.Plan.Changes {
		result.Changes = append(result.Changes, ForecastChange{
			SessionID: change.SessionID, ForecastStart: change.ForecastStart,
			ForecastEnd: change.ForecastEnd,
		})
	}
	return result
}

func reinstateResult(stored store.ReinstateSessionResult) ReinstateResult {
	return ReinstateResult{
		State: state(stored.State), Changes: forecastChanges(stored.Changes),
		PreviousForecastStart: stored.PreviousForecastStart,
	}
}

func targetEffects(stored []timingripple.Effect) []TargetEffect {
	result := make([]TargetEffect, 0, len(stored))
	for _, effect := range stored {
		result = append(result, TargetEffect{
			SessionID:             effect.SessionID,
			CurrentForecastStart:  effect.CurrentForecastStart,
			CurrentForecastEnd:    effect.CurrentForecastEnd,
			ProposedForecastStart: effect.ProposedForecastStart,
			ProposedForecastEnd:   effect.ProposedForecastEnd,
			CurrentOverlap:        effect.CurrentOverlap,
			ProposedOverlap:       effect.ProposedOverlap,
		})
	}
	return result
}

func forecastChanges(stored []store.ForecastChange) []ForecastChange {
	result := make([]ForecastChange, 0, len(stored))
	for _, change := range stored {
		result = append(result, ForecastChange{
			SessionID: change.SessionID, ForecastStart: change.ForecastStart,
			ForecastEnd: change.ForecastEnd,
		})
	}
	return result
}

func timingCommandRejection[T any](
	current T,
	currentState State,
	storedState store.LiveSessionState,
	code string,
	reason error,
) (command.Execution[T], error) {
	rejection := store.CommandRejection{Code: code, Message: reason.Error()}
	returnErr := reason
	if errors.Is(reason, ErrLiveStateRevisionConflict) {
		encoded, err := json.Marshal(storedState)
		if err != nil {
			return command.Execution[T]{}, errors.Join(
				reason, errors.New("encode stale Session state"),
			)
		}
		rejection.Details = encoded
		returnErr = &RevisionConflictError{Current: currentState}
	}
	return command.Reject(current, rejection, returnErr), nil
}

// timingRejections is the single source for Session timing rejection codes in
// both directions.
var timingRejections = command.RejectionTable{
	Rejections: []command.Rejection{
		{Err: ErrOperatorRequired, Code: "operator_required"},
		{Err: ErrProducerRequired, Code: "producer_required"},
		{Err: ErrSessionNotFound, Code: "session_not_found"},
		{Err: ErrLiveStateRevisionConflict, Code: "live_state_revision_conflict"},
		{Err: ErrSessionLifecycleTransition, Code: "session_lifecycle_transition"},
		{Err: ErrEventNotActive, Code: "event_not_active"},
		{Err: ErrSessionScopeRequired, Code: "session_scope_required"},
		{Err: ErrTargetPreviewStale, Code: "target_preview_stale"},
		{Err: ErrTargetConfirmation, Code: "target_confirmation_required"},
		{Err: ErrHardBoundaryConfirmation, Code: "hard_boundary_confirmation_required"},
		{Err: ErrPresetNotConfigured, Code: "preset_not_configured"},
		{Err: ErrTargetBeforeNow, Code: "target_before_now"},
		{Err: ErrNoCountdownTarget, Code: "no_countdown_target"},
		{Err: ErrPullForwardPreviewStale, Code: "pull_forward_preview_stale"},
		{Err: ErrPullForwardConfirmation, Code: "pull_forward_confirmation_required"},
		{Err: ErrReinstatePreviewStale, Code: "reinstate_preview_stale"},
		{Err: ErrReinstateConfirmation, Code: "reinstate_confirmation_required"},
		{Err: ErrReinstatePlacement, Code: "reinstate_placement_invalid"},
	},
}

func timingRejectionCode(err error) (string, bool) {
	return timingRejections.Code(err)
}

func restoreTimingRejection(err error, unavailable string) error {
	var rejected *store.RejectedCommandError
	if !errors.As(err, &rejected) {
		return err
	}
	sentinel := timingRejections.Sentinel(rejected.Rejection.Code)
	if sentinel == nil {
		return errors.New(unavailable)
	}
	if errors.Is(sentinel, ErrLiveStateRevisionConflict) && len(rejected.Rejection.Details) > 0 {
		var current store.LiveSessionState
		if decodeErr := json.Unmarshal(rejected.Rejection.Details, &current); decodeErr != nil {
			return errors.Join(sentinel, decodeErr)
		}
		return &RevisionConflictError{Current: state(current)}
	}
	return sentinel
}

func correctionRejection(
	current Correction,
	stored store.LiveDetailCorrection,
	code string,
	reason error,
) (command.Execution[Correction], error) {
	rejection := store.CommandRejection{Code: code, Message: reason.Error()}
	returnErr := reason
	if errors.Is(reason, ErrLiveStateRevisionConflict) {
		encoded, err := json.Marshal(stored.State)
		if err != nil {
			return command.Execution[Correction]{}, errors.Join(reason, errors.New("encode stale Session state"))
		}
		rejection.Details = encoded
		returnErr = &RevisionConflictError{Current: current.State}
	}
	if ruleErr, broken := errors.AsType[*LiveDetailRuleError](reason); broken {
		encoded, err := json.Marshal(ruleErr)
		if err != nil {
			return command.Execution[Correction]{}, errors.Join(reason, errors.New("encode Session rule refusal"))
		}
		rejection.Details = encoded
	}
	return command.Reject(current, rejection, returnErr), nil
}

func restoreCorrectionRejection(err error) error {
	var rejected *store.RejectedCommandError
	if errors.As(err, &rejected) && rejected.Rejection.Code == "live_detail_fields_invalid" &&
		len(rejected.Rejection.Details) > 0 {
		var ruleErr LiveDetailRuleError
		if decodeErr := json.Unmarshal(rejected.Rejection.Details, &ruleErr); decodeErr != nil {
			return errors.New("decode Session rule refusal")
		}
		return &ruleErr
	}
	_, restored := restoreRejected(err)
	return restored
}

// LiveDetailRuleError refuses a Live Detail Correction that breaks a
// Session rule. It names the Session, the first rule that it breaks and
// the facts that the rule reads. Corrected reports that a corrected value
// breaks the rule. Otherwise the Session Draft with the correction breaks
// it, and the Draft must be fixed first. errors.Is matches
// ErrLiveDetailFields.
type LiveDetailRuleError struct {
	SessionID int      `json:"session_id"`
	Rule      string   `json:"rule"`
	Facts     []string `json:"facts"`
	Message   string   `json:"message"`
	Corrected bool     `json:"corrected,omitempty"`
}

// Fact returns the fact that the refusal names first.
func (err *LiveDetailRuleError) Fact() string {
	if len(err.Facts) > 0 {
		return err.Facts[0]
	}
	return err.Rule
}

// Error implements error.
func (err *LiveDetailRuleError) Error() string {
	if err.Corrected {
		return ErrLiveDetailFields.Error() + ": " + err.Fact() + " " + err.Message
	}
	return ErrLiveDetailFields.Error() + ": Session Draft " + err.Fact() + " " + err.Message
}

// Unwrap returns ErrLiveDetailFields.
func (err *LiveDetailRuleError) Unwrap() error {
	return ErrLiveDetailFields
}

func liveDetailRuleError(ruleErr *store.SessionRuleError) *LiveDetailRuleError {
	refused := &LiveDetailRuleError{SessionID: ruleErr.SessionID}
	if len(ruleErr.Violations) > 0 {
		first := ruleErr.Violations[0]
		refused.Rule, refused.Facts, refused.Message = first.Rule, first.Facts, first.Message
	}
	return refused
}

type sessionCommand struct {
	EventID   int
	SessionID int
	CommandID string
	Action    string
	Payload   string
	// ArrivedAt is the identity time of the command. Zero means the time of
	// the execute call.
	ArrivedAt time.Time
	// clockInApply passes the writer clock, read in Apply, to the
	// transition in place of the identity time.
	clockInApply bool
	// applied runs only after a fresh commit of the command.
	applied func()
}

func (service *Service) execute(
	ctx context.Context,
	actor auth.Account,
	input sessionCommand,
	transition func(*store.CommandTx, time.Time) (store.LiveSessionState, error),
) (State, error) {
	arrivedAt := input.ArrivedAt
	if arrivedAt.IsZero() {
		arrivedAt = service.now().UTC()
	}
	identity := store.CommandIdentity{
		ActorAccountID: actor.ID, CommandID: input.CommandID,
		PayloadHash: command.PayloadHash(input.Payload), Action: input.Action,
		TargetType: "Session", TargetID: strconv.Itoa(input.SessionID), Now: arrivedAt,
	}
	ctx = actor.Context(ctx)
	return command.Execute(ctx, command.Plan[State]{
		Storage: service.storage, Identity: identity, Notify: service.notifyLive,
		Applied: input.applied,
		Authorization: command.Authorization{
			EventID: input.EventID,
			LoadFacts: func(ctx context.Context, transaction *store.CommandTx) (authz.Facts, error) {
				return transaction.SessionLaneScope(ctx, input.EventID, input.SessionID)
			},
			Refusals: sessionAuthorizationRejections,
		},
		Replay: func(outcome string) (State, error) {
			var original store.LiveSessionState
			if err := store.DecodeCommandReceipt(outcome, &original); err != nil {
				return restoreRejected(err)
			}
			return state(original), nil
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[State], error) {
			now := identity.Now
			if input.clockInApply {
				// The clock is read after BEGIN IMMEDIATE holds the writer.
				now = service.now().UTC()
			}
			stored, transitionErr := transition(transaction, now)
			if transitionErr != nil {
				code, rejected := rejectionCode(transitionErr)
				if !rejected {
					return command.Execution[State]{}, transitionErr
				}
				return sessionRejection(state(stored), stored, code, transitionErr)
			}
			encoded, err := json.Marshal(stored)
			if err != nil {
				return command.Execution[State]{}, errors.New("encode Session command outcome")
			}
			return command.Success(state(stored), string(encoded)), nil
		},
	})
}

func (service *Service) notifyLive() {
	if service.notifyDisplays != nil {
		service.notifyDisplays()
	}
	if service.notifySchedule != nil {
		service.notifySchedule()
	}
}

func sessionRejection(
	current State,
	stored store.LiveSessionState,
	code string,
	reason error,
) (command.Execution[State], error) {
	rejection := store.CommandRejection{Code: code, Message: reason.Error()}
	returnErr := reason
	if errors.Is(reason, ErrLiveStateRevisionConflict) {
		encoded, err := json.Marshal(stored)
		if err != nil {
			return command.Execution[State]{}, errors.Join(reason, errors.New("encode stale Session state"))
		}
		rejection.Details = encoded
		returnErr = &RevisionConflictError{Current: current}
	}
	return command.Reject(current, rejection, returnErr), nil
}

// sessionAuthorizationRejections translates the Capability Table's refusals for
// live Session control back into this package's sentinels. It names the codes
// the imperative guards produce today (the Operator check in each Apply, the
// Producer check on Reinstate, and the Lane scope check in the store) so an
// evaluated refusal returns the error the imperative refusal returns, and the
// codes a scope load can fail with before either runs.
//
// It also names ErrSessionLifecycleTransition: AdjustSessionTargetLaneScope
// and PullForwardLaneScope resolve their Lane facts by running the same
// preview Apply runs, inside the same transaction, so a Session at the wrong
// lifecycle stage can be discovered here instead of in Apply. That discovery
// must still leave the Command Receipt and Rejected Audit Entry this refusal
// always left when only Apply could reach it, with the same
// "session_lifecycle_transition" code timingRejections already produces for
// it there.
//
// It also names ErrReinstatePlacement: ReinstateLaneScope resolves its Lane
// facts by running the same placement preview Apply runs, so an invalid
// proposed Lane or Location can be discovered here instead of in Apply, and
// must leave the same evidence, with the same "reinstate_placement_invalid"
// code timingRejections already produces for it there.
var sessionAuthorizationRejections = command.RejectionTable{
	Rejections: []command.Rejection{
		{Err: ErrOperatorRequired, Code: "operator_required"},
		{Err: ErrProducerRequired, Code: "producer_required"},
		{Err: ErrSessionScopeRequired, Code: "session_scope_required"},
		{Err: ErrSessionNotFound, Code: "session_not_found"},
		{Err: ErrEventNotActive, Code: "event_not_active"},
		{Err: ErrSessionLifecycleTransition, Code: "session_lifecycle_transition"},
		{Err: ErrReinstatePlacement, Code: "reinstate_placement_invalid"},
	},
}

// sessionTransitionRejections classifies the failures a live Session
// transition can return from the store.
var sessionTransitionRejections = command.RejectionTable{
	Rejections: []command.Rejection{
		{Err: ErrSessionNotFound, Code: "session_not_found"},
		{Err: ErrLiveStateRevisionConflict, Code: "live_state_revision_conflict"},
		{Err: ErrSessionLifecycleTransition, Code: "session_lifecycle_transition"},
		{Err: ErrEventNotActive, Code: "event_not_active"},
		{Err: ErrSessionScopeRequired, Code: "session_scope_required"},
		{Err: ErrDeferredEntriesConfirmation, Code: "deferred_entries_confirmation_required"},
		{Err: ErrDeferredEntriesPreviewStale, Code: "deferred_entries_preview_stale"},
		{Err: ErrCancelConfirmation, Code: "cancel_confirmation_required"},
		{Err: ErrCancellationText, Code: "cancellation_text_invalid"},
	},
}

// sessionGuardRejections names the codes a command guard records before any
// transition runs. Restoring a receipt must know them; classifying a transition
// failure must not, because the matching guard has already decided.
var sessionGuardRejections = command.RejectionTable{
	Rejections: []command.Rejection{
		{Err: ErrOperatorRequired, Code: "operator_required"},
		{Err: ErrLiveDetailConfirmation, Code: "live_detail_confirmation_required"},
		{Err: ErrLiveDetailFields, Code: "live_detail_fields_invalid"},
	},
}

func rejectionCode(err error) (string, bool) {
	return sessionTransitionRejections.Code(err)
}

func restoreRejected(err error) (State, error) {
	var rejected *store.RejectedCommandError
	if !errors.As(err, &rejected) {
		return State{}, err
	}
	sentinel := sessionTransitionRejections.Sentinel(rejected.Rejection.Code)
	if sentinel == nil {
		sentinel = sessionGuardRejections.Sentinel(rejected.Rejection.Code)
	}
	if sentinel == nil {
		return State{}, errors.New("session command unavailable")
	}
	if !errors.Is(sentinel, ErrLiveStateRevisionConflict) || len(rejected.Rejection.Details) == 0 {
		return State{}, sentinel
	}
	var current store.LiveSessionState
	if decodeErr := json.Unmarshal(rejected.Rejection.Details, &current); decodeErr != nil {
		return State{}, errors.New("decode stale Session state")
	}
	found := state(current)
	return found, &RevisionConflictError{Current: found}
}

func state(stored store.LiveSessionState) State {
	return State{
		SessionID: stored.SessionID, SessionRunID: stored.SessionRunID,
		Lifecycle: stored.Lifecycle, LiveStateRevision: stored.LiveStateRevision,
		ActualStart: stored.ActualStart, ActualEnd: stored.ActualEnd,
	}
}
