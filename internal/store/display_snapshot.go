package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/displayassignment"
	"github.com/dotwaffle/beamers/ent/displaycredential"
	"github.com/dotwaffle/beamers/ent/displayoverride"
	"github.com/dotwaffle/beamers/ent/displayoverridestate"
	"github.com/dotwaffle/beamers/ent/installation"
	"github.com/dotwaffle/beamers/ent/prizegiving"
	"github.com/dotwaffle/beamers/ent/publicschedulebaseline"
	"github.com/dotwaffle/beamers/ent/rundown"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/internal/publictime"
)

// DisplaySnapshotState is one authorized, transactionally consistent Display projection.
type DisplaySnapshotState struct {
	Display               Display
	ActiveEventID         int
	EventName             string
	EventTimezone         string
	EventDayBoundary      string
	DisplayConfiguration  string
	ActivationGeneration  int
	PublishedRevision     int
	LocationID            int
	LocationName          string
	ViewKey               string
	DisplayGroupKeys      []string
	TargetLaneIDs         []int
	Standby               bool
	StageMessage          *DisplayOverride
	TechnicalDifficulties *DisplayOverride
	UrgentNotice          *DisplayOverride
	EmergencyAlert        *DisplayOverride
	Sessions              []DisplaySessionState
	ProgramChannelID      int
	ProgramOutputRevision int
	ProgramOutput         ProgramItem
}

// DisplaySessionState contains only Display-safe Published and live Session facts.
type DisplaySessionState struct {
	ID                      int
	Title                   string
	Speaker                 string
	PublicDetails           string
	AudienceVisibility      string
	TimerTitle              string
	ForecastStart           time.Time
	ForecastEnd             time.Time
	Lifecycle               string
	LiveStateRevision       int
	ActualStart             time.Time
	ActualEnd               *time.Time
	Type                    string
	TimingPolicy            string
	RunPlannedStart         time.Time
	RunPlannedEnd           time.Time
	TargetAdjustmentSeconds int
	TargetAdjustedAt        time.Time
	LocationIDs             []int
	LaneIDs                 []int
	// LaneNames names the Lanes of the Session in the Location of the
	// Display. Lanes in one Location share it, so a Display there tells
	// their Live Sessions apart by Lane.
	LaneNames  []string
	TrackIDs   []int
	PublicTime publictime.Facts
}

type displayRundownCacheKey struct {
	eventID           int
	publishedRevision int
	baselineID        int
}

type displayRundownState struct {
	CrewRundownState
	baselineStarts map[int]time.Time
}

// LoadDisplaySnapshot authenticates a credential hash and captures one Active Event snapshot.
func (view DisplaysReader) LoadDisplaySnapshot(
	ctx context.Context,
	credentialHash string,
	now time.Time,
) (DisplaySnapshotState, error) {
	if err := requireActor(ctx, "SQLite.LoadDisplaySnapshot"); err != nil {
		return DisplaySnapshotState{}, err
	}

	transaction, err := view.s.reader.Tx(ctx)
	if err != nil {
		return DisplaySnapshotState{}, opaqueError("begin Display Snapshot", err)
	}
	defer func() {
		_ = transaction.Rollback()
	}()
	client := transaction.Client()
	credential, err := client.DisplayCredential.Query().Where(
		displaycredential.TokenHashEQ(credentialHash),
		displaycredential.RevokedAtIsNil(),
	).WithDisplay().Only(ctx)
	if ent.IsNotFound(err) {
		return DisplaySnapshotState{}, ErrDisplayCredential
	}
	if err != nil {
		return DisplaySnapshotState{}, opaqueError("authenticate Display Snapshot", err)
	}
	found := credential.Edges.Display
	if found == nil {
		return DisplaySnapshotState{}, opaqueError("load Display Snapshot owner", errors.New("missing Display"))
	}
	result := DisplaySnapshotState{
		Display: Display{ID: found.ID, Name: found.Name, EnrolledAt: found.EnrolledAt},
		Standby: true,
	}
	routing, err := client.Installation.Query().
		Where(installation.ActiveEventIDNotNil()).
		Only(ctx)
	if ent.IsNotFound(err) {
		return result, nil
	}
	if err != nil {
		return DisplaySnapshotState{}, opaqueError("load Display Snapshot routing", err)
	}
	result.ActiveEventID = *routing.ActiveEventID
	result.ActivationGeneration = routing.ActivationGeneration
	activeEvent, err := client.Event.Get(ctx, result.ActiveEventID)
	if err != nil {
		return DisplaySnapshotState{}, opaqueError("load Display Snapshot Event", err)
	}
	result.EventName = activeEvent.Name
	result.EventTimezone = activeEvent.Timezone
	result.EventDayBoundary = activeEvent.EventDayBoundary
	result.DisplayConfiguration = activeEvent.DisplayConfiguration
	published, err := view.s.loadDisplayRundown(
		ctx,
		client,
		result.ActiveEventID,
	)
	if err != nil {
		return DisplaySnapshotState{}, err
	}
	result.PublishedRevision = published.PublishedRevision
	assignment, err := client.DisplayAssignment.Query().Where(
		displayassignment.DisplayIDEQ(found.ID),
		displayassignment.EventIDEQ(result.ActiveEventID),
	).Only(ctx)
	if ent.IsNotFound(err) {
		return result, nil
	}
	if err != nil {
		return DisplaySnapshotState{}, opaqueError("load Display Snapshot Assignment", err)
	}
	result.LocationID = assignment.LocationID
	result.LocationName = publishedLocationName(published.Locations, assignment.LocationID)
	if result.LocationName == "" {
		return result, nil
	}
	result.ViewKey = assignment.ViewKey
	result.DisplayGroupKeys = slices.Clone(assignment.DisplayGroupKeys)
	for _, lane := range published.Lanes {
		if lane.LocationID == assignment.LocationID {
			result.TargetLaneIDs = append(result.TargetLaneIDs, lane.ID)
		}
	}
	result.Standby = false
	if overrideErr := loadCurrentDisplayOverrides(
		ctx,
		displayOverrideSelection{
			Client: client, Assignment: assignment, Lanes: published.Lanes, Now: now,
		},
		&result,
	); overrideErr != nil {
		return DisplaySnapshotState{}, overrideErr
	}
	sessionIDs := make([]int, 0, len(published.Sessions))
	for _, publishedSession := range published.Sessions {
		sessionIDs = append(sessionIDs, publishedSession.ID)
	}
	sessionIdentities := make(map[int]*ent.Session, len(sessionIDs))
	if len(sessionIDs) > 0 {
		identities, queryErr := client.Session.Query().
			Where(session.IDIn(sessionIDs...)).
			All(ctx)
		if queryErr != nil {
			return DisplaySnapshotState{}, opaqueError("load Display Session identities", queryErr)
		}
		for _, identity := range identities {
			sessionIdentities[identity.ID] = identity
		}
	}
	runningIDs := make([]int, 0, len(sessionIDs))
	for _, identity := range sessionIdentities {
		if identity.Lifecycle == session.LifecycleLive ||
			identity.Lifecycle == session.LifecycleEnded {
			runningIDs = append(runningIDs, identity.ID)
		}
	}
	runs, err := latestSessionRuns(ctx, client, runningIDs)
	if err != nil {
		return DisplaySnapshotState{}, err
	}
	// Only the competition-output view routes a Program Channel, so no other
	// Display pays for the Ceremony lookup.
	var program map[int]bool
	if result.ViewKey == "competition-output" {
		program, err = programChannelSessionIDs(ctx, client, result.ActiveEventID, published.Sessions)
		if err != nil {
			return DisplaySnapshotState{}, err
		}
	}
	var channels programChannelRouting
	for _, publishedSession := range published.Sessions {
		identity := sessionIdentities[publishedSession.ID]
		if identity == nil {
			return DisplaySnapshotState{}, opaqueError(
				"load Display Session identity",
				errors.New("missing Session"),
			)
		}
		sessionState, sessionErr := displaySessionState(displaySessionInput{
			Published:     publishedSession,
			BaselineStart: published.baselineStarts[publishedSession.ID],
			Identity:      identity,
			Run:           runs[publishedSession.ID],
			CrewView:      result.ViewKey == crewOverviewViewKey,
		})
		if sessionErr != nil {
			return DisplaySnapshotState{}, sessionErr
		}
		sessionState.LaneNames = laneNamesAt(published.Lanes, sessionState.LaneIDs, result.LocationID)
		result.Sessions = append(result.Sessions, sessionState)
		if program[publishedSession.ID] {
			channels.add(sessionState)
		}
	}
	if channelID := channels.channelAt(result.LocationID); channelID != 0 {
		channel, channelErr := loadProgramChannel(ctx, client, result.ActiveEventID, channelID, now)
		if channelErr != nil {
			return DisplaySnapshotState{}, channelErr
		}
		result.ProgramChannelID = channel.SessionID
		result.ProgramOutputRevision = channel.Revision
		result.ProgramOutput = channel.Output
	}
	return result, nil
}

func (installationStore *SQLite) loadDisplayRundown(
	ctx context.Context,
	client *ent.Client,
	eventID int,
) (displayRundownState, error) {
	var rows []struct {
		PublishedRevision int  `sql:"published_revision"`
		BaselineID        *int `sql:"baseline_id"`
	}
	err := client.Rundown.Query().
		Where(rundown.EventIDEQ(eventID)).
		Select(rundown.FieldPublishedRevision).
		Aggregate(func(selector *entsql.Selector) string {
			baseline := entsql.Table(publicschedulebaseline.Table)
			selector.LeftJoin(baseline).On(
				selector.C(rundown.FieldEventID),
				baseline.C(publicschedulebaseline.FieldEventID),
			)
			return entsql.As(
				baseline.C(publicschedulebaseline.FieldID),
				"baseline_id",
			)
		}).
		Scan(ctx, &rows)
	if err != nil || len(rows) != 1 {
		if err == nil {
			err = errors.New("missing Display Rundown revision")
		}
		return displayRundownState{}, opaqueError("load Display Rundown revision", err)
	}
	key := displayRundownCacheKey{
		eventID:           eventID,
		publishedRevision: rows[0].PublishedRevision,
	}
	if rows[0].BaselineID != nil {
		key.baselineID = *rows[0].BaselineID
	}
	installationStore.displayRundownMu.Lock()
	defer installationStore.displayRundownMu.Unlock()
	if installationStore.displayRundownCached && installationStore.displayRundownKey == key {
		return installationStore.displayRundown, nil
	}
	found, err := loadCrewRundown(ctx, client, eventID)
	if err != nil {
		return displayRundownState{}, err
	}
	sessionIDs := make([]int, 0, len(found.Sessions))
	for _, published := range found.Sessions {
		sessionIDs = append(sessionIDs, published.ID)
	}
	baselineStarts, err := sessionBaselineStarts(ctx, client, sessionIDs)
	if err != nil {
		return displayRundownState{}, err
	}
	result := displayRundownState{
		CrewRundownState: found,
		baselineStarts:   baselineStarts,
	}
	installationStore.displayRundownKey = key
	installationStore.displayRundown = result
	installationStore.displayRundownCached = true
	return result, nil
}

// displayOverrideSelection is what deciding which Overrides one Display is
// currently in scope for depends on. Lanes come from the Rundown the caller
// already holds, so resolving a Lane-targeted Override to its Location never
// reloads the Rundown.
type displayOverrideSelection struct {
	Client     *ent.Client
	Assignment *ent.DisplayAssignment
	Lanes      []PublishedLane
	Now        time.Time
}

func loadCurrentDisplayOverrides(
	ctx context.Context,
	selection displayOverrideSelection,
	result *DisplaySnapshotState,
) error {
	client, assignment, now := selection.Client, selection.Assignment, selection.Now
	hasOverrides, err := client.DisplayOverride.Query().Exist(ctx)
	if err != nil {
		return opaqueError("inspect current Display Overrides", err)
	}
	if !hasOverrides {
		return nil
	}
	states, err := client.DisplayOverrideState.Query().
		Where(
			displayoverridestate.EventIDEQ(assignment.EventID),
			displayoverridestate.DisplayIDEQ(assignment.DisplayID),
			displayoverridestate.KindEQ(displayoverridestate.KindStageMessage),
		).
		WithOverride().
		All(ctx)
	if err != nil {
		return opaqueError("load current Display Overrides", err)
	}
	for _, state := range states {
		found, edgeErr := state.Edges.OverrideOrErr()
		if edgeErr != nil {
			return opaqueError("load selected Display Override", edgeErr)
		}
		if found.ClearedAt != nil ||
			(!found.UntilCleared && (found.ExpiresAt == nil || !found.ExpiresAt.After(now))) ||
			!assignmentInDisplayGroup(assignment, found.TargetGroupKey) {
			continue
		}
		projected := displayOverride(found)
		if assignment.ViewKey == "stage-timer" {
			result.StageMessage = &projected
		}
	}
	technical, err := client.DisplayOverride.Query().
		Where(
			displayoverride.EventIDEQ(assignment.EventID),
			displayoverride.KindEQ(displayoverride.KindTechnicalDifficulties),
			displayoverride.ClearedAtIsNil(),
			displayoverride.Or(
				displayoverride.UntilClearedEQ(true),
				displayoverride.ExpiresAtGT(now),
			),
		).
		Order(ent.Desc(displayoverride.FieldCreatedAt), ent.Desc(displayoverride.FieldID)).
		All(ctx)
	if err != nil {
		return opaqueError("load current Technical Difficulties Overrides", err)
	}
	for _, candidate := range technical {
		if assignmentInDisplayGroup(assignment, candidate.TargetGroupKey) {
			projected := displayOverride(candidate)
			result.TechnicalDifficulties = &projected
			break
		}
	}
	result.UrgentNotice, err = loadPriorityDisplayOverride(
		ctx, selection, DisplayOverrideUrgentNotice,
	)
	if err != nil {
		return err
	}
	result.EmergencyAlert, err = loadPriorityDisplayOverride(
		ctx, selection, DisplayOverrideEmergencyAlert,
	)
	if err != nil {
		return err
	}
	return nil
}

func loadPriorityDisplayOverride(
	ctx context.Context,
	selection displayOverrideSelection,
	kind DisplayOverrideKind,
) (*DisplayOverride, error) {
	client, assignment, now := selection.Client, selection.Assignment, selection.Now
	found, err := client.DisplayOverride.Query().
		Where(
			displayoverride.EventIDEQ(assignment.EventID),
			displayoverride.KindEQ(displayoverride.Kind(kind)),
			displayoverride.ClearedAtIsNil(),
			displayoverride.Or(
				displayoverride.UntilClearedEQ(true),
				displayoverride.ExpiresAtGT(now),
			),
		).
		Order(ent.Desc(displayoverride.FieldCreatedAt), ent.Desc(displayoverride.FieldID)).
		All(ctx)
	if err != nil {
		return nil, opaqueError("load priority Display Overrides", err)
	}
	for _, candidate := range found {
		target := displayOverride(candidate).Target
		laneLocationID := 0
		if target.Type == DisplayOverrideTargetLane {
			for _, lane := range selection.Lanes {
				if lane.ID == target.ID {
					laneLocationID = lane.LocationID
					break
				}
			}
		}
		matches, matchErr := overrideTargetMatchesAssignment(
			ctx, client, assignment.EventID, assignment, target, laneLocationID,
		)
		if matchErr != nil {
			return nil, matchErr
		}
		if matches {
			projected := displayOverride(candidate)
			return &projected, nil
		}
	}
	return nil, nil
}

// displaySessionInput is everything one Display Session projection depends on,
// so building it costs no queries and the caller can batch the lookups for a
// whole Event.
type displaySessionInput struct {
	Published     PublishedSession
	BaselineStart time.Time
	Identity      *ent.Session
	Run           *ent.SessionRun
	// CrewView is true for a Crew Overview Assignment. Crew Overview is a crew
	// surface, so it gets the details of a Crew Only Session as well.
	CrewView bool
}

// crewOverviewViewKey is the Crew Overview View key of internal/displayviews.
const crewOverviewViewKey = "crew-overview"

func displaySessionState(input displaySessionInput) (DisplaySessionState, error) {
	published, identity, baselineStart := input.Published, input.Identity, input.BaselineStart
	result := DisplaySessionState{
		ID: published.ID, AudienceVisibility: published.AudienceVisibility,
		TimerTitle:    published.Title,
		ForecastStart: published.PlannedStart, ForecastEnd: published.PlannedEnd,
		Type: published.Type, TimingPolicy: published.TimingPolicy,
		RunPlannedStart: published.PlannedStart, RunPlannedEnd: published.PlannedEnd,
		Lifecycle: identity.Lifecycle.String(), LiveStateRevision: identity.LiveStateRevision,
		LocationIDs: slices.Clone(published.LocationIDs),
		LaneIDs:     slices.Clone(published.LaneIDs),
		TrackIDs:    slices.Clone(published.TrackIDs),
	}
	if !identity.ForecastStart.IsZero() {
		result.ForecastStart = identity.ForecastStart
	}
	if !identity.ForecastEnd.IsZero() {
		result.ForecastEnd = identity.ForecastEnd
	}
	if len(identity.ForecastLocationIds) > 0 {
		result.LocationIDs = slices.Clone(identity.ForecastLocationIds)
	}
	if len(identity.ForecastLaneIds) > 0 {
		result.LaneIDs = slices.Clone(identity.ForecastLaneIds)
	}
	if published.AudienceVisibility == "Public" || input.CrewView {
		result.Title = published.Title
		result.Speaker = published.Speaker
		result.PublicDetails = published.PublicDetails
	}
	if run := input.Run; run != nil &&
		(identity.Lifecycle == session.LifecycleLive ||
			identity.Lifecycle == session.LifecycleEnded) {
		var snapshot SessionRunSnapshot
		if decodeErr := json.Unmarshal([]byte(run.SnapshotJSON), &snapshot); decodeErr != nil {
			return DisplaySessionState{}, opaqueError("decode Display Session Run Snapshot", decodeErr)
		}
		result.ActualStart = run.ActualStart
		result.TargetAdjustmentSeconds = run.TargetAdjustmentSeconds
		result.TargetAdjustedAt = run.TargetAdjustedAt
		result.Type = snapshot.Type
		result.TimingPolicy = snapshot.TimingPolicy
		result.RunPlannedStart = snapshot.PlannedStart
		result.RunPlannedEnd = snapshot.PlannedEnd
		result.LocationIDs = slices.Clone(snapshot.LocationIDs)
		result.LaneIDs = slices.Clone(snapshot.LaneIDs)
		if !run.ActualEnd.IsZero() {
			actualEnd := run.ActualEnd
			result.ActualEnd = &actualEnd
		}
	}
	result.PublicTime = publicTimeFacts(publicTimeFactsParams{
		Session:     identity,
		Lifecycle:   publictime.Lifecycle(result.Lifecycle),
		Forecast:    publictime.Range{Start: result.ForecastStart, End: result.ForecastEnd},
		ActualStart: result.ActualStart,
		ActualEnd:   result.ActualEnd,
		RunDuration: result.RunPlannedEnd.Sub(result.RunPlannedStart),
	}, instantPointer(baselineStart))
	return result, nil
}

// programChannelRouting answers which Session drives the Program Channel at a
// Location. The Display Snapshot and the crew Displays list both select with
// channelAt, so the list names the Program Channel that the Display shows.
// The list builds it from one whole-Event load, so that it pays for the Event
// once rather than once per assigned Location.
type programChannelRouting struct {
	sessions []programChannelSession
}

// programChannelSession is one Session that can drive a Program Channel.
type programChannelSession struct {
	id          int
	lifecycle   string
	actualStart time.Time
	locationIDs []int
}

// add appends one eligible Session. Sessions are added in Published order.
func (routing *programChannelRouting) add(state DisplaySessionState) {
	routing.sessions = append(routing.sessions, programChannelSession{
		id: state.ID, lifecycle: state.Lifecycle,
		actualStart: state.ActualStart, locationIDs: state.LocationIDs,
	})
}

func loadProgramChannelRouting(
	ctx context.Context,
	client *ent.Client,
	eventID int,
) (programChannelRouting, error) {
	published, err := loadCrewRundown(ctx, client, eventID)
	if err != nil {
		return programChannelRouting{}, err
	}
	eligible, err := programChannelSessionIDs(ctx, client, eventID, published.Sessions)
	if err != nil {
		return programChannelRouting{}, err
	}
	program := make([]PublishedSession, 0, len(eligible))
	for _, publishedSession := range published.Sessions {
		if eligible[publishedSession.ID] {
			program = append(program, publishedSession)
		}
	}
	states, err := loadDisplaySessions(ctx, client, program)
	if err != nil {
		return programChannelRouting{}, err
	}
	routing := programChannelRouting{sessions: make([]programChannelSession, 0, len(states))}
	for _, state := range states {
		routing.add(state)
	}
	return routing, nil
}

// channelAt selects the Program Channel Session at a Location. Lanes in one
// Location share it, so more than one Session there can be Live during an
// overrun. The Live Session with the latest Actual Start wins, and the higher
// Session ID breaks a tie. When no Session there is Live, the first one in
// Published order wins. The result is 0 when the Location has no eligible
// Session.
func (routing *programChannelRouting) channelAt(locationID int) int {
	first := 0
	var live *programChannelSession
	for index := range routing.sessions {
		item := &routing.sessions[index]
		if !slices.Contains(item.locationIDs, locationID) {
			continue
		}
		if first == 0 {
			first = item.id
		}
		if item.lifecycle != "Live" {
			continue
		}
		if live == nil ||
			item.actualStart.After(live.actualStart) ||
			item.actualStart.Equal(live.actualStart) && item.id > live.id {
			live = item
		}
	}
	if live != nil {
		return live.id
	}
	return first
}

// programChannelSessionIDs returns the Sessions that can drive a Program
// Channel: each Competition, and each Ceremony whose Prizegiving is locked.
func programChannelSessionIDs(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	published []PublishedSession,
) (map[int]bool, error) {
	ceremonies := make([]int, 0, len(published))
	for _, publishedSession := range published {
		if publishedSession.Type == "Ceremony" {
			ceremonies = append(ceremonies, publishedSession.ID)
		}
	}
	result, err := lockedCeremonySessions(ctx, client, eventID, ceremonies)
	if err != nil {
		return nil, err
	}
	for _, publishedSession := range published {
		if publishedSession.Type == "Competition" {
			result[publishedSession.ID] = true
		}
	}
	return result, nil
}

func lockedCeremonySessions(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	sessionIDs []int,
) (map[int]bool, error) {
	if len(sessionIDs) == 0 {
		return map[int]bool{}, nil
	}
	found, err := client.Prizegiving.Query().
		Where(
			prizegiving.EventIDEQ(eventID),
			prizegiving.CeremonySessionIDIn(sessionIDs...),
			prizegiving.LockedEQ(true),
		).
		All(ctx)
	if err != nil {
		return nil, opaqueError("check locked Prizegiving Program Channels", err)
	}
	result := make(map[int]bool, len(found))
	for _, item := range found {
		result[item.CeremonySessionID] = true
	}
	return result, nil
}

// loadDisplaySessions projects several Published Sessions with the identity,
// Baseline, and Run lookups batched across all of them.
func loadDisplaySessions(
	ctx context.Context,
	client *ent.Client,
	published []PublishedSession,
) ([]DisplaySessionState, error) {
	if len(published) == 0 {
		return nil, nil
	}
	sessionIDs := make([]int, 0, len(published))
	for _, item := range published {
		sessionIDs = append(sessionIDs, item.ID)
	}
	identities, err := client.Session.Query().Where(session.IDIn(sessionIDs...)).All(ctx)
	if err != nil {
		return nil, opaqueError("load Display Session identity", err)
	}
	identitiesByID := make(map[int]*ent.Session, len(identities))
	running := make([]int, 0, len(identities))
	for _, identity := range identities {
		identitiesByID[identity.ID] = identity
		if identity.Lifecycle == session.LifecycleLive ||
			identity.Lifecycle == session.LifecycleEnded {
			running = append(running, identity.ID)
		}
	}
	baselines, err := sessionBaselineStarts(ctx, client, sessionIDs)
	if err != nil {
		return nil, err
	}
	runs, err := latestSessionRuns(ctx, client, running)
	if err != nil {
		return nil, err
	}
	result := make([]DisplaySessionState, 0, len(published))
	for _, item := range published {
		identity := identitiesByID[item.ID]
		if identity == nil {
			return nil, opaqueError(
				"load Display Session identity",
				errors.New("missing Session"),
			)
		}
		state, stateErr := displaySessionState(displaySessionInput{
			Published:     item,
			BaselineStart: baselines[item.ID],
			Identity:      identity,
			Run:           runs[item.ID],
		})
		if stateErr != nil {
			return nil, stateErr
		}
		result = append(result, state)
	}
	return result, nil
}

func competitionOutputProgramChannelID(
	ctx context.Context,
	client *ent.Client,
	eventID, locationID int,
) (int, error) {
	routing, err := loadProgramChannelRouting(ctx, client, eventID)
	if err != nil {
		return 0, err
	}
	return routing.channelAt(locationID), nil
}

// laneNamesAt names the Lanes in laneIDs whose Published Location is
// locationID, in the order of laneIDs.
func laneNamesAt(lanes []PublishedLane, laneIDs []int, locationID int) []string {
	var names []string
	for _, laneID := range laneIDs {
		for _, lane := range lanes {
			if lane.ID == laneID && lane.LocationID == locationID {
				names = append(names, lane.Name)
				break
			}
		}
	}
	return names
}

func publishedLocationName(locations []PublishedLocation, locationID int) string {
	for _, location := range locations {
		if location.ID == locationID {
			return location.Name
		}
	}
	return ""
}
