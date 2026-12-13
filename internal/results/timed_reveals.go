package results

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// TimedRevealOutcome is the result of one host pass for timed Reveals.
type TimedRevealOutcome string

const (
	// TimedRevealPublished means the pass committed a publication.
	TimedRevealPublished TimedRevealOutcome = "published"
	// TimedRevealNothing means the pass found no Result Item to add.
	TimedRevealNothing TimedRevealOutcome = "nothing"
	// TimedRevealNotApplicable means the Ceremony is not Live in the
	// Active Event.
	TimedRevealNotApplicable TimedRevealOutcome = "not_applicable"
)

// TimedRevealCaller names what starts a host pass, for telemetry.
type TimedRevealCaller string

const (
	// CallerReconciler is the server reconciler.
	CallerReconciler TimedRevealCaller = "reconciler"
	// CallerResultAction is a crew Result action.
	CallerResultAction TimedRevealCaller = "result_action"
	// CallerEnd is a crew Ceremony End.
	CallerEnd TimedRevealCaller = "end"
	// CallerCancel is a crew Cancel.
	CallerCancel TimedRevealCaller = "cancel"
	// CallerChannelRead is the Program Channel read.
	CallerChannelRead TimedRevealCaller = "channel_read"
)

// CompleteTimedRevealsInput names the Ceremony of one host pass.
type CompleteTimedRevealsInput struct {
	EventID, SessionID int
	// Deadline is the latest end of the pass. Zero means no deadline other
	// than the pass timeout.
	Deadline time.Time
	// Caller names what starts the pass, for telemetry.
	Caller TimedRevealCaller
}

// timedRevealPassTimeout is the cooperative deadline of one host pass.
const timedRevealPassTimeout = 10 * time.Second

// timedRevealHostUser is the host user of each host pass.
const timedRevealHostUser = "server"

var (
	errTimedRevealNothing       = errors.New("timed Reveal pass found nothing to publish")
	errTimedRevealNotApplicable = errors.New("timed Reveal pass found no eligible Ceremony")
)

// Test seams. A test sets them through export_test.go.
var (
	// beforeExecute runs after the caller check and before the pass starts
	// its command.
	beforeExecute func()
	// afterFunc registers the function that cancels the pass context when
	// the caller context ends.
	afterFunc = context.AfterFunc
	// executePass runs the command of the pass. Execute begins the
	// transaction first, so its calls count the transactions of passes.
	executePass = command.Execute[Publication]
	// newCommandID makes the random part of the command ID of a pass.
	newCommandID = rand.Text
)

// CompleteTimedReveals runs one host pass: it publishes the outstanding
// progressive Result Items of one Ceremony at the writer clock, and stores
// each of them as Revealed. The pass acts as host maintenance with the host
// user "server". A pass that publishes nothing writes nothing. A pass whose
// caller context ends before its admission check writes nothing.
func (service *Service) CompleteTimedReveals( //nolint:contextcheck // The pass context must carry no request value; AfterFunc links its cancel.
	ctx context.Context,
	input CompleteTimedRevealsInput,
) (TimedRevealOutcome, error) {
	if input.EventID <= 0 || input.SessionID <= 0 {
		return "", ErrInvalidInput
	}
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	// The pass context carries no request value: a viewer identity on it
	// would change how the store judges the actor.
	base, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	stop := afterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	defer stop()
	deadline := time.Now().Add(timedRevealPassTimeout)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	if !input.Deadline.IsZero() && input.Deadline.Before(deadline) {
		deadline = input.Deadline
	}
	passContext, cancelDeadline := context.WithDeadline(base, deadline)
	defer cancelDeadline()
	passContext = systemactor.NewContext(passContext, systemactor.HostMaintenance)

	identity := store.CommandIdentity{
		Actor:       store.CommandActorHost,
		HostUser:    timedRevealHostUser,
		CommandID:   "complete-timed-reveal-" + newCommandID(),
		PayloadHash: command.PayloadHash(strconv.Itoa(input.EventID), strconv.Itoa(input.SessionID)),
		Action:      "CompleteTimedResultReveal",
		TargetType:  "Session",
		TargetID:    strconv.Itoa(input.SessionID),
		Now:         service.now().UTC(),
	}
	if beforeExecute != nil {
		beforeExecute()
	}
	_, err := executePass(passContext, command.Plan[Publication]{ //nolint:contextcheck // passContext is linked to ctx by AfterFunc.
		Storage:       service.storage,
		Identity:      identity,
		Authorization: command.Authorization{Facts: authz.Installation()},
		Admit: func() error {
			return context.Cause(ctx)
		},
		Replay: decodeResultsCommandReceipt[Publication],
		Apply: func(transaction *store.CommandTx) (command.Execution[Publication], error) {
			return service.applyTimedRevealPass(passContext, transaction, input)
		},
		Notify: service.notifyPublication,
	})
	outcome := TimedRevealPublished
	switch {
	case errors.Is(err, errTimedRevealNothing):
		outcome, err = TimedRevealNothing, nil
	case errors.Is(err, errTimedRevealNotApplicable):
		outcome, err = TimedRevealNotApplicable, nil
	case err != nil:
		outcome = ""
	}
	service.timedReveals.pass(ctx, input.Caller, outcome)
	return outcome, err
}

func (service *Service) applyTimedRevealPass(
	ctx context.Context,
	transaction *store.CommandTx,
	input CompleteTimedRevealsInput,
) (command.Execution[Publication], error) {
	// The clock is read after BEGIN IMMEDIATE holds the writer.
	now := service.now().UTC()
	if err := transaction.CheckPrizegivingResultAction(
		ctx, input.EventID, input.SessionID,
	); err != nil {
		if errors.Is(err, store.ErrEventNotActive) ||
			errors.Is(err, store.ErrPrizegivingNotLive) ||
			errors.Is(err, store.ErrSessionNotFound) {
			return command.Execution[Publication]{}, errTimedRevealNotApplicable
		}
		return command.Execution[Publication]{}, err
	}
	current, err := transaction.LoadResultsPublication(
		ctx, input.EventID, store.ResultsPublicationPrizegiving, input.SessionID,
	)
	if err != nil {
		return command.Execution[Publication]{}, err
	}
	published, changed, err := service.advancePrizegivingPublication(
		ctx, 0, transaction, input.EventID, input.SessionID, now,
		prizegivingPublicationTrigger{Reconcile: true},
	)
	if err != nil {
		return command.Execution[Publication]{}, err
	}
	if !changed {
		return command.Execution[Publication]{}, errTimedRevealNothing
	}
	added := addedItems(publicationFromStore(current), published)
	if len(added) == 0 {
		service.timedReveals.disagreement(ctx, input.EventID, input.SessionID)
		return command.Execution[Publication]{}, errTimedRevealNothing
	}
	if settleErr := transaction.SettleTimedReveals(ctx, store.SettleTimedRevealsParams{
		EventID: input.EventID, SessionID: input.SessionID,
		Items: prizegivingItemRefInputs(added), ObservedAt: now,
	}); settleErr != nil {
		return command.Execution[Publication]{}, settleErr
	}
	encoded, err := json.Marshal(published)
	if err != nil {
		return command.Execution[Publication]{}, errors.New("encode timed Reveal publication outcome")
	}
	return command.Success(published, string(encoded)).
		WithAudit(store.AuditDetails{Note: "host user: " + timedRevealHostUser}), nil
}

// TimedRevealTelemetry holds the optional log and metric outputs of the
// timed Reveal passes and crew settlements.
type TimedRevealTelemetry struct {
	Logger        *slog.Logger
	MeterProvider metric.MeterProvider
}

// timedRevealTelemetry records passes and crew settlements. The zero value
// records nothing.
type timedRevealTelemetry struct {
	logger      *slog.Logger
	passes      metric.Int64Counter
	settlements metric.Int64Counter
	losses      metric.Int64Counter
}

// SetTimedRevealTelemetry sets the log and metric outputs of the timed
// Reveal passes. Call it before the Service is shared.
func (service *Service) SetTimedRevealTelemetry(config TimedRevealTelemetry) error {
	telemetry := timedRevealTelemetry{logger: config.Logger}
	if config.MeterProvider != nil {
		meter := config.MeterProvider.Meter("github.com/dotwaffle/beamers/internal/results")
		var err error
		if telemetry.passes, err = meter.Int64Counter(
			"beamers.program.timed_reveal.passes",
			metric.WithDescription("Host passes for timed Reveals by outcome and caller."),
			metric.WithUnit("{pass}"),
		); err != nil {
			return err
		}
		if telemetry.settlements, err = meter.Int64Counter(
			"beamers.program.timed_reveal.crew_settlements",
			metric.WithDescription("Crew commands that found outstanding timed Reveals, by command and outcome."),
			metric.WithUnit("{command}"),
		); err != nil {
			return err
		}
		if telemetry.losses, err = meter.Int64Counter(
			"beamers.program.timed_reveal.cancel_losses",
			metric.WithDescription("Completed Results that an applied Cancel leaves unpublished."),
			metric.WithUnit("{result}"),
		); err != nil {
			return err
		}
	}
	service.timedReveals = telemetry
	return nil
}

func (telemetry timedRevealTelemetry) pass(
	ctx context.Context,
	caller TimedRevealCaller,
	outcome TimedRevealOutcome,
) {
	if telemetry.passes == nil {
		return
	}
	if outcome == "" {
		outcome = "error"
	}
	telemetry.passes.Add(context.WithoutCancel(ctx), 1, metric.WithAttributes(
		attribute.String("outcome", string(outcome)),
		attribute.String("caller", string(caller)),
	))
}

func (telemetry timedRevealTelemetry) disagreement(ctx context.Context, eventID, sessionID int) {
	if telemetry.logger == nil {
		return
	}
	telemetry.logger.LogAttrs(
		ctx, slog.LevelWarn, "timed Reveal publication changed and added no Result Item",
		slog.String("component", "program"),
		slog.Int("event_id", eventID), slog.Int("session_id", sessionID),
	)
}

// OutstandingInScan returns the progressive Result Items that a host pass
// would add for one scan entry. It uses the same rule as the pass and the
// crew check.
func OutstandingInScan(entry store.TimedRevealCeremony) []ResultItemRef {
	states := make([]ResultItemStageState, 0, len(entry.States))
	for _, state := range entry.States {
		states = append(states, ResultItemStageState{
			Ref:                  prizegivingItemRefs([]store.PrizegivingResultItemRef{state.Ref})[0],
			Status:               state.Status,
			Release:              state.Release,
			TakenAt:              state.TakenAt,
			RevealStartedAt:      state.RevealStartedAt,
			RevealDuration:       state.RevealDuration,
			RevealPausedAt:       state.RevealPausedAt,
			RevealPausedDuration: state.RevealPausedDuration,
			RevealCompletedAt:    state.RevealCompletedAt,
			SkippedAt:            state.SkippedAt,
		})
	}
	return OutstandingProgressive(PublicationInput{
		Policy: entry.ReleasePolicy,
		Order:  prizegivingItemRefs(entry.PublicationOrder),
		States: states,
		Current: Publication{
			Revision: entry.Publication.Revision,
			Status:   PublicationStatus(entry.Publication.Status),
			Items:    prizegivingItemRefs(entry.Publication.Items),
		},
	})
}
