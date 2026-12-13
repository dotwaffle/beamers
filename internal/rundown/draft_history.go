package rundown

import (
	"context"
	"slices"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/store"
)

// DraftHistoryEntry is one Draft Change with what Draft Revert can do with
// it.
type DraftHistoryEntry struct {
	Change DraftChange `json:"change"`
	// Reversible means the change records a prior value.
	Reversible bool `json:"reversible"`
	// Revertible means Revert can restore the prior value: the change is
	// reversible and its fact has an Effective or Published change, which
	// the store requires as current evidence.
	Revertible bool `json:"revertible"`
}

// DraftHistory is every Draft Change of an Event, newest first.
type DraftHistory struct {
	DraftRevision int                 `json:"draft_revision"`
	Changes       []DraftHistoryEntry `json:"changes"`
}

// draftFactKey identifies one Draft fact.
type draftFactKey struct {
	targetType string
	targetID   int
	factKey    string
}

// DraftHistory returns every Draft Change of the Event, newest first.
func (queries *Queries) DraftHistory(
	ctx context.Context,
	actor auth.Account,
	eventID int,
) (DraftHistory, error) {
	if !canReadEvent(actor, eventID) {
		return DraftHistory{}, ErrEventAccessDenied
	}
	state, err := queries.storage.Rundown().LoadDraftHistoryState(actor.Context(ctx), eventID)
	if err != nil {
		return DraftHistory{}, err
	}
	return formDraftHistory(state)
}

func formDraftHistory(state store.PublishState) (DraftHistory, error) {
	current := make(map[draftFactKey]bool, len(state.Changes))
	for _, change := range state.Changes {
		if change.Status == "Effective" || change.Status == "Published" {
			current[draftFactKey{change.TargetType, change.TargetID, change.FactKey}] = true
		}
	}
	history := DraftHistory{
		DraftRevision: state.DraftRevision,
		Changes:       make([]DraftHistoryEntry, 0, len(state.Changes)),
	}
	for _, change := range slices.Backward(state.Changes) {
		visible, err := visibleDraftChange(change)
		if err != nil {
			return DraftHistory{}, err
		}
		reversible := visible.PreviousValueJSON != "" && visible.PreviousValueJSON != "null"
		history.Changes = append(history.Changes, DraftHistoryEntry{
			Change: visible, Reversible: reversible,
			Revertible: reversible && current[draftFactKey{change.TargetType, change.TargetID, change.FactKey}],
		})
	}
	return history, nil
}
