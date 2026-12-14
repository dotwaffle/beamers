package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/displayassignment"
	"github.com/dotwaffle/beamers/ent/displayoverride"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionrun"
	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/sessiontarget"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// Scope loaders are the plan phase the Capability Table's scoped rows are
// judged against. Each resolves its target the same way, and in the same order,
// as the entrypoint that will apply the command, so that judging the target
// early cannot reach a different target than the application does or fail
// differently than the application would.

// SessionLaneScope resolves the Lanes one Session occupies, for the
// Lanes-of-target rows covering live Session control.
func (transaction *CommandTx) SessionLaneScope(
	ctx context.Context,
	eventID, sessionID int,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.SessionLaneScope"); err != nil {
		return authz.Facts{}, err
	}

	found, err := transaction.transaction.Session.Query().
		Where(session.IDEQ(sessionID), session.EventIDEQ(eventID)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return authz.Facts{}, ErrSessionNotFound
	}
	if err != nil {
		return authz.Facts{}, opaqueError("load Session scope", err)
	}
	laneIDs, err := sessionLanes(ctx, found)
	if err != nil {
		return authz.Facts{}, err
	}
	return authz.Lanes(eventID, laneIDs), nil
}

// LiveSessionLaneScope resolves the Lanes a running Session occupies from its
// open Run Snapshot, for the rows whose imperative guard is judged against that
// snapshot rather than against current placement.
//
// A Run Snapshot is frozen when the Session starts and is never rewritten, so
// after a republish or a forecast Lane change it names different Lanes than the
// Session's current placement does. Judging current placement would refuse an
// Operator who holds the Lanes the running Session was started in, which is
// authority they have today, so the snapshot is what the table is judged
// against too.
//
// A Session with no open Run has no snapshot to judge, and is refused rather
// than judged against something else.
func (view SessionsTx) LiveSessionLaneScope(
	ctx context.Context,
	eventID, sessionID int,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.LiveSessionLaneScope"); err != nil {
		return authz.Facts{}, err
	}

	laneIDs, err := liveSessionSnapshotLaneIDs(ctx, view.tx.transaction, eventID, sessionID)
	if err != nil {
		return authz.Facts{}, err
	}
	return authz.Lanes(eventID, laneIDs), nil
}

// liveSessionSnapshotLaneIDs loads the Lanes named by a live Session's open
// Run Snapshot, the shared lookup LiveSessionLaneScope and
// AdjustSessionTargetLaneScope both judge their anchor against.
func liveSessionSnapshotLaneIDs(
	ctx context.Context,
	tx *ent.Tx,
	eventID, sessionID int,
) ([]int, error) {
	found, err := tx.Session.Query().
		Where(session.IDEQ(sessionID), session.EventIDEQ(eventID)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, opaqueError("load live Session scope", err)
	}
	if found.Lifecycle != session.LifecycleLive {
		return nil, ErrSessionLifecycleTransition
	}
	run, err := tx.SessionRun.Query().
		Where(sessionrun.SessionIDEQ(sessionID), sessionrun.ActualEndIsNil()).
		Order(ent.Desc(sessionrun.FieldID)).
		First(ctx)
	if err != nil {
		return nil, opaqueError("load live Session Run scope", err)
	}
	var snapshot SessionRunSnapshot
	if decodeErr := json.Unmarshal([]byte(run.SnapshotJSON), &snapshot); decodeErr != nil {
		return nil, opaqueError("decode live Session Run Snapshot scope", decodeErr)
	}
	return snapshot.LaneIDs, nil
}

// AdjustSessionTargetLaneScope resolves the Lanes an Adjust Target command is
// judged against: the anchor's live Run Snapshot Lanes, unioned with the
// Lanes of every Session the timing ripple moves once the preview succeeds.
//
// The imperative guard Stage 3 deletes applied these as two sequential
// checks (the snapshot Lanes unconditionally, the ripple's Lanes only once
// the preview computed successfully) and refused on whichever failed first.
// A Session must hold every Lane in the union to pass either sequential
// check, so judging the union against one row reproduces both. Only the
// preview's own domain rejections are swallowed and left to surface from
// Apply's own preview call exactly as they did before, rather than being
// misreported as an out-of-scope refusal; every other failure (the Session
// or Event structural checks previewSessionTarget runs before it, and any
// opaque store failure) propagates unchanged, so a technical fault cannot
// be mistaken for "no additional Lanes" and under-scope the check.
func (view SessionsTx) AdjustSessionTargetLaneScope(
	ctx context.Context,
	eventID, sessionID int,
	adjustment sessiontarget.Adjustment,
	now time.Time,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.AdjustSessionTargetLaneScope"); err != nil {
		return authz.Facts{}, err
	}

	laneIDs, err := liveSessionSnapshotLaneIDs(ctx, view.tx.transaction, eventID, sessionID)
	if err != nil {
		return authz.Facts{}, err
	}
	preview, previewErr := previewSessionTarget(
		ctx, view.tx.transaction.Client(), eventID, sessionID, adjustment, now,
	)
	switch {
	case previewErr == nil:
		laneIDs = unionLaneIDs(laneIDs, preview.AffectedLaneIDs)
	case isSessionTargetPreviewDomainError(previewErr):
		// Leave laneIDs at the anchor's own Lanes; Apply's own preview call
		// will recompute and return this same domain rejection.
	default:
		return authz.Facts{}, previewErr
	}
	return authz.Lanes(eventID, laneIDs), nil
}

// isSessionTargetPreviewDomainError reports whether err is one of
// sessiontarget.Preview's own rejections, rather than a structural failure
// previewSessionTarget raises before ever calling it.
func isSessionTargetPreviewDomainError(err error) bool {
	return errors.Is(err, sessiontarget.ErrPresetNotConfigured) ||
		errors.Is(err, sessiontarget.ErrTargetBeforeNow) ||
		errors.Is(err, sessiontarget.ErrNoCountdownTarget)
}

// PullForwardLaneScope resolves the Lanes a Pull Forward command is judged
// against: the Lanes of every Session the timing ripple moves once the
// anchor ends early.
//
// D14: the imperative guard Stage 3 deletes judged this against every Lane
// the ripple moves, not the anchor Session's own Lanes; the row this
// replaces stated the anchor, which was narrower. This reproduces the
// guard's full semantics instead. A preview domain failure propagates
// unchanged, matching the guard, which never reached its scope check when
// the preview itself failed.
func (view SessionsTx) PullForwardLaneScope(
	ctx context.Context,
	eventID, sessionID int,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.PullForwardLaneScope"); err != nil {
		return authz.Facts{}, err
	}

	preview, err := previewPullForward(ctx, view.tx.transaction.Client(), eventID, sessionID)
	if err != nil {
		return authz.Facts{}, err
	}
	return authz.Lanes(eventID, preview.AffectedLaneIDs), nil
}

// ReinstateLaneScope resolves the Lanes a Reinstate Session command is judged
// against: the proposed placement's Lanes, unioned with the Lanes of every
// Session the timing ripple moves once that placement is previewed.
//
// A Reinstated Session has no current placement to judge: it is Canceled,
// so it holds no live Run Snapshot and its last Published placement is about
// to be replaced outright by the caller's proposed Lanes. Scope must
// therefore be judged against the Lanes the command actually grants the
// Session on success, matching Apply, which writes the proposed Lanes
// unconditionally rather than the ones the Session held before
// cancellation. The ripple Lanes are unioned in for the same reason
// AdjustSessionTargetLaneScope and PullForwardLaneScope union theirs: an
// Operator who can move only the anchor is not authorized to move every
// Session the placement displaces.
//
// Every failure previewReinstateSession can return here propagates
// unchanged rather than being swallowed: unlike an Adjust Target preview,
// which recomputes the same anchor's ripple against timing state that
// cannot itself be invalid input, a Reinstate preview's own domain checks
// (ErrReinstatePlacement) are cheap to classify directly, so there is no
// narrower "structural vs domain" failure to distinguish.
func (view SessionsTx) ReinstateLaneScope(
	ctx context.Context,
	eventID, sessionID int,
	forecastStart time.Time,
	laneIDs, locationIDs []int,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.ReinstateLaneScope"); err != nil {
		return authz.Facts{}, err
	}

	preview, err := previewReinstateSession(
		ctx, view.tx.transaction.Client(), eventID, sessionID,
		forecastStart, laneIDs, locationIDs,
	)
	if err != nil {
		return authz.Facts{}, err
	}
	return authz.Lanes(eventID, preview.AffectedLaneIDs), nil
}

// unionLaneIDs returns the deduplicated union of a and b, preserving a's
// order then b's.
func unionLaneIDs(a, b []int) []int {
	seen := make(map[int]struct{}, len(a)+len(b))
	union := make([]int, 0, len(a)+len(b))
	for _, id := range slices.Concat(a, b) {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			union = append(union, id)
		}
	}
	return union
}

// StageMessageScope resolves the Display Group key a Stage Message will
// activate against, which the Event's presets can supply when the command does
// not name one.
func (view DisplaysTx) StageMessageScope(
	ctx context.Context,
	params ActivateStageMessageParams,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.StageMessageScope"); err != nil {
		return authz.Facts{}, err
	}

	if err := view.tx.requireActiveEvent(ctx, params.EventID); err != nil {
		return authz.Facts{}, err
	}
	foundEvent, err := view.tx.transaction.Event.Get(ctx, params.EventID)
	if ent.IsNotFound(err) {
		return authz.Facts{}, ErrDisplayOverrideNotFound
	}
	if err != nil {
		return authz.Facts{}, opaqueError("load Stage Message Event", err)
	}
	resolved, err := resolveStageMessage(foundEvent, params)
	if err != nil {
		return authz.Facts{}, err
	}
	return authz.DisplayGroups(params.EventID, []string{resolved.TargetGroupKey}), nil
}

// TechnicalDifficultiesScope resolves the Display Group key a Technical
// Difficulties Override will activate against.
func (view DisplaysTx) TechnicalDifficultiesScope(
	ctx context.Context,
	params ActivateTechnicalDifficultiesParams,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.TechnicalDifficultiesScope"); err != nil {
		return authz.Facts{}, err
	}

	if err := view.tx.requireActiveEvent(ctx, params.EventID); err != nil {
		return authz.Facts{}, err
	}
	normalized, err := normalizeTechnicalDifficulties(params)
	if err != nil {
		return authz.Facts{}, err
	}
	return authz.DisplayGroups(params.EventID, []string{normalized.TargetGroupKey}), nil
}

// PriorityOverrideScope resolves the scope facts an Urgent Notice or Emergency
// Alert is judged against.
func (view DisplaysTx) PriorityOverrideScope(
	ctx context.Context,
	params ActivatePriorityOverrideParams,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.PriorityOverrideScope"); err != nil {
		return authz.Facts{}, err
	}

	if err := view.tx.requireActiveEvent(ctx, params.EventID); err != nil {
		return authz.Facts{}, err
	}
	normalized, err := normalizePriorityOverride(params)
	if err != nil {
		return authz.Facts{}, err
	}
	return displayOverrideCommandScope(
		ctx, view.tx.transaction.Client(), params.EventID, normalized.Target,
	)
}

// ClearDisplayOverrideScope resolves the target of the Override being cleared,
// and demands the EmergencyAlert Capability when that Override is an Emergency
// Alert.
func (view DisplaysTx) ClearDisplayOverrideScope(
	ctx context.Context,
	eventID, overrideID int,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.ClearDisplayOverrideScope"); err != nil {
		return authz.Facts{}, err
	}

	found, err := view.tx.transaction.DisplayOverride.Query().
		Where(
			displayoverride.IDEQ(overrideID),
			displayoverride.EventIDEQ(eventID),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return authz.Facts{}, ErrDisplayOverrideNotFound
	}
	if err != nil {
		return authz.Facts{}, opaqueError("load Display Override", err)
	}
	projected := displayOverride(found)
	facts, err := displayOverrideCommandScope(
		ctx, view.tx.transaction.Client(), eventID, projected.Target,
	)
	if err != nil {
		return authz.Facts{}, err
	}
	if projected.Kind == DisplayOverrideEmergencyAlert {
		facts = facts.Demanding(authz.EmergencyAlert)
	}
	return facts, nil
}

// DisplayOverrideTargetScope states the DisplayGroups-of-target facts one
// Override target resolves to: a Lane target is judged by a grant on every
// Lane in the Location of the Lane, a Program Channel target by the Display
// Group keys of the Displays currently consuming it, and every other target
// by the literal or synthetic key displayOverrideTargetKey builds.
//
// A Lane target reaches every Display in the Location of the Lane. When that
// Location holds more than one Lane, those Displays also show the other
// Lanes, so a grant on the target Lane alone is not sufficient. A Lane that
// the Published Rundown does not place in a Location (unknown, retired, or
// of another Event) is judged by the grant on that Lane only. Such a target
// reaches no Display, and its refusal looks the same as the refusal of a
// Lane that exists.
//
// D6 resolved a Program Channel target to the real Display Groups of the
// Displays it feeds, rather than the synthetic key displayOverrideTargetKey
// built from its database identifier. Repointing a Program Channel to
// different consuming Displays therefore changes who may override it: no
// grant is grandfathered by the identifier alone.
func DisplayOverrideTargetScope(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	target DisplayOverrideTarget,
) (authz.Facts, error) {
	switch target.Type {
	case DisplayOverrideTargetLane:
		reach, err := loadLaneOverrideReach(ctx, client, eventID, target.ID)
		if err != nil {
			return authz.Facts{}, err
		}
		return reach.facts(eventID), nil
	case DisplayOverrideTargetProgramChannel:
		groupKeys, err := programChannelConsumingDisplayGroupKeys(ctx, client, eventID, target.ID)
		if err != nil {
			return authz.Facts{}, err
		}
		return authz.DisplayGroups(eventID, groupKeys), nil
	default:
		return authz.DisplayGroups(eventID, []string{displayOverrideTargetKey(target)}), nil
	}
}

// displayOverrideCommandScope is DisplayOverrideTargetScope for a command,
// or for the preview of a command. For an actor who holds the target Lane of
// a Lane-targeted Override, but not every other Lane in its Location, it
// returns DisplayOverrideLocationScopeError, which names the Location. The
// refusal then tells the actor why. For every other actor it returns the
// facts, and the Capability Table refuses or allows as before, so a refusal
// for a Lane that the actor does not hold stays the same.
//
// The list of active Overrides does not use this function: there, an
// Override that the actor cannot operate is left out, not refused.
func displayOverrideCommandScope(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	target DisplayOverrideTarget,
) (authz.Facts, error) {
	if target.Type != DisplayOverrideTargetLane {
		return DisplayOverrideTargetScope(ctx, client, eventID, target)
	}
	reach, err := loadLaneOverrideReach(ctx, client, eventID, target.ID)
	if err != nil {
		return authz.Facts{}, err
	}
	facts := reach.facts(eventID)
	identity, authenticated := viewer.FromContext(ctx)
	if authenticated && reach.locationID != 0 &&
		authz.InScope(identity, authz.DisplayGroupsOfLane(eventID, target.ID)) &&
		!authz.InScope(identity, facts) {
		return authz.Facts{}, &DisplayOverrideLocationScopeError{
			LocationName: reach.locationName,
		}
	}
	return facts, nil
}

// laneOverrideReach is the Location that a Lane-targeted Override reaches,
// and the Lanes that the Displays in that Location show.
type laneOverrideReach struct {
	targetLaneID int
	// locationID is zero when the Published Rundown does not place the
	// target Lane in a Location.
	locationID   int
	locationName string
	// laneIDs are the non-retired Published Lanes in the Location, the
	// target Lane included, in ascending order.
	laneIDs []int
}

// loadLaneOverrideReach resolves the reach of a Lane target from the
// Published Rundown. The scope loaders and the target resolution of the
// command use this one lookup, so the Lanes that the scope judges and the
// Displays that the command reaches cannot come from different data.
func loadLaneOverrideReach(
	ctx context.Context,
	client *ent.Client,
	eventID, laneID int,
) (laneOverrideReach, error) {
	published, err := loadCrewRundown(ctx, client, eventID)
	if err != nil {
		return laneOverrideReach{}, err
	}
	reach := laneOverrideReach{targetLaneID: laneID}
	for _, lane := range published.Lanes {
		if lane.ID == laneID {
			reach.locationID = lane.LocationID
			break
		}
	}
	if reach.locationID == 0 {
		return reach, nil
	}
	for _, lane := range published.Lanes {
		if lane.LocationID == reach.locationID {
			reach.laneIDs = append(reach.laneIDs, lane.ID)
		}
	}
	slices.Sort(reach.laneIDs)
	for _, location := range published.Locations {
		if location.ID == reach.locationID {
			reach.locationName = location.Name
			break
		}
	}
	return reach, nil
}

// facts returns the scope facts of the reach: every Lane in the Location, or
// the target Lane alone when no Location holds it.
func (reach laneOverrideReach) facts(eventID int) authz.Facts {
	if reach.locationID == 0 {
		return authz.DisplayGroupsOfLane(eventID, reach.targetLaneID)
	}
	return authz.DisplayGroupsOfLanes(eventID, reach.laneIDs)
}

// ProgramChannelScope states the DisplayGroups facts one Program Channel
// command is judged against: the Display Group keys of the Displays currently
// consuming the channel.
//
// D3 resolved a Program Channel command to the real Display Groups of the
// Displays it feeds, the same rule D6 settled for overriding the channel, so
// repointing a Program Channel to different consuming Displays changes who may
// operate it. A channel feeding no keyed Display resolves to no keys, which
// only the Producer shortcut passes.
func (view ProgramTx) ProgramChannelScope(
	ctx context.Context,
	eventID, sessionID int,
) (authz.Facts, error) {
	if err := requireActor(ctx, "CommandTx.ProgramChannelScope"); err != nil {
		return authz.Facts{}, err
	}

	groupKeys, err := programChannelConsumingDisplayGroupKeys(
		ctx, view.tx.transaction.Client(), eventID, sessionID,
	)
	if err != nil {
		return authz.Facts{}, err
	}
	return authz.DisplayGroups(eventID, groupKeys), nil
}

// programChannelConsumingDisplayGroupKeys returns the Display Group keys
// carried by every Display Assignment currently routed to channelID's
// Program Channel, deduplicated and sorted for a stable Facts comparison.
//
// A channel feeding any Display with no Display Group key at all resolves to
// no keys, so an Operator can never be granted authority over it by key; only
// a Producer, whose shortcut this dimension already carries, can override it.
// The whole set collapses rather than just the unkeyed Display dropping out,
// because a partial set would let a grant over the keyed Displays authorize
// commands that also reach the unkeyed one. That is a deliberate fail-closed
// default, not an oversight: it is no stricter than today's rule, under which
// the synthetic key it replaces was never a key any grant could actually name.
func programChannelConsumingDisplayGroupKeys(
	ctx context.Context,
	client *ent.Client,
	eventID, channelID int,
) ([]string, error) {
	assignments, err := client.DisplayAssignment.Query().
		Where(
			displayassignment.EventIDEQ(eventID),
			displayassignment.ViewKeyEQ("competition-output"),
		).
		All(ctx)
	if err != nil {
		return nil, opaqueError("resolve Program Channel Override scope", err)
	}
	routing, err := loadProgramChannelRouting(ctx, client, eventID)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]struct{})
	for _, assignment := range assignments {
		if routing.channelAt(assignment.LocationID) != channelID {
			continue
		}
		if len(assignment.DisplayGroupKeys) == 0 {
			return nil, nil
		}
		for _, key := range assignment.DisplayGroupKeys {
			keys[key] = struct{}{}
		}
	}
	result := make([]string, 0, len(keys))
	for key := range keys {
		result = append(result, key)
	}
	sort.Strings(result)
	return result, nil
}
