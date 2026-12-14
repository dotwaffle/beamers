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
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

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
	// TimedRevealReplayed means the host command ID of the pass already had
	// a receipt, so the pass committed nothing and publishes nothing.
	TimedRevealReplayed TimedRevealOutcome = "replayed"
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
//
// Each pass records a span. A pass that publishes also records its delay
// and a log, after its commit.
func (service *Service) CompleteTimedReveals(
	ctx context.Context,
	input CompleteTimedRevealsInput,
) (TimedRevealOutcome, error) {
	outcome, _, err := service.completeTimedReveals(ctx, input)
	return outcome, err
}

// completeTimedReveals runs one host pass and also returns the command ID
// of the pass, for the logs of its caller.
func (service *Service) completeTimedReveals( //nolint:contextcheck // The pass context must carry no request value; AfterFunc links its cancel.
	ctx context.Context,
	input CompleteTimedRevealsInput,
) (TimedRevealOutcome, string, error) {
	if input.EventID <= 0 || input.SessionID <= 0 {
		return "", "", ErrInvalidInput
	}
	ctx, span := service.timedReveals.passTracer().Start(ctx, "program.timed_reveal.pass", trace.WithAttributes(
		attribute.Int("event_id", input.EventID),
		attribute.Int("session_id", input.SessionID),
		attribute.String("caller", string(input.Caller)),
	))
	defer span.End()
	if err := context.Cause(ctx); err != nil {
		span.SetAttributes(attribute.String("outcome", "error"))
		span.SetStatus(codes.Error, "timed Reveal pass failed")
		return "", "", err
	}
	// The pass context carries no request value: a viewer identity on it
	// would change how the store judges the actor. It carries only the span.
	base, cancel := context.WithCancelCause(trace.ContextWithSpan(context.Background(), span))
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
	// published is the result of the Apply that committed. Apply only
	// computes it; Applied records it after the commit.
	var published timedRevealPublication
	// applied is true when Applied ran: a fresh application committed.
	applied := false
	_, err := executePass(passContext, command.Plan[Publication]{ //nolint:contextcheck // passContext is linked to ctx by AfterFunc.
		Storage:       service.storage,
		Identity:      identity,
		Authorization: command.Authorization{Facts: authz.Installation()},
		Admit: func() error {
			return context.Cause(ctx)
		},
		Replay: decodeResultsCommandReceipt[Publication],
		Apply: func(transaction *store.CommandTx) (command.Execution[Publication], error) {
			execution, result, applyErr := service.applyTimedRevealPass(passContext, transaction, input)
			published = result
			return execution, applyErr
		},
		Applied: func() {
			applied = true
			service.timedReveals.published(ctx, input, identity.CommandID, published)
		},
		Notify: service.notifyPublication,
	})
	outcome := TimedRevealPublished
	switch {
	case err == nil && !applied:
		// Execute returns a recorded outcome without Applied.
		outcome = TimedRevealReplayed
	case errors.Is(err, errTimedRevealNothing):
		outcome, err = TimedRevealNothing, nil
	case errors.Is(err, errTimedRevealNotApplicable):
		outcome, err = TimedRevealNotApplicable, nil
	case err != nil:
		outcome = ""
	}
	service.timedReveals.passEnded(ctx, span, input.Caller, outcome, err)
	return outcome, identity.CommandID, err
}

// timedRevealPublication is what one host pass publishes: the number of
// Result Items that it adds, and the time from the earliest completion of
// their Reveals to the writer clock of the pass.
type timedRevealPublication struct {
	added int
	delay time.Duration
	// timed is false when no added item has a completion time. The delay is
	// then unknown.
	timed bool
}

func (service *Service) applyTimedRevealPass(
	ctx context.Context,
	transaction *store.CommandTx,
	input CompleteTimedRevealsInput,
) (command.Execution[Publication], timedRevealPublication, error) {
	// The clock is read after BEGIN IMMEDIATE holds the writer.
	now := service.now().UTC()
	if err := transaction.CheckPrizegivingResultAction(
		ctx, input.EventID, input.SessionID,
	); err != nil {
		if errors.Is(err, store.ErrEventNotActive) ||
			errors.Is(err, store.ErrPrizegivingNotLive) ||
			errors.Is(err, store.ErrSessionNotFound) {
			return command.Execution[Publication]{}, timedRevealPublication{}, errTimedRevealNotApplicable
		}
		return command.Execution[Publication]{}, timedRevealPublication{}, err
	}
	current, err := transaction.Results().LoadResultsPublication(
		ctx, input.EventID, store.ResultsPublicationPrizegiving, input.SessionID,
	)
	if err != nil {
		return command.Execution[Publication]{}, timedRevealPublication{}, err
	}
	published, changed, err := service.advancePrizegivingPublication(
		ctx, 0, transaction, input.EventID, input.SessionID, now,
		prizegivingPublicationTrigger{Reconcile: true},
	)
	if err != nil {
		return command.Execution[Publication]{}, timedRevealPublication{}, err
	}
	if !changed {
		return command.Execution[Publication]{}, timedRevealPublication{}, errTimedRevealNothing
	}
	added := addedItems(publicationFromStore(current), published)
	if len(added) == 0 {
		service.timedReveals.disagreement(ctx, input.EventID, input.SessionID)
		return command.Execution[Publication]{}, timedRevealPublication{}, errTimedRevealNothing
	}
	settled, err := transaction.Results().SettleTimedReveals(ctx, store.SettleTimedRevealsParams{
		EventID: input.EventID, SessionID: input.SessionID,
		Items: prizegivingItemRefInputs(added), ObservedAt: now,
	})
	if err != nil {
		return command.Execution[Publication]{}, timedRevealPublication{}, err
	}
	encoded, err := json.Marshal(published)
	if err != nil {
		return command.Execution[Publication]{}, timedRevealPublication{}, errors.New("encode timed Reveal publication outcome")
	}
	return command.Success(published, string(encoded)).
			WithAudit(store.AuditDetails{Note: "host user: " + timedRevealHostUser}),
		publicationDelay(settled, now), nil
}

// publicationDelay returns what one pass publishes at now: the added items
// and the time since the earliest completion among them.
func publicationDelay(added []store.PrizegivingStageState, now time.Time) timedRevealPublication {
	result := timedRevealPublication{added: len(added)}
	var earliest time.Time
	for _, state := range added {
		if state.RevealCompletedAt.IsZero() {
			continue
		}
		if earliest.IsZero() || state.RevealCompletedAt.Before(earliest) {
			earliest = state.RevealCompletedAt
		}
	}
	if earliest.IsZero() {
		return result
	}
	// A step back of the wall clock never records a negative delay.
	result.delay, result.timed = max(now.Sub(earliest), 0), true
	return result
}

// TimedRevealTelemetry holds the optional log, metric, and trace outputs
// of the timed Reveal passes and crew settlements.
type TimedRevealTelemetry struct {
	Logger         *slog.Logger
	MeterProvider  metric.MeterProvider
	TracerProvider trace.TracerProvider
}

// timedRevealTelemetry records passes and crew settlements. The zero value
// records nothing.
type timedRevealTelemetry struct {
	logger      *slog.Logger
	tracer      trace.Tracer
	passes      metric.Int64Counter
	delay       metric.Float64Histogram
	settlements metric.Int64Counter
	losses      metric.Int64Counter
}

// SetTimedRevealTelemetry sets the log, metric, and trace outputs of the
// timed Reveal passes. Call it before the Service is shared.
func (service *Service) SetTimedRevealTelemetry(config TimedRevealTelemetry) error {
	telemetry := timedRevealTelemetry{logger: config.Logger}
	if config.TracerProvider != nil {
		telemetry.tracer = config.TracerProvider.Tracer("github.com/dotwaffle/beamers/internal/results")
	}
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
		// A refused delay histogram does not stop the passes, as before the
		// delay moved here from the reconciler: the passes run without it.
		if telemetry.delay, err = meter.Float64Histogram(
			"beamers.program.timed_reveal.delay",
			metric.WithDescription("Time from the completion of a timed Reveal to its publication by a host pass."),
			metric.WithUnit("s"),
		); err != nil {
			telemetry.delay = nil
			if config.Logger != nil {
				config.Logger.Warn("timed Reveal delay metric unavailable; the passes run without it",
					slog.String("component", "program"), slog.String("error", err.Error()))
			}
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

// passTracer returns the tracer of the host passes. The span of a pass is a
// child of the span of its caller, if any: a crew command, or no parent for
// the reconciler.
func (telemetry timedRevealTelemetry) passTracer() trace.Tracer {
	if telemetry.tracer == nil {
		return tracenoop.NewTracerProvider().Tracer("")
	}
	return telemetry.tracer
}

// passEnded records the outcome of one host pass on its span and in the
// pass counter. An empty outcome is an error.
func (telemetry timedRevealTelemetry) passEnded(
	ctx context.Context,
	span trace.Span,
	caller TimedRevealCaller,
	outcome TimedRevealOutcome,
	err error,
) {
	if outcome == "" {
		outcome = "error"
	}
	span.SetAttributes(attribute.String("outcome", string(outcome)))
	if err != nil {
		span.SetStatus(codes.Error, "timed Reveal pass failed")
	}
	if telemetry.passes == nil {
		return
	}
	telemetry.passes.Add(context.WithoutCancel(ctx), 1, metric.WithAttributes(
		attribute.String("outcome", string(outcome)),
		attribute.String("caller", string(caller)),
	))
}

// published records the delay and the log of a pass that committed a
// publication.
func (telemetry timedRevealTelemetry) published(
	ctx context.Context,
	input CompleteTimedRevealsInput,
	commandID string,
	published timedRevealPublication,
) {
	ctx = context.WithoutCancel(ctx)
	if published.timed && telemetry.delay != nil {
		telemetry.delay.Record(ctx, published.delay.Seconds())
	}
	if telemetry.logger == nil {
		return
	}
	attributes := []slog.Attr{
		slog.String("component", "program"),
		slog.Int("event_id", input.EventID), slog.Int("session_id", input.SessionID),
		slog.String("caller", string(input.Caller)),
		slog.String("host_command_id", commandID),
		slog.Int("added", published.added),
	}
	if published.timed {
		attributes = append(attributes, slog.Duration("delay", published.delay))
	}
	telemetry.logger.LogAttrs(ctx, slog.LevelDebug, "timed Reveal published", attributes...)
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
			RevealCoveredUntil:   state.RevealCoveredUntil,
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
