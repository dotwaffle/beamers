package overrides

import (
	"context"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/store"
)

// RecoveryNoticeKind names what a recovery notice reports.
type RecoveryNoticeKind string

const (
	// AlertNotRecorded reports a degraded Emergency Alert that memory
	// accepted and did not clear, and that recovery recorded as refused or
	// as a command ID conflict. Storage has no row with its ID.
	AlertNotRecorded RecoveryNoticeKind = "AlertNotRecorded"
	// ClearNotRecorded reports a degraded clear that memory accepted and
	// that recovery recorded as refused or as a command ID conflict. A
	// clear refused with override_not_found gets it only when the same
	// recovery stored its alert.
	ClearNotRecorded RecoveryNoticeKind = "ClearNotRecorded"
	// AlertRecordedAsAnother reports a degraded Emergency Alert whose
	// command ID has a durable Command Receipt of an earlier success with
	// another Override ID. Recovery replayed that success, so the alert is
	// recorded with the ID in RecordedID, and its ID from memory names no
	// alert.
	AlertRecordedAsAnother RecoveryNoticeKind = "AlertRecordedAsAnother"
)

// outcomeNotFound is the refusal code of a clear whose alert storage did
// not hold when the clear was recorded. Such a clear gets only the warning
// log line, unless the same recovery stored its alert. A durable clear of
// a future ID can record this refusal before a degraded activation gets
// that ID, and recovery then replays the refusal for the identical
// degraded clear, so the alert stays active.
const outcomeNotFound = "override_not_found"

// RecoveryNotice reports one Emergency Alert command whose recorded
// outcome after a recovery differs from the outcome that memory accepted
// while storage was degraded. A notice states only what recovery recorded.
// It does not state the current state of the alert.
type RecoveryNotice struct {
	Kind RecoveryNoticeKind
	// Override is the alert, or its clear, as memory accepted it.
	Override Override
	// RecordedID is the durable Override ID of an AlertRecordedAsAnother
	// notice.
	RecordedID int
}

// drainedCommand is one command that memory accepted and that the current
// recovery drained, with its recorded outcome.
type drainedCommand struct {
	kind       degradedCommandKind
	outcome    Override
	superseded bool
	// durable is the recorded outcome: outcomeAccepted, outcomeConflict,
	// or a refusal code.
	durable string
	// recordedID is the durable Override ID of a superseded activation
	// whose replayed success has another ID, or zero.
	recordedID int
}

// noteDrained keeps pending for the notices of the current recovery, when
// memory accepted it. value and durable are the durable result and
// outcome of pending. It reads no storage: the notices come from the
// recorded outcome only.
func (service *Service) noteDrained(
	pending degradedCommand,
	value store.DisplayOverride,
	durable string,
	superseded bool,
) {
	if pending.memoryOutcome() != outcomeAccepted {
		return
	}
	drained := drainedCommand{
		kind: pending.kind, outcome: pending.outcome, superseded: superseded, durable: durable,
	}
	if superseded && pending.kind == degradedActivate && durable == outcomeAccepted &&
		value.ID != pending.outcome.ID {
		drained.recordedID = value.ID
	}
	service.degradedMu.Lock()
	defer service.degradedMu.Unlock()
	service.recoveryDrained = append(service.recoveryDrained, drained)
}

// recoveryNotices returns the notices of one recovery that drained the
// commands in drained. Each notice comes from a recorded outcome only:
//
//   - An activation that recovery recorded as a replayed success with
//     another ID gets AlertRecordedAsAnother, also when memory cleared it,
//     because the clear named the ID from memory.
//   - Another superseded activation gets AlertNotRecorded, unless memory
//     also cleared it. Displays did not show that alert at recovery.
//   - A superseded clear whose recorded outcome is command_id_conflict, or
//     a refusal code other than override_not_found, gets ClearNotRecorded.
//     The codes are override_revision_conflict, override_scope_denied,
//     override_invalid_input, producer_required, event_not_active, and
//     stage_message_configuration_revision_conflict.
//   - A superseded clear refused with override_not_found gets
//     ClearNotRecorded only when this recovery recorded the activation of
//     its alert as accepted with the same ID. Otherwise it gets only the
//     warning log line.
func recoveryNotices(drained []drainedCommand) []RecoveryNotice {
	cleared := make(map[int]bool)
	stored := make(map[int]bool)
	for _, item := range drained {
		switch {
		case item.kind == degradedClear:
			cleared[item.outcome.ID] = true
		case item.durable == outcomeAccepted && item.recordedID == 0:
			stored[item.outcome.ID] = true
		}
	}
	var notices []RecoveryNotice
	for _, item := range drained {
		if !item.superseded {
			continue
		}
		notice := RecoveryNotice{Override: item.outcome}
		switch {
		case item.kind == degradedActivate && item.recordedID != 0:
			notice.Kind = AlertRecordedAsAnother
			notice.RecordedID = item.recordedID
		case item.kind == degradedActivate && item.durable != outcomeAccepted &&
			!cleared[item.outcome.ID]:
			notice.Kind = AlertNotRecorded
		case item.kind == degradedClear && item.durable != outcomeAccepted &&
			(item.durable != outcomeNotFound || stored[item.outcome.ID]):
			notice.Kind = ClearNotRecorded
		default:
			continue
		}
		notices = append(notices, notice)
	}
	return notices
}

// RecoveryNotices returns the notices of the last recovery that drained a
// queue, for one Event and one actor. The next recovery that drains a
// queue replaces them. A process start removes them.
//
// The actor must hold the Emergency Alert capability in the Event, and
// the scope that the target of the alert resolves to now in durable
// storage. A notice whose target scope does not resolve is not given.
func (service *Service) RecoveryNotices(
	ctx context.Context,
	actor auth.Account,
	eventID int,
) []RecoveryNotice {
	identity := actor.Identity()
	if !authz.Holds(identity, eventID, authz.EmergencyAlert) {
		return nil
	}
	service.degradedMu.Lock()
	var candidates []RecoveryNotice
	for _, notice := range service.recoveryNotices {
		if notice.Override.EventID == eventID {
			candidates = append(candidates, notice)
		}
	}
	service.degradedMu.Unlock()
	var notices []RecoveryNotice
	for _, notice := range candidates {
		scope, err := service.storage.Displays().ResolveDisplayOverrideTargetScope(
			actor.Context(ctx), eventID, notice.Override.Target,
		)
		if err != nil || !authz.InScope(identity, scope) {
			continue
		}
		notices = append(notices, notice)
	}
	return notices
}
