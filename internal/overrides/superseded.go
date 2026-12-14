package overrides

import (
	"context"
	"errors"
	"log/slog"

	"github.com/dotwaffle/beamers/internal/store"
)

// Names of the outcome of a degraded command, other than a rejection code.
const (
	outcomeAccepted = "accepted"
	outcomeConflict = "command_id_conflict"
	outcomeRejected = "rejected"
)

// memoryOutcome names the outcome that memory accepted for the command.
func (pending degradedCommand) memoryOutcome() string {
	switch {
	case pending.conflict:
		return outcomeConflict
	case pending.rejection.Code != "":
		return pending.rejection.Code
	default:
		return outcomeAccepted
	}
}

// durableOutcome names the outcome that the durable record of a drained
// command holds. err is the result of its persist.
func durableOutcome(err error) string {
	if err == nil {
		return outcomeAccepted
	}
	if errors.Is(err, ErrCommandConflict) {
		return outcomeConflict
	}
	if rejection, rejected := overrideRejection(err); rejected {
		return rejection.Code
	}
	return outcomeRejected
}

// supersededOutcome compares the outcome that memory accepted for pending
// with the durable record of its drained persist. value and err are the
// result of the persist. It reports whether the durable record differs.
// An accepted command differs also when the durable record holds another
// Override ID or revision.
func supersededOutcome(
	pending degradedCommand,
	value store.DisplayOverride,
	err error,
) (memory, durable string, superseded bool) {
	memory, durable = pending.memoryOutcome(), durableOutcome(err)
	if memory != durable {
		return memory, durable, true
	}
	return memory, durable, durable == outcomeAccepted &&
		(value.ID != pending.outcome.ID || value.Revision != pending.outcome.Revision)
}

// logSupersededOutcome logs one line for a drained command whose durable
// record differs from the outcome that memory accepted. The durable record
// wins, and the line is the evidence of what memory accepted.
func (service *Service) logSupersededOutcome(
	ctx context.Context,
	pending degradedCommand,
	value store.DisplayOverride,
	err error,
) {
	memory, durable, superseded := supersededOutcome(pending, value, err)
	if !superseded {
		return
	}
	attributes := []slog.Attr{
		slog.String("component", "overrides"),
		slog.String("command_id", pending.identity.CommandID),
		slog.String("action", pending.identity.Action),
		slog.String("memory_outcome", memory),
		slog.String("durable_outcome", durable),
	}
	if pending.outcome.ID != 0 {
		attributes = append(attributes, slog.Int("override_id", pending.outcome.ID))
	}
	if durable == outcomeAccepted && value.ID != pending.outcome.ID {
		attributes = append(attributes, slog.Int("durable_override_id", value.ID))
	}
	service.telemetry.logger.LogAttrs(context.WithoutCancel(ctx), slog.LevelWarn,
		"a durable record superseded the outcome of a degraded Emergency Alert command",
		attributes...)
}
