package results

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/dotwaffle/beamers/internal/store"
)

// ErrTimedRevealSettlement means a crew command found completed timed
// Reveals that the host could not publish first. No receipt records the
// command, so the same command can be sent again.
var ErrTimedRevealSettlement = errors.New("timed Results are being published")

var (
	// errTimedRevealsDue means the crew command found outstanding work and
	// rolled back, so the host can publish it first.
	errTimedRevealsDue = errors.New("timed Reveals are due")
	// errTimedRevealInspection means a Cancel could not inspect outstanding
	// work.
	errTimedRevealInspection = errors.New("timed Reveal inspection failed")
)

// maxSettlementPasses is the number of host passes that one crew command
// lets run before it gives up.
const maxSettlementPasses = 3

// InspectionMode selects what RequireTimedRevealsSettled does when it
// cannot inspect the outstanding work.
type InspectionMode int

const (
	// InspectionReturn returns the inspection error unchanged.
	InspectionReturn InspectionMode = iota
	// InspectionFallback returns a sentinel that sends a Cancel to its final
	// attempt.
	InspectionFallback
)

// timedRevealsDueFault is a test seam. When it is set, TimedRevealsDue
// returns its result in place of the inspection.
var timedRevealsDueFault func() ([]ResultItemRef, error)

// TimedRevealsDue returns the progressive Result Items that a host pass
// would add to the publication of one Ceremony at now. It returns nothing
// when the Ceremony is not Live in the Active Event, has no Prizegiving
// plan, has a plan that is not Locked, or does not release progressively.
func (service *Service) TimedRevealsDue(
	ctx context.Context,
	transaction *store.CommandTx,
	eventID, sessionID int,
	now time.Time,
) ([]ResultItemRef, error) {
	if timedRevealsDueFault != nil {
		return timedRevealsDueFault()
	}
	if err := transaction.CheckPrizegivingResultAction(ctx, eventID, sessionID); err != nil {
		if errors.Is(err, store.ErrEventNotActive) ||
			errors.Is(err, store.ErrPrizegivingNotLive) ||
			errors.Is(err, store.ErrSessionNotFound) {
			return nil, nil
		}
		return nil, err
	}
	plan, err := transaction.Results().LoadPrizegivingPlan(ctx, eventID, sessionID)
	if errors.Is(err, store.ErrPrizegivingSession) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !plan.Locked || plan.ReleasePolicy != ResultsProgressiveOnReveal {
		return nil, nil
	}
	current, err := transaction.Results().LoadResultsPublication(
		ctx, eventID, store.ResultsPublicationPrizegiving, sessionID,
	)
	if err != nil {
		return nil, err
	}
	channel, err := transaction.LoadProgramChannelAt(ctx, eventID, sessionID, now)
	if err != nil {
		return nil, err
	}
	order := plan.Lock.PublicationOrder
	if current.Revision > 0 {
		order = current.Lock.PublicationOrder
	}
	return OutstandingProgressive(PublicationInput{
		Policy:  plan.ReleasePolicy,
		Order:   prizegivingItemRefs(order),
		States:  PrizegivingPublicationStates(channel.Items),
		Current: publicationFromStore(current),
	}), nil
}

// RequireTimedRevealsSettled refuses a crew command, with an unrecorded
// error that rolls it back, when the host must publish completed timed
// Reveals first. Call it before the first write of the command.
func (service *Service) RequireTimedRevealsSettled(
	ctx context.Context,
	transaction *store.CommandTx,
	eventID, sessionID int,
	now time.Time,
	mode InspectionMode,
) error {
	due, err := service.TimedRevealsDue(ctx, transaction, eventID, sessionID, now)
	if err != nil {
		if mode == InspectionFallback {
			return fmt.Errorf("%w: %w", errTimedRevealInspection, err)
		}
		return err
	}
	if len(due) > 0 {
		return errTimedRevealsDue
	}
	return nil
}

// SettleRequest names the crew command that SettleDue runs.
type SettleRequest struct {
	EventID, SessionID int
	// Caller names the crew command, for telemetry.
	Caller TimedRevealCaller
	// CommandID is the ID of the crew command, for logs.
	CommandID string
	// Final makes the command run one final attempt when the host passes
	// fail, when the pass limit is reached, when the time reserve is
	// reached, or when the inspection fails. Only Cancel sets it.
	Final bool
	// Reserve is the time that the final attempt keeps before the request
	// deadline. Zero means no reserve.
	Reserve time.Duration
	// MinimumPass is the least time that one host pass gets.
	MinimumPass time.Duration
}

// SettleDue runs one crew command. When the command finds completed timed
// Reveals and rolls back, SettleDue lets the host publish them and runs the
// command again, at most three passes and a fourth check. attempt(true) is
// the final attempt of a Cancel, which must not refuse for outstanding
// work.
//
// SettleDue never wraps a host error, because a recorded host refusal
// would then look like a recorded refusal of the crew command.
func SettleDue[T any](
	ctx context.Context,
	service *Service,
	request SettleRequest,
	attempt func(final bool) (T, error),
) (T, error) {
	var zero T
	passes := 0
	var outcome string
	for {
		value, err := attempt(false)
		if errors.Is(err, errTimedRevealInspection) && request.Final {
			service.timedReveals.inspectionFailure(ctx, request, err)
			outcome = "inspection_error"
			break
		}
		if !errors.Is(err, errTimedRevealsDue) {
			if passes > 0 {
				service.timedReveals.settlement(ctx, request.Caller, "settled")
			}
			return value, err
		}
		if cause := context.Cause(ctx); cause != nil {
			return zero, cause
		}
		if passes >= maxSettlementPasses {
			outcome = "exhausted"
			break
		}
		requestDeadline, limited := ctx.Deadline()
		passDeadline, reserved := request.passDeadline(requestDeadline, limited, time.Now())
		if !reserved {
			outcome = "reserve_reached"
			break
		}
		passes++
		if _, hostCommandID, passErr := service.completeTimedReveals(ctx, CompleteTimedRevealsInput{
			EventID: request.EventID, SessionID: request.SessionID,
			Deadline: passDeadline, Caller: request.Caller,
		}); passErr != nil {
			service.timedReveals.hostError(ctx, request, hostCommandID, passErr)
			outcome = "host_error"
			break
		}
	}
	service.timedReveals.settlement(ctx, request.Caller, outcome)
	// A caller whose request ended gets its own cause, so a deadline maps
	// to deadline_exceeded and not to the settlement error.
	if err := requestEnded(ctx); err != nil {
		return zero, err
	}
	if !request.Final {
		return zero, ErrTimedRevealSettlement
	}
	return attempt(true)
}

// requestEnded returns the cause of an ended request. A pass that shares
// the deadline of the request can end on its own timer before ctx reports
// the end, so a deadline that has passed counts as ended.
func requestEnded(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// passDeadline returns the deadline of the next host pass at now, for a
// request whose deadline is deadline when limited is true. It reports false
// when the time to the request deadline is less than the reserve and one
// minimum pass.
func (request SettleRequest) passDeadline(deadline time.Time, limited bool, now time.Time) (time.Time, bool) {
	if !limited || request.Reserve == 0 {
		return time.Time{}, true
	}
	if deadline.Sub(now) < request.Reserve+request.MinimumPass {
		return time.Time{}, false
	}
	return deadline.Add(-request.Reserve), true
}

// RecordCancelLoss records the completed Results that an applied Cancel
// leaves unpublished. known is false when the Cancel could not inspect
// them; the count is then unknown, never zero. A known empty set records
// nothing.
func (service *Service) RecordCancelLoss(
	ctx context.Context,
	eventID, sessionID int,
	commandID string,
	items []ResultItemRef,
	known bool,
) {
	if known && len(items) == 0 {
		return
	}
	telemetry := service.timedReveals
	count := int64(len(items))
	if !known {
		count = 1
	}
	if telemetry.losses != nil {
		telemetry.losses.Add(context.WithoutCancel(ctx), count, metric.WithAttributes(
			attribute.Bool("known", known),
		))
	}
	if telemetry.logger == nil {
		return
	}
	attributes := []slog.Attr{
		slog.String("component", "program"),
		slog.Int("event_id", eventID), slog.Int("session_id", sessionID),
		slog.String("command_id", commandID),
	}
	if known {
		identities := make([]string, 0, len(items))
		for _, item := range items {
			identities = append(identities, fmt.Sprintf("%s/%d/%s", item.Kind, item.CompetitionSessionID, item.AwardKey))
		}
		attributes = append(attributes,
			slog.Int("count", len(items)), slog.Any("identities", identities),
		)
	} else {
		attributes = append(attributes, slog.String("count", "unknown"))
	}
	telemetry.logger.LogAttrs(
		ctx, slog.LevelWarn, "Cancel left completed timed Results unpublished", attributes...,
	)
}

func (telemetry timedRevealTelemetry) settlement(
	ctx context.Context,
	caller TimedRevealCaller,
	outcome string,
) {
	if telemetry.settlements == nil {
		return
	}
	telemetry.settlements.Add(context.WithoutCancel(ctx), 1, metric.WithAttributes(
		attribute.String("command", string(caller)),
		attribute.String("outcome", outcome),
	))
}

// hostError logs a failed host pass of a crew command. command_id names
// the crew command, and host_command_id names the pass. The pass has no
// command ID when its caller ended before the pass began.
func (telemetry timedRevealTelemetry) hostError(
	ctx context.Context,
	request SettleRequest,
	hostCommandID string,
	err error,
) {
	if telemetry.logger == nil {
		return
	}
	telemetry.logger.LogAttrs(
		ctx, slog.LevelWarn, "host pass failed inside a crew command",
		slog.String("component", "program"),
		slog.String("command", string(request.Caller)),
		slog.String("command_id", request.CommandID),
		slog.String("host_command_id", hostCommandID),
		slog.String("error_class", TimedRevealErrorClass(err)),
	)
}

func (telemetry timedRevealTelemetry) inspectionFailure(
	ctx context.Context,
	request SettleRequest,
	err error,
) {
	if telemetry.logger == nil {
		return
	}
	telemetry.logger.LogAttrs(
		ctx, slog.LevelWarn, "Cancel could not inspect timed Reveals",
		slog.String("component", "program"),
		slog.String("command_id", request.CommandID),
		slog.String("error_class", TimedRevealErrorClass(err)),
	)
}

// TimedRevealErrorClass returns the log class of an error of a host pass
// or an inspection.
func TimedRevealErrorClass(err error) string {
	switch {
	case errors.Is(err, store.ErrCommandConflict):
		return "command_conflict"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	case errors.Is(err, store.ErrTimedRevealFloor):
		return "disagreement"
	case err != nil:
		return "storage"
	default:
		return "other"
	}
}
