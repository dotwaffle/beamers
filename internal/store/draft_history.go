package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/draftchange"
	"github.com/dotwaffle/beamers/ent/lane"
	"github.com/dotwaffle/beamers/ent/location"
	"github.com/dotwaffle/beamers/ent/predicate"
	"github.com/dotwaffle/beamers/ent/rundown"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessiondraft"
	"github.com/dotwaffle/beamers/ent/track"
)

// ErrDraftChangeIrreversible means a Draft change records no prior value,
// so Discard and Revert cannot restore one. A creation is such a change.
var ErrDraftChangeIrreversible = errors.New("draft change has no reversible fact evidence")

// DraftHistoryParams identifies one revision-bound history operation.
type DraftHistoryParams struct {
	EventID, ActorAccountID, ExpectedDraftRevision int
	ChangeIDs                                      []int
	Now                                            time.Time
}

// DiscardDraftChanges restores effective facts to their recorded prior values.
func (transaction *CommandTx) DiscardDraftChanges(ctx context.Context, params DraftHistoryParams) (EditDraftResult, error) {
	if err := requireActor(ctx, "CommandTx.DiscardDraftChanges"); err != nil {
		return EditDraftResult{}, err
	}

	return transaction.changeDraftHistory(ctx, params, false)
}

// RevertDraftChange appends effective inverse facts from one historical change.
func (transaction *CommandTx) RevertDraftChange(ctx context.Context, params DraftHistoryParams) (EditDraftResult, error) {
	if err := requireActor(ctx, "CommandTx.RevertDraftChange"); err != nil {
		return EditDraftResult{}, err
	}

	return transaction.changeDraftHistory(ctx, params, true)
}

func (transaction *CommandTx) changeDraftHistory(ctx context.Context, params DraftHistoryParams, revert bool) (EditDraftResult, error) {
	current, err := transaction.transaction.Rundown.Query().Where(
		rundown.EventIDEQ(params.EventID), rundown.DraftRevisionEQ(params.ExpectedDraftRevision),
	).Only(ctx)
	if ent.IsNotFound(err) {
		return EditDraftResult{}, ErrDraftRevisionConflict
	}
	if err != nil {
		return EditDraftResult{}, opaqueError("load Rundown history revision", err)
	}
	query := transaction.transaction.DraftChange.Query().Where(
		draftchange.EventIDEQ(params.EventID), draftchange.IDIn(params.ChangeIDs...),
	)
	if !revert {
		query = query.Where(draftchange.StatusEQ(draftchange.StatusEffective))
	}
	changes, err := query.Order(ent.Asc(draftchange.FieldID)).All(ctx)
	if err != nil {
		return EditDraftResult{}, opaqueError("load Draft history changes", err)
	}
	if len(changes) != len(params.ChangeIDs) {
		return EditDraftResult{}, ErrDraftRevisionConflict
	}
	// The command records a rule refusal together with the writes made
	// before it, so the rule check runs before the first write.
	if ruleErr := transaction.validateHistorySessions(ctx, changes); ruleErr != nil {
		return EditDraftResult{}, ruleErr
	}
	nextRevision := current.DraftRevision + 1
	updated, err := transaction.transaction.Rundown.UpdateOneID(current.ID).
		Where(rundown.DraftRevisionEQ(current.DraftRevision)).SetDraftRevision(nextRevision).Save(ctx)
	if ent.IsNotFound(err) {
		return EditDraftResult{}, ErrDraftRevisionConflict
	}
	if err != nil {
		return EditDraftResult{}, opaqueError("advance Draft history revision", err)
	}
	_ = updated
	edit, err := transaction.transaction.DraftEdit.Create().SetEventID(params.EventID).
		SetActorAccountID(params.ActorAccountID).SetRevision(nextRevision).SetCreatedAt(params.Now).Save(ctx)
	if err != nil {
		return EditDraftResult{}, opaqueError("record Draft history edit", err)
	}
	result := EditDraftResult{DraftRevision: nextRevision}
	sessionIDs := make(map[int]struct{})
	for _, change := range changes {
		if change.TargetType == draftTargetSession {
			sessionIDs[change.TargetID] = struct{}{}
		}
		before, beforeErr := reversibleBefore(change)
		if beforeErr != nil {
			return EditDraftResult{}, beforeErr
		}
		if currentErr := transaction.requireCurrentDraftEvidence(ctx, change); currentErr != nil {
			return EditDraftResult{}, currentErr
		}
		// The inverse records the value that the Draft holds now, which a
		// Live Detail Correction can have set without Effective evidence.
		currentFact, currentErr := transaction.draftFacts().value(ctx, change.TargetType, change.TargetID, change.FactKey)
		if currentErr != nil {
			return EditDraftResult{}, currentErr
		}
		if applyErr := transaction.draftFacts().apply(ctx, change.TargetType, change.TargetID, change.FactKey, before); applyErr != nil {
			return EditDraftResult{}, applyErr
		}
		if !revert {
			changed, updateErr := transaction.transaction.DraftChange.UpdateOne(change).SetStatus(draftchange.StatusDiscarded).Save(ctx)
			if updateErr != nil {
				return EditDraftResult{}, opaqueError("mark Draft change Discarded", updateErr)
			}
			if reactivateErr := transaction.reactivateSupersededDraftFact(ctx, change); reactivateErr != nil {
				return EditDraftResult{}, reactivateErr
			}
			result.Changes = append(result.Changes, draftChangeResult(changed))
			continue
		}
		inverse, inverseErr := transaction.recordNamedFactChange(ctx, EditDraftParams{
			EventID: params.EventID, ActorAccountID: params.ActorAccountID, Now: params.Now,
		}, edit.ID, nextRevision, "Revert"+change.TargetType, change.TargetType, change.TargetID, change.FactKey,
			currentFact, before)
		if inverseErr != nil {
			return EditDraftResult{}, inverseErr
		}
		if dependencyErr := transaction.restoreMembershipDependency(ctx, inverse, before); dependencyErr != nil {
			return EditDraftResult{}, dependencyErr
		}
		baseline, baselineErr := transaction.publishedDraftFact(ctx, change)
		if baselineErr != nil {
			return EditDraftResult{}, baselineErr
		}
		if len(baseline) > 0 && bytes.Equal(baseline, before) {
			inverse, inverseErr = transaction.transaction.DraftChange.UpdateOne(inverse).
				SetStatus(draftchange.StatusReverted).Save(ctx)
			if inverseErr != nil {
				return EditDraftResult{}, opaqueError("mark baseline Draft Revert", inverseErr)
			}
		}
		result.Changes = append(result.Changes, draftChangeResult(inverse))
	}
	for sessionID := range sessionIDs {
		if validationErr := transaction.requireRestoredSessionDraft(ctx, sessionID); validationErr != nil {
			return EditDraftResult{}, validationErr
		}
	}
	return result, nil
}

// reversibleBefore returns the value that a change replaced. A change
// without one, such as a creation, cannot be restored.
func reversibleBefore(change *ent.DraftChange) (json.RawMessage, error) {
	var evidence struct {
		Before json.RawMessage `json:"before"`
	}
	if err := json.Unmarshal([]byte(change.PayloadJSON), &evidence); err != nil ||
		len(evidence.Before) == 0 || string(evidence.Before) == "null" {
		return nil, ErrDraftChangeIrreversible
	}
	return evidence.Before, nil
}

// historyProspect is a Session Draft as Revert or Discard leaves it.
type historyProspect struct {
	sessionID int
	title     string
	facts     sessionFacts
}

// historySessionProspects applies the restored value of each selected
// Session change, in ID order as the writes do, to the stored Session
// Draft. It returns the Sessions in the order that the changes first name
// them.
func historySessionProspects(
	changes []*ent.DraftChange,
	loadSession func(sessionID int) (sessionFacts, error),
) ([]*historyProspect, error) {
	byID := make(map[int]*historyProspect)
	prospects := make([]*historyProspect, 0)
	for _, change := range changes {
		if change.TargetType != draftTargetSession {
			continue
		}
		before, err := reversibleBefore(change)
		if err != nil {
			return nil, err
		}
		prospect, loaded := byID[change.TargetID]
		if !loaded {
			facts, loadErr := loadSession(change.TargetID)
			if loadErr != nil {
				return nil, loadErr
			}
			prospect = &historyProspect{sessionID: change.TargetID, title: facts.title, facts: facts}
			byID[change.TargetID] = prospect
			prospects = append(prospects, prospect)
		}
		if applyErr := prospect.facts.apply(change.FactKey, before); applyErr != nil {
			return nil, applyErr
		}
	}
	return prospects, nil
}

// validateHistorySessions refuses a Revert or Discard that would leave a
// Session Draft that breaks the Session rules, with the error that a
// Draft edit gives. It writes nothing.
func (transaction *CommandTx) validateHistorySessions(ctx context.Context, changes []*ent.DraftChange) error {
	prospects, err := historySessionProspects(changes, func(sessionID int) (sessionFacts, error) {
		return transaction.loadSessionDraftFacts(ctx, sessionID)
	})
	if err != nil {
		return err
	}
	for _, prospect := range prospects {
		if ruleErr := sessionRuleError(prospect.sessionID, "", prospect.title, prospect.facts.rules()); ruleErr != nil {
			return ruleErr
		}
	}
	return nil
}

// requireRestoredSessionDraft checks a Session Draft after Revert or
// Discard wrote it. The check before the writes refuses a rule breach, so
// a breach here means that the two disagree. The error is opaque, so the
// command rolls back and records nothing.
func (transaction *CommandTx) requireRestoredSessionDraft(ctx context.Context, sessionID int) error {
	facts, err := transaction.loadSessionDraftFacts(ctx, sessionID)
	if err != nil {
		return opaqueError("load restored Session Draft", err)
	}
	if ruleErr := sessionRuleError(sessionID, "", facts.title, facts.rules()); ruleErr != nil {
		return opaqueError("check restored Session Draft", ruleErr)
	}
	return nil
}

// loadSessionDraftFacts loads one Session Draft with its Lane and
// Location IDs.
func (transaction *CommandTx) loadSessionDraftFacts(ctx context.Context, sessionID int) (sessionFacts, error) {
	state, err := transaction.transaction.SessionDraft.Query().Where(sessiondraft.SessionIDEQ(sessionID)).Only(ctx)
	if ent.IsNotFound(err) {
		return sessionFacts{}, ErrDraftReference
	}
	if err != nil {
		return sessionFacts{}, opaqueError("load Session Draft", err)
	}
	laneIDs, err := state.QueryLanes().IDs(ctx)
	if err != nil {
		return sessionFacts{}, opaqueError("load Session Draft Lanes", err)
	}
	locationIDs, err := state.QueryLocations().IDs(ctx)
	if err != nil {
		return sessionFacts{}, opaqueError("load Session Draft Locations", err)
	}
	return sessionFactsOfDraft(state, laneIDs, locationIDs, nil), nil
}

func (transaction *CommandTx) restoreMembershipDependency(ctx context.Context, inverse *ent.DraftChange, restored json.RawMessage) error {
	family, encodedID, membership := strings.Cut(inverse.FactKey, ":")
	if !membership {
		return nil
	}
	var present bool
	if err := json.Unmarshal(restored, &present); err != nil {
		return errors.New("decode restored Draft membership")
	}
	if !present {
		return nil
	}
	targetType := map[string]string{"lanes": "Lane", "locations": "Location", "tracks": "Track"}[family]
	if targetType == "" {
		return errors.New("unsupported restored Draft membership")
	}
	targetID, err := strconv.Atoi(encodedID)
	if err != nil {
		return errors.New("decode restored Draft membership target")
	}
	creation, err := transaction.transaction.DraftChange.Query().Where(
		draftchange.EventIDEQ(inverse.EventID), draftchange.TargetTypeEQ(targetType), draftchange.TargetIDEQ(targetID),
		draftchange.FactKeyEQ("entity"), draftchange.StatusEQ(draftchange.StatusEffective),
	).Only(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return opaqueError("load restored membership dependency", err)
	}
	return transaction.createDraftDependency(ctx, inverse.ID, creation.ID)
}

// reactivateSupersededDraftFact makes the change that a Discard restores
// Effective again, so the Effective change of the fact describes the
// restored Draft value. A Discard restores the before value of the
// discarded change. When that value is the Published value, no change is
// reactivated. Otherwise the newest superseded change recorded before the
// discarded change, in (revision, ID) order, is reactivated, but only when
// its after value is the restored value: a superseded change from before a
// Publish, a Revert, or a Live Detail Correction describes an older Draft
// value.
func (transaction *CommandTx) reactivateSupersededDraftFact(ctx context.Context, discarded *ent.DraftChange) error {
	var restored struct {
		Before json.RawMessage `json:"before"`
	}
	if err := json.Unmarshal([]byte(discarded.PayloadJSON), &restored); err != nil {
		return errors.New("decode discarded Draft fact evidence")
	}
	baseline, err := transaction.publishedDraftFact(ctx, discarded)
	if err != nil {
		return err
	}
	if len(baseline) > 0 && bytes.Equal(baseline, restored.Before) {
		return nil
	}
	prior, err := transaction.transaction.DraftChange.Query().Where(
		draftchange.EventIDEQ(discarded.EventID), draftchange.TargetTypeEQ(discarded.TargetType),
		draftchange.TargetIDEQ(discarded.TargetID), draftchange.FactKeyEQ(discarded.FactKey),
		draftchange.StatusEQ(draftchange.StatusSuperseded), recordedBefore(discarded),
	).Order(ent.Desc(draftchange.FieldRevision), ent.Desc(draftchange.FieldID)).First(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return opaqueError("load superseded Draft fact", err)
	}
	var evidence struct {
		After json.RawMessage `json:"after"`
	}
	if err = json.Unmarshal([]byte(prior.PayloadJSON), &evidence); err != nil {
		return errors.New("decode superseded Draft fact evidence")
	}
	if !bytes.Equal(evidence.After, restored.Before) {
		return nil
	}
	if _, err = transaction.transaction.DraftChange.UpdateOne(prior).SetStatus(draftchange.StatusEffective).Save(ctx); err != nil {
		return opaqueError("reactivate superseded Draft fact", err)
	}
	return nil
}

// recordedBefore selects the Draft changes recorded before the change, in
// (revision, ID) order. One Draft edit can record several changes of one
// fact, and they share its revision.
func recordedBefore(change *ent.DraftChange) predicate.DraftChange {
	return draftchange.Or(
		draftchange.RevisionLT(change.Revision),
		draftchange.And(draftchange.RevisionEQ(change.Revision), draftchange.IDLT(change.ID)),
	)
}

func (transaction *CommandTx) publishedDraftFact(ctx context.Context, selected *ent.DraftChange) (json.RawMessage, error) {
	if selected.TargetType == draftTargetSession {
		identity, identityErr := transaction.transaction.Session.Get(ctx, selected.TargetID)
		if identityErr != nil && !ent.IsNotFound(identityErr) {
			return nil, opaqueError("load corrected Session Draft baseline", identityErr)
		}
		if identityErr == nil {
			var corrected *string
			switch selected.FactKey {
			case draftFactTitle:
				corrected = identity.CorrectedTitle
			case draftFactSpeaker:
				corrected = identity.CorrectedSpeaker
			case draftFactPublicDetails:
				corrected = identity.CorrectedPublicDetails
			}
			if corrected != nil {
				encoded, encodeErr := json.Marshal(*corrected)
				if encodeErr != nil {
					return nil, errors.New("encode corrected Session Draft baseline")
				}
				return encoded, nil
			}
		}
	}
	published, err := transaction.transaction.DraftChange.Query().Where(
		draftchange.EventIDEQ(selected.EventID), draftchange.TargetTypeEQ(selected.TargetType),
		draftchange.TargetIDEQ(selected.TargetID), draftchange.FactKeyEQ(selected.FactKey),
		draftchange.StatusEQ(draftchange.StatusPublished),
	).Order(ent.Desc(draftchange.FieldPublishedRevision), ent.Desc(draftchange.FieldID)).First(ctx)
	if ent.IsNotFound(err) {
		creation, creationErr := transaction.transaction.DraftChange.Query().Where(
			draftchange.EventIDEQ(selected.EventID), draftchange.TargetTypeEQ(selected.TargetType),
			draftchange.TargetIDEQ(selected.TargetID), draftchange.FactKeyEQ("entity"),
			draftchange.StatusEQ(draftchange.StatusPublished),
		).First(ctx)
		if ent.IsNotFound(creationErr) {
			return nil, nil
		}
		if creationErr != nil {
			return nil, opaqueError("load Published creation evidence", creationErr)
		}
		return transaction.draftFacts().creationValue(creation, selected.FactKey)
	}
	if err != nil {
		return nil, opaqueError("load Published Draft fact evidence", err)
	}
	var evidence struct {
		After json.RawMessage `json:"after"`
	}
	if err = json.Unmarshal([]byte(published.PayloadJSON), &evidence); err != nil {
		return nil, errors.New("decode Published Draft fact evidence")
	}
	return evidence.After, nil
}

func (facts rundownDraftFacts) creationValue(creation *ent.DraftChange, factKey string) (json.RawMessage, error) {
	if err := facts.validate(creation.TargetType, factKey); err != nil {
		return nil, err
	}
	var value any
	switch creation.TargetType {
	case "Location":
		var input LocationDraftCreate
		if err := changeAfter(creation, &input); err != nil {
			return nil, err
		}
		if factKey == "name" {
			value = input.Name
		}
	case "Lane":
		var input LaneDraftCreate
		if err := changeAfter(creation, &input); err != nil {
			return nil, err
		}
		switch factKey {
		case "name":
			value = input.Name
		case "location":
			value = input.Location.ID
		}
	case "Track":
		var input TrackDraftCreate
		if err := changeAfter(creation, &input); err != nil {
			return nil, err
		}
		if factKey == "name" {
			value = input.Name
		}
	case "Session":
		var input SessionDraftCreate
		if err := changeAfter(creation, &input); err != nil {
			return nil, err
		}
		family, encodedID, membership := strings.Cut(factKey, ":")
		if membership {
			id, parseErr := strconv.Atoi(encodedID)
			if parseErr != nil {
				return nil, errors.New("decode Published membership fact key")
			}
			switch family {
			case "lanes":
				value = slices.Contains(targetIDs(input.Lanes), id)
			case "locations":
				value = slices.Contains(targetIDs(input.Locations), id)
			case "tracks":
				value = slices.Contains(targetIDs(input.Tracks), id)
			}
		}
		if !membership {
			switch factKey {
			case "title":
				value = input.Title
			case "speaker":
				value = input.Speaker
			case "type":
				value = input.Type
			case "audience_visibility":
				value = input.AudienceVisibility
			case "public_details":
				value = input.PublicDetails
			case "crew_notes":
				value = input.CrewNotes
			case "planned_start":
				value = input.PlannedStart
			case "planned_end":
				value = input.PlannedEnd
			case "timing_policy":
				value = input.TimingPolicy
			case "minimum_duration":
				value = input.MinimumDurationSeconds
			case "start_boundary":
				value = input.StartBoundary
			case "end_boundary":
				value = input.EndBoundary
			case "upload_deadline":
				value = input.UploadDeadline
			case "submission_deadline":
				value = input.SubmissionDeadline
			case "entry_default_disposition":
				value = input.EntryDefaultDisposition
			case "lanes":
				value = targetIDs(input.Lanes)
			case "locations":
				value = targetIDs(input.Locations)
			case "tracks":
				value = targetIDs(input.Tracks)
			}
		}
	}
	if value == nil {
		return nil, errors.New("unsupported Published creation fact")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("encode Published creation fact")
	}
	return encoded, nil
}

// requireCurrentDraftEvidence refuses a history operation on a fact that
// has no Effective or Published change.
func (transaction *CommandTx) requireCurrentDraftEvidence(ctx context.Context, selected *ent.DraftChange) error {
	exists, err := transaction.transaction.DraftChange.Query().Where(
		draftchange.EventIDEQ(selected.EventID), draftchange.TargetTypeEQ(selected.TargetType),
		draftchange.TargetIDEQ(selected.TargetID), draftchange.FactKeyEQ(selected.FactKey),
		draftchange.StatusIn(draftchange.StatusEffective, draftchange.StatusPublished),
	).Exist(ctx)
	if err != nil {
		return opaqueError("load current Draft fact evidence", err)
	}
	if !exists {
		return errors.New("draft fact has no current evidence")
	}
	return nil
}

// value returns the materialized Draft value of one fact, encoded as a
// Draft edit records it.
func (facts rundownDraftFacts) value(ctx context.Context, targetType string, targetID int, factKey string) (json.RawMessage, error) {
	if err := facts.validate(targetType, factKey); err != nil {
		return nil, err
	}
	client := facts.transaction.transaction
	var value any
	switch targetType {
	case draftTargetLocation:
		state, err := client.Location.Query().Where(location.IDEQ(targetID)).QueryDraft().Only(ctx)
		if err != nil {
			return nil, ErrDraftReference
		}
		value = state.Name
	case draftTargetTrack:
		state, err := client.Track.Query().Where(track.IDEQ(targetID)).QueryDraft().Only(ctx)
		if err != nil {
			return nil, ErrDraftReference
		}
		value = state.Name
	case draftTargetLane:
		state, err := client.Lane.Query().Where(lane.IDEQ(targetID)).QueryDraft().Only(ctx)
		if err != nil {
			return nil, ErrDraftReference
		}
		switch factKey {
		case draftFactName:
			value = state.Name
		case draftFactLocation:
			value = state.LocationID
		}
	case draftTargetSession:
		state, err := client.Session.Query().Where(session.IDEQ(targetID)).QueryDraft().Only(ctx)
		if err != nil {
			return nil, ErrDraftReference
		}
		value, err = sessionDraftValue(ctx, state, factKey)
		if err != nil {
			return nil, err
		}
	}
	if value == nil {
		return nil, errors.New("unsupported current Draft fact")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("encode current Draft fact")
	}
	return encoded, nil
}

// sessionDraftValue returns one fact of a Session Draft with the Go type
// that a Draft edit records for it.
func sessionDraftValue(ctx context.Context, state *ent.SessionDraft, factKey string) (any, error) {
	family, encodedID, membership := strings.Cut(factKey, ":")
	var ids []int
	var err error
	switch family {
	case draftFactLanes:
		ids, err = state.QueryLanes().IDs(ctx)
	case draftFactLocations:
		ids, err = state.QueryLocations().IDs(ctx)
	case draftFactTracks:
		ids, err = state.QueryTracks().IDs(ctx)
	}
	if err != nil {
		return nil, opaqueError("load Session Draft memberships", err)
	}
	if membership {
		id, parseErr := strconv.Atoi(encodedID)
		if parseErr != nil {
			return nil, errors.New("decode Draft membership fact key")
		}
		return slices.Contains(ids, id), nil
	}
	switch factKey {
	case draftFactLanes, draftFactLocations, draftFactTracks:
		return ids, nil
	case draftFactTitle:
		return state.Title, nil
	case draftFactSpeaker:
		return state.Speaker, nil
	case draftFactType:
		return string(state.Type), nil
	case draftFactAudienceVisibility:
		return string(state.AudienceVisibility), nil
	case draftFactPublicDetails:
		return state.PublicDetails, nil
	case draftFactCrewNotes:
		return state.CrewNotes, nil
	case draftFactPlannedStart:
		return state.PlannedStart, nil
	case draftFactPlannedEnd:
		return state.PlannedEnd, nil
	case draftFactTimingPolicy:
		return string(state.TimingPolicy), nil
	case draftFactMinimumDuration:
		return state.MinimumDurationSeconds, nil
	case draftFactStartBoundary:
		return string(state.StartBoundary), nil
	case draftFactEndBoundary:
		return string(state.EndBoundary), nil
	case "upload_deadline":
		return state.UploadDeadline, nil
	case "submission_deadline":
		return state.SubmissionDeadline, nil
	case "entry_default_disposition":
		return string(state.EntryDefaultDisposition), nil
	default:
		return nil, errors.New("unsupported current Session Draft fact")
	}
}

func (facts rundownDraftFacts) apply(ctx context.Context, targetType string, targetID int, factKey string, encoded json.RawMessage) error {
	if err := facts.validate(targetType, factKey); err != nil {
		return err
	}
	transaction := facts.transaction
	switch targetType {
	case "Location":
		identity, err := transaction.transaction.Location.Query().Where(location.IDEQ(targetID)).Only(ctx)
		if err != nil {
			return ErrDraftReference
		}
		state, err := identity.QueryDraft().Only(ctx)
		if err != nil {
			return opaqueError("load Location Draft for history", err)
		}
		var name string
		if decodeErr := json.Unmarshal(encoded, &name); decodeErr != nil {
			return opaqueError("decode Location Draft history fact", decodeErr)
		}
		_, err = transaction.transaction.LocationDraft.UpdateOne(state).SetName(name).Save(ctx)
		if err != nil {
			return opaqueError("apply Location Draft history fact", err)
		}
		return nil
	case "Track":
		identity, err := transaction.transaction.Track.Query().Where(track.IDEQ(targetID)).Only(ctx)
		if err != nil {
			return ErrDraftReference
		}
		state, err := identity.QueryDraft().Only(ctx)
		if err != nil {
			return opaqueError("load Track Draft for history", err)
		}
		var name string
		if decodeErr := json.Unmarshal(encoded, &name); decodeErr != nil {
			return opaqueError("decode Track Draft history fact", decodeErr)
		}
		_, err = transaction.transaction.TrackDraft.UpdateOne(state).SetName(name).Save(ctx)
		if err != nil {
			return opaqueError("apply Track Draft history fact", err)
		}
		return nil
	case "Lane":
		return transaction.applyLaneDraftFact(ctx, targetID, factKey, encoded)
	case "Session":
		return transaction.applySessionDraftFact(ctx, targetID, factKey, encoded)
	default:
		return errors.New("unsupported reversible Draft target")
	}
}

func (transaction *CommandTx) applyLaneDraftFact(ctx context.Context, targetID int, factKey string, encoded json.RawMessage) error {
	identity, err := transaction.transaction.Lane.Query().Where(lane.IDEQ(targetID)).Only(ctx)
	if err != nil {
		return ErrDraftReference
	}
	state, err := identity.QueryDraft().Only(ctx)
	if err != nil {
		return opaqueError("load Lane Draft for history", err)
	}
	update := transaction.transaction.LaneDraft.UpdateOne(state)
	switch factKey {
	case "name":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetName(value)
	case "location":
		var value int
		err = json.Unmarshal(encoded, &value)
		update.SetLocationID(value)
	default:
		return errors.New("unsupported reversible Lane fact")
	}
	if err != nil {
		return opaqueError("decode Lane Draft history fact", err)
	}
	_, err = update.Save(ctx)
	if err != nil {
		return opaqueError("apply Lane Draft history fact", err)
	}
	return nil
}

func (transaction *CommandTx) applySessionDraftFact(ctx context.Context, targetID int, factKey string, encoded json.RawMessage) error {
	identity, err := transaction.transaction.Session.Query().Where(session.IDEQ(targetID)).Only(ctx)
	if err != nil {
		return ErrDraftReference
	}
	state, err := identity.QueryDraft().Only(ctx)
	if err != nil {
		return opaqueError("load Session Draft for history", err)
	}
	update := transaction.transaction.SessionDraft.UpdateOne(state)
	family, encodedID, membership := strings.Cut(factKey, ":")
	if membership {
		id, parseErr := strconv.Atoi(encodedID)
		if parseErr != nil {
			return errors.New("decode Draft membership fact key")
		}
		var present bool
		if decodeErr := json.Unmarshal(encoded, &present); decodeErr != nil {
			return opaqueError("decode Session membership history fact", decodeErr)
		}
		switch family {
		case "lanes":
			if present {
				update.AddLaneIDs(id)
			} else {
				update.RemoveLaneIDs(id)
			}
		case "locations":
			if present {
				update.AddLocationIDs(id)
			} else {
				update.RemoveLocationIDs(id)
			}
		case "tracks":
			if present {
				update.AddTrackIDs(id)
			} else {
				update.RemoveTrackIDs(id)
			}
		default:
			return errors.New("unsupported reversible Session membership fact")
		}
		_, err = update.Save(ctx)
		if err != nil {
			return opaqueError("apply Session membership history fact", err)
		}
		return nil
	}
	switch factKey {
	case "title":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetTitle(value)
	case "speaker":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetSpeaker(value)
	case "type":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetType(sessiondraft.Type(value))
	case "audience_visibility":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetAudienceVisibility(sessiondraft.AudienceVisibility(value))
	case "public_details":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetPublicDetails(value)
	case "crew_notes":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetCrewNotes(value)
	case "planned_start":
		var value time.Time
		err = json.Unmarshal(encoded, &value)
		update.SetPlannedStart(value)
	case "planned_end":
		var value time.Time
		err = json.Unmarshal(encoded, &value)
		update.SetPlannedEnd(value)
	case "timing_policy":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetTimingPolicy(sessiondraft.TimingPolicy(value))
	case "minimum_duration":
		var value int
		err = json.Unmarshal(encoded, &value)
		update.SetMinimumDurationSeconds(value)
	case "start_boundary":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetStartBoundary(sessiondraft.StartBoundary(value))
	case "end_boundary":
		var value string
		err = json.Unmarshal(encoded, &value)
		update.SetEndBoundary(sessiondraft.EndBoundary(value))
	case "upload_deadline":
		var value time.Time
		err = json.Unmarshal(encoded, &value)
		update.SetUploadDeadline(value)
	case "submission_deadline":
		var value time.Time
		err = json.Unmarshal(encoded, &value)
		update.SetSubmissionDeadline(value)
	case "entry_default_disposition":
		var value string
		err = json.Unmarshal(encoded, &value)
		// A Session without its own default records an empty value, which
		// the Draft holds as no value, as a Draft edit does.
		if value == "" {
			update.ClearEntryDefaultDisposition()
		} else {
			update.SetEntryDefaultDisposition(sessiondraft.EntryDefaultDisposition(value))
		}
	case "lanes":
		var value []int
		err = json.Unmarshal(encoded, &value)
		update.ClearLanes().AddLaneIDs(value...)
	case "locations":
		var value []int
		err = json.Unmarshal(encoded, &value)
		update.ClearLocations().AddLocationIDs(value...)
	case "tracks":
		var value []int
		err = json.Unmarshal(encoded, &value)
		update.ClearTracks().AddTrackIDs(value...)
	default:
		return errors.New("unsupported reversible Session fact")
	}
	if err != nil {
		return opaqueError("decode Session Draft history fact", err)
	}
	_, err = update.Save(ctx)
	if err != nil {
		return opaqueError("apply Session Draft history fact", err)
	}
	return nil
}
