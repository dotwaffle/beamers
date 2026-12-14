package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/displayassignment"
	"github.com/dotwaffle/beamers/ent/draftchange"
	"github.com/dotwaffle/beamers/ent/draftchangedependency"
	"github.com/dotwaffle/beamers/ent/lane"
	"github.com/dotwaffle/beamers/ent/lanedraft"
	"github.com/dotwaffle/beamers/ent/lanepublishedversion"
	"github.com/dotwaffle/beamers/ent/location"
	"github.com/dotwaffle/beamers/ent/locationdraft"
	"github.com/dotwaffle/beamers/ent/locationpublishedversion"
	"github.com/dotwaffle/beamers/ent/rundown"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessiondraft"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
	"github.com/dotwaffle/beamers/ent/track"
	"github.com/dotwaffle/beamers/ent/trackdraft"
	"github.com/dotwaffle/beamers/ent/trackpublishedversion"
)

// PendingDraftChange is the persistence projection used to form a Publish Preview.
type PendingDraftChange struct {
	ID                int
	Kind              string
	TargetType        string
	TargetID          int
	FactKey           string
	PayloadJSON       string
	Status            string
	PublishedRevision int
	// DraftRevision is the Draft revision that recorded the change. A
	// Publish applies the changes of one target in this order.
	DraftRevision int
	Dependencies  []int
}

// PublishState is the exact revisioned input to Preview and Publish.
type PublishState struct {
	DraftRevision     int
	PublishedRevision int
	Changes           []PendingDraftChange
	LiveTargetIDs     map[string][]int
	// sessions and entities let SessionFailures build, check and name
	// the Sessions and Lanes that a Publish would publish.
	sessions map[int]publishSessionBaseline
	entities publishEntities
}

// LoadPublishState returns all Draft Change evidence needed for dependency closure.
func (view RundownReader) LoadPublishState(ctx context.Context, eventID int) (PublishState, error) {
	if err := requireActor(ctx, "SQLite.LoadPublishState"); err != nil {
		return PublishState{}, err
	}

	return loadPublishState(ctx, view.s.client, eventID, true)
}

// LoadDraftHistoryState returns the Draft Changes and revisions of the
// Event, without the Session and entity facts that a Publish check reads.
func (view RundownReader) LoadDraftHistoryState(ctx context.Context, eventID int) (PublishState, error) {
	if err := requireActor(ctx, "SQLite.LoadDraftHistoryState"); err != nil {
		return PublishState{}, err
	}

	return loadPublishState(ctx, view.s.client, eventID, false)
}

// LoadPublishState returns transaction-consistent Preview inputs.
func (view RundownTx) LoadPublishState(ctx context.Context, eventID int) (PublishState, error) {
	if err := requireActor(ctx, "CommandTx.LoadPublishState"); err != nil {
		return PublishState{}, err
	}

	return loadPublishState(ctx, view.tx.transaction.Client(), eventID, true)
}

// loadPublishState loads the Draft Changes of the Event. With
// checkSessions it also loads the facts that the Publish check reads.
func loadPublishState(ctx context.Context, client *ent.Client, eventID int, checkSessions bool) (PublishState, error) {
	found, err := client.Rundown.Query().Where(rundown.EventIDEQ(eventID)).Only(ctx)
	if ent.IsNotFound(err) {
		return PublishState{}, ErrEventNotFound
	}
	if err != nil {
		return PublishState{}, opaqueError("load Rundown revisions", err)
	}
	storedChanges, err := client.DraftChange.Query().
		Where(draftchange.EventIDEQ(eventID)).
		Order(ent.Asc(draftchange.FieldID)).
		All(ctx)
	if err != nil {
		return PublishState{}, opaqueError("load Draft Changes", err)
	}
	ids := make([]int, 0, len(storedChanges))
	for _, change := range storedChanges {
		ids = append(ids, change.ID)
	}
	byChange := make(map[int][]int, len(ids))
	if len(ids) > 0 {
		storedDependencies, queryErr := client.DraftChangeDependency.Query().
			Where(draftchangedependency.ChangeIDIn(ids...)).
			All(ctx)
		if queryErr != nil {
			return PublishState{}, opaqueError("load Draft Change dependencies", queryErr)
		}
		for _, dependency := range storedDependencies {
			byChange[dependency.ChangeID] = append(byChange[dependency.ChangeID], dependency.DependsOnID)
		}
	}
	state := PublishState{
		DraftRevision: found.DraftRevision, PublishedRevision: found.PublishedRevision,
		Changes: make([]PendingDraftChange, 0, len(storedChanges)),
	}
	liveSessions, err := client.Session.Query().Where(
		session.EventIDEQ(eventID), session.LifecycleEQ(session.LifecycleLive),
	).All(ctx)
	if err != nil {
		return PublishState{}, opaqueError("load Live Sessions for Publish Preview", err)
	}
	state.LiveTargetIDs = map[string][]int{
		"Session": {}, "Lane": {}, "Location": {}, "Track": {},
	}
	for _, live := range liveSessions {
		state.LiveTargetIDs["Session"] = append(state.LiveTargetIDs["Session"], live.ID)
		version, queryErr := live.QueryPublishedVersions().Order(ent.Desc("published_revision")).First(ctx)
		if queryErr != nil {
			return PublishState{}, opaqueError("load Live Session placement for Publish Preview", queryErr)
		}
		laneIDs, queryErr := version.QueryLanes().IDs(ctx)
		if queryErr != nil {
			return PublishState{}, opaqueError("load Live Session Lanes for Publish Preview", queryErr)
		}
		locationIDs, queryErr := version.QueryLocations().IDs(ctx)
		if queryErr != nil {
			return PublishState{}, opaqueError("load Live Session Locations for Publish Preview", queryErr)
		}
		trackIDs, queryErr := version.QueryTracks().IDs(ctx)
		if queryErr != nil {
			return PublishState{}, opaqueError("load Live Session Tracks for Publish Preview", queryErr)
		}
		state.LiveTargetIDs["Lane"] = append(state.LiveTargetIDs["Lane"], laneIDs...)
		state.LiveTargetIDs["Location"] = append(state.LiveTargetIDs["Location"], locationIDs...)
		state.LiveTargetIDs["Track"] = append(state.LiveTargetIDs["Track"], trackIDs...)
	}
	if checkSessions {
		state.sessions, err = loadPublishSessionBaselines(ctx, client, eventID, storedChanges)
		if err != nil {
			return PublishState{}, err
		}
		state.entities, err = loadPublishEntities(ctx, client, eventID)
		if err != nil {
			return PublishState{}, err
		}
	}
	for _, change := range storedChanges {
		publishedRevision := 0
		if change.PublishedRevision != nil {
			publishedRevision = *change.PublishedRevision
		}
		state.Changes = append(state.Changes, PendingDraftChange{
			ID: change.ID, Kind: change.Kind, TargetType: change.TargetType,
			TargetID: change.TargetID, FactKey: change.FactKey,
			PayloadJSON: change.PayloadJSON,
			Status:      change.Status.String(), PublishedRevision: publishedRevision,
			DraftRevision: change.Revision, Dependencies: byChange[change.ID],
		})
	}
	return state, nil
}

// PublishParams contains one exact confirmed Publish transaction.
type PublishParams struct {
	EventID                   int
	ExpectedDraftRevision     int
	ExpectedPublishedRevision int
	ChangeIDs                 []int
	Now                       time.Time
	// WriterAt is the clock that the writer reads inside the transaction.
	// The Reveal coverage reconcile uses it.
	WriterAt time.Time
}

// PublishResult is the minimal durable outcome of Publish.
type PublishResult struct {
	DraftRevision     int   `json:"draft_revision"`
	PublishedRevision int   `json:"published_revision"`
	ChangeIDs         []int `json:"change_ids"`
}

// Publish creates immutable versions for the exact confirmed effective changes.
func (view RundownTx) Publish(ctx context.Context, params PublishParams) (PublishResult, error) {
	if err := requireActor(ctx, "CommandTx.Publish"); err != nil {
		return PublishResult{}, err
	}

	current, err := view.tx.transaction.Rundown.Query().
		Where(
			rundown.EventIDEQ(params.EventID),
			rundown.DraftRevisionEQ(params.ExpectedDraftRevision),
			rundown.PublishedRevisionEQ(params.ExpectedPublishedRevision),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return PublishResult{}, ErrDraftRevisionConflict
	}
	if err != nil {
		return PublishResult{}, opaqueError("load confirmed Rundown revisions", err)
	}
	changes, err := view.tx.transaction.DraftChange.Query().
		Where(
			draftchange.EventIDEQ(params.EventID),
			draftchange.IDIn(params.ChangeIDs...),
			draftchange.StatusEQ(draftchange.StatusEffective),
		).
		All(ctx)
	if err != nil {
		return PublishResult{}, opaqueError("load confirmed Draft Changes", err)
	}
	if len(changes) != len(params.ChangeIDs) {
		return PublishResult{}, ErrDraftRevisionConflict
	}
	nextPublishedRevision := current.PublishedRevision + 1
	slices.SortFunc(changes, func(first, second *ent.DraftChange) int {
		return comparePublishOrder(
			publishOrderKey{first.Kind, first.Revision, first.ID},
			publishOrderKey{second.Kind, second.Revision, second.ID},
		)
	})
	if publishErr := view.tx.publishChanges(ctx, changes, nextPublishedRevision, params.Now); publishErr != nil {
		return PublishResult{}, publishErr
	}
	if baselineErr := view.tx.enrollPublicScheduleBaselineEntries(
		ctx,
		params.EventID,
		nextPublishedRevision,
		params.Now,
	); baselineErr != nil {
		return PublishResult{}, baselineErr
	}
	if _, updateErr := view.tx.transaction.DraftChange.Update().
		Where(draftchange.IDIn(params.ChangeIDs...)).
		SetStatus(draftchange.StatusPublished).
		SetPublishedRevision(nextPublishedRevision).
		Save(ctx); updateErr != nil {
		return PublishResult{}, opaqueError("mark Draft Changes Published", updateErr)
	}
	updated, err := view.tx.transaction.Rundown.UpdateOneID(current.ID).
		Where(
			rundown.DraftRevisionEQ(params.ExpectedDraftRevision),
			rundown.PublishedRevisionEQ(params.ExpectedPublishedRevision),
		).
		AddDraftRevision(1).
		AddPublishedRevision(1).
		Save(ctx)
	if ent.IsNotFound(err) {
		return PublishResult{}, ErrDraftRevisionConflict
	}
	if err != nil {
		return PublishResult{}, opaqueError("advance Published revisions", err)
	}
	if pauseErr := view.tx.reconcilePrizegivingRevealPauses(
		ctx, params.EventID, params.WriterAt,
	); pauseErr != nil {
		return PublishResult{}, pauseErr
	}
	changeIDs := append([]int(nil), params.ChangeIDs...)
	sort.Ints(changeIDs)
	return PublishResult{
		DraftRevision: updated.DraftRevision, PublishedRevision: updated.PublishedRevision,
		ChangeIDs: changeIDs,
	}, nil
}

func (transaction *CommandTx) publishChanges(
	ctx context.Context,
	changes []*ent.DraftChange,
	publishedRevision int,
	now time.Time,
) error {
	updates := make(map[draftFactTarget][]*ent.DraftChange)
	for _, change := range changes {
		if strings.HasPrefix(change.Kind, "Update") || strings.HasPrefix(change.Kind, "Revert") {
			key := draftFactTarget{targetType: change.TargetType, targetID: change.TargetID}
			updates[key] = append(updates[key], change)
		}
	}
	for _, change := range changes {
		if strings.HasPrefix(change.Kind, "Update") || strings.HasPrefix(change.Kind, "Revert") {
			continue
		}
		key := draftFactTarget{targetType: change.TargetType, targetID: change.TargetID}
		if strings.HasPrefix(change.Kind, "Create") && len(updates[key]) > 0 {
			if err := transaction.draftFacts().publishCreated(ctx, change, updates[key], publishedRevision, now); err != nil {
				return err
			}
			delete(updates, key)
			continue
		}
		if err := transaction.publishChange(ctx, change, publishedRevision, now); err != nil {
			return err
		}
	}
	for target, facts := range updates {
		if err := transaction.draftFacts().publishUpdates(ctx, target, facts, publishedRevision, now); err != nil {
			return err
		}
	}
	return nil
}

func (facts rundownDraftFacts) publishCreated(ctx context.Context, creation *ent.DraftChange, changes []*ent.DraftChange, revision int, now time.Time) error {
	if err := facts.validate(creation.TargetType, draftFactEntity); err != nil {
		return err
	}
	for _, change := range changes {
		if err := facts.validate(change.TargetType, change.FactKey); err != nil {
			return err
		}
	}
	transaction := facts.transaction
	switch creation.TargetType {
	case "Location":
		return transaction.publishCreatedLocationFacts(ctx, creation, changes, revision, now)
	case "Lane":
		return transaction.publishCreatedLaneFacts(ctx, creation, changes, revision, now)
	case "Track":
		return transaction.publishCreatedTrackFacts(ctx, creation, changes, revision, now)
	case "Session":
		return transaction.publishCreatedSessionFacts(ctx, creation, changes, revision, now)
	default:
		return errors.New("unsupported Draft creation target")
	}
}

func (facts rundownDraftFacts) publishUpdates(
	ctx context.Context,
	target draftFactTarget,
	changes []*ent.DraftChange,
	revision int,
	now time.Time,
) error {
	for _, change := range changes {
		if err := facts.validate(change.TargetType, change.FactKey); err != nil {
			return err
		}
	}
	transaction := facts.transaction
	switch target.targetType {
	case "Location":
		return transaction.publishLocationFacts(ctx, target.targetID, changes, revision, now)
	case "Lane":
		return transaction.publishLaneFacts(ctx, target.targetID, changes, revision, now)
	case "Track":
		return transaction.publishTrackFacts(ctx, target.targetID, changes, revision, now)
	case "Session":
		return transaction.publishSessionFacts(ctx, target.targetID, changes, revision, now)
	default:
		return errors.New("unsupported Draft fact target")
	}
}

func changeAfter(change *ent.DraftChange, destination any) error {
	var evidence struct {
		After json.RawMessage `json:"after"`
	}
	if err := json.Unmarshal([]byte(change.PayloadJSON), &evidence); err != nil {
		return err
	}
	return json.Unmarshal(evidence.After, destination)
}

func (transaction *CommandTx) publishChange(
	ctx context.Context,
	change *ent.DraftChange,
	publishedRevision int,
	now time.Time,
) error {
	switch change.Kind {
	case "CreateLocation":
		return transaction.publishCreatedLocation(ctx, change, publishedRevision, now)
	case "CreateLane":
		return transaction.publishCreatedLane(ctx, change, publishedRevision, now)
	case "CreateTrack":
		return transaction.publishCreatedTrack(ctx, change, publishedRevision, now)
	case "CreateSession":
		return transaction.publishCreatedSession(ctx, change, publishedRevision, now)
	default:
		return errors.New("unsupported Draft Change kind")
	}
}

func (transaction *CommandTx) publishCreatedLocation(ctx context.Context, change *ent.DraftChange, revision int, now time.Time) error {
	var input LocationDraftCreate
	if err := changeAfter(change, &input); err != nil {
		return errors.New("decode Location creation evidence")
	}
	_, err := transaction.transaction.LocationPublishedVersion.Create().SetLocationID(change.TargetID).
		SetPublishedRevision(revision).SetName(input.Name).SetCreatedAt(now).Save(ctx)
	if err != nil {
		return opaqueError("publish Location creation", err)
	}
	return nil
}

func (transaction *CommandTx) publishCreatedLane(ctx context.Context, change *ent.DraftChange, revision int, now time.Time) error {
	var input LaneDraftCreate
	if err := changeAfter(change, &input); err != nil {
		return errors.New("decode Lane creation evidence")
	}
	_, err := transaction.transaction.LanePublishedVersion.Create().SetLaneID(change.TargetID).
		SetPublishedRevision(revision).SetName(input.Name).SetLocationID(input.Location.ID).SetCreatedAt(now).Save(ctx)
	if err != nil {
		return opaqueError("publish Lane creation", err)
	}
	return nil
}

func (transaction *CommandTx) publishCreatedTrack(ctx context.Context, change *ent.DraftChange, revision int, now time.Time) error {
	var input TrackDraftCreate
	if err := changeAfter(change, &input); err != nil {
		return errors.New("decode Track creation evidence")
	}
	_, err := transaction.transaction.TrackPublishedVersion.Create().SetTrackID(change.TargetID).
		SetPublishedRevision(revision).SetName(input.Name).SetCreatedAt(now).Save(ctx)
	if err != nil {
		return opaqueError("publish Track creation", err)
	}
	return nil
}

func (transaction *CommandTx) publishCreatedSession(ctx context.Context, change *ent.DraftChange, revision int, now time.Time) error {
	return transaction.publishCreatedSessionFacts(ctx, change, nil, revision, now)
}

// createSessionVersion writes one Published Session version.
func (transaction *CommandTx) createSessionVersion(
	ctx context.Context, sessionID, revision int, now time.Time, facts sessionFacts,
) error {
	create := transaction.transaction.SessionPublishedVersion.Create().SetSessionID(sessionID).SetPublishedRevision(revision).
		SetTitle(facts.title).SetSpeaker(facts.speaker).SetType(sessionpublishedversion.Type(facts.sessionType)).
		SetAudienceVisibility(sessionpublishedversion.AudienceVisibility(facts.audienceVisibility)).
		SetPublicDetails(facts.publicDetails).SetCrewNotes(facts.crewNotes).
		SetPlannedStart(facts.plannedStart).SetPlannedEnd(facts.plannedEnd).
		SetTimingPolicy(sessionpublishedversion.TimingPolicy(facts.timingPolicy)).
		SetMinimumDurationSeconds(facts.minimumDurationSeconds).
		SetStartBoundary(sessionpublishedversion.StartBoundary(facts.startBoundary)).
		SetEndBoundary(sessionpublishedversion.EndBoundary(facts.endBoundary)).SetCreatedAt(now).
		AddLaneIDs(uniqueInts(facts.laneIDs)...).AddLocationIDs(uniqueInts(facts.locationIDs)...).
		AddTrackIDs(uniqueInts(facts.trackIDs)...)
	setPresentationPublishedFields(create, facts.uploadDeadline)
	setCompetitionPublishedFields(create, facts.submissionDeadline, facts.entryDefault)
	if _, err := create.Save(ctx); err != nil {
		return opaqueError("publish Session version", err)
	}
	return nil
}

func targetIDs(targets []DraftTarget) []int {
	result := make([]int, 0, len(targets))
	for _, target := range targets {
		result = append(result, target.ID)
	}
	return result
}

func (transaction *CommandTx) publishCreatedLocationFacts(ctx context.Context, creation *ent.DraftChange, facts []*ent.DraftChange, revision int, now time.Time) error {
	var input LocationDraftCreate
	if err := changeAfter(creation, &input); err != nil {
		return errors.New("decode Location creation evidence")
	}
	for _, fact := range facts {
		if fact.FactKey == "name" {
			if err := changeAfter(fact, &input.Name); err != nil {
				return err
			}
		}
	}
	_, err := transaction.transaction.LocationPublishedVersion.Create().SetLocationID(creation.TargetID).
		SetPublishedRevision(revision).SetName(input.Name).SetCreatedAt(now).Save(ctx)
	return err
}

func (transaction *CommandTx) publishCreatedLaneFacts(ctx context.Context, creation *ent.DraftChange, facts []*ent.DraftChange, revision int, now time.Time) error {
	var input LaneDraftCreate
	if err := changeAfter(creation, &input); err != nil {
		return errors.New("decode Lane creation evidence")
	}
	for _, fact := range facts {
		switch fact.FactKey {
		case "name":
			if err := changeAfter(fact, &input.Name); err != nil {
				return err
			}
		case "location":
			if err := changeAfter(fact, &input.Location.ID); err != nil {
				return err
			}
		}
	}
	_, err := transaction.transaction.LanePublishedVersion.Create().SetLaneID(creation.TargetID).
		SetPublishedRevision(revision).SetName(input.Name).SetLocationID(input.Location.ID).SetCreatedAt(now).Save(ctx)
	return err
}

func (transaction *CommandTx) publishCreatedTrackFacts(ctx context.Context, creation *ent.DraftChange, facts []*ent.DraftChange, revision int, now time.Time) error {
	var input TrackDraftCreate
	if err := changeAfter(creation, &input); err != nil {
		return errors.New("decode Track creation evidence")
	}
	for _, fact := range facts {
		if fact.FactKey == "name" {
			if err := changeAfter(fact, &input.Name); err != nil {
				return err
			}
		}
	}
	_, err := transaction.transaction.TrackPublishedVersion.Create().SetTrackID(creation.TargetID).
		SetPublishedRevision(revision).SetName(input.Name).SetCreatedAt(now).Save(ctx)
	return err
}

func (transaction *CommandTx) publishCreatedSessionFacts(ctx context.Context, creation *ent.DraftChange, facts []*ent.DraftChange, revision int, now time.Time) error {
	changes := []sessionChange{{creation.FactKey, creation.PayloadJSON}}
	for _, fact := range facts {
		changes = append(changes, sessionChange{fact.FactKey, fact.PayloadJSON})
	}
	published, err := publishedSessionFacts(sessionFacts{}, changes)
	if err != nil {
		return err
	}
	return transaction.createSessionVersion(ctx, creation.TargetID, revision, now, published)
}

func publishKindOrder(kind string) int {
	switch kind {
	case "CreateLocation":
		return 1
	case "CreateLane":
		return 2
	case "CreateTrack":
		return 3
	case "CreateSession":
		return 4
	default:
		return 100
	}
}

func (transaction *CommandTx) publishLocationFacts(ctx context.Context, id int, changes []*ent.DraftChange, revision int, now time.Time) error {
	identity, err := transaction.transaction.Location.Get(ctx, id)
	if err != nil {
		return opaqueError("load Location identity for fact Publish", err)
	}
	baseline, err := identity.QueryPublishedVersions().Order(ent.Desc(locationpublishedversion.FieldPublishedRevision)).First(ctx)
	if err != nil {
		return opaqueError("load Published Location baseline", err)
	}
	name := baseline.Name
	for _, change := range changes {
		if change.FactKey == "name" && changeAfter(change, &name) != nil {
			return errors.New("decode Location fact change")
		}
	}
	_, err = transaction.transaction.LocationPublishedVersion.Create().SetLocationID(id).SetPublishedRevision(revision).
		SetName(name).SetRetired(baseline.Retired).SetCreatedAt(now).Save(ctx)
	if err != nil {
		return opaqueError("publish Location fact version", err)
	}
	return nil
}

func (transaction *CommandTx) publishLaneFacts(ctx context.Context, id int, changes []*ent.DraftChange, revision int, now time.Time) error {
	identity, err := transaction.transaction.Lane.Get(ctx, id)
	if err != nil {
		return opaqueError("load Lane identity for fact Publish", err)
	}
	baseline, err := identity.QueryPublishedVersions().Order(ent.Desc(lanepublishedversion.FieldPublishedRevision)).First(ctx)
	if err != nil {
		return opaqueError("load Published Lane baseline", err)
	}
	name, locationID := baseline.Name, baseline.LocationID
	for _, change := range changes {
		switch change.FactKey {
		case "name":
			if err = changeAfter(change, &name); err != nil {
				return errors.New("decode Lane name fact")
			}
		case "location":
			if err = changeAfter(change, &locationID); err != nil {
				return errors.New("decode Lane location fact")
			}
		}
	}
	_, err = transaction.transaction.LanePublishedVersion.Create().SetLaneID(id).SetPublishedRevision(revision).
		SetName(name).SetLocationID(locationID).SetRetired(baseline.Retired).SetCreatedAt(now).Save(ctx)
	if err != nil {
		return opaqueError("publish Lane fact version", err)
	}
	return nil
}

func (transaction *CommandTx) publishTrackFacts(ctx context.Context, id int, changes []*ent.DraftChange, revision int, now time.Time) error {
	identity, err := transaction.transaction.Track.Get(ctx, id)
	if err != nil {
		return opaqueError("load Track identity for fact Publish", err)
	}
	baseline, err := identity.QueryPublishedVersions().Order(ent.Desc(trackpublishedversion.FieldPublishedRevision)).First(ctx)
	if err != nil {
		return opaqueError("load Published Track baseline", err)
	}
	name := baseline.Name
	for _, change := range changes {
		if change.FactKey == "name" && changeAfter(change, &name) != nil {
			return errors.New("decode Track fact change")
		}
	}
	_, err = transaction.transaction.TrackPublishedVersion.Create().SetTrackID(id).SetPublishedRevision(revision).
		SetName(name).SetRetired(baseline.Retired).SetCreatedAt(now).Save(ctx)
	if err != nil {
		return opaqueError("publish Track fact version", err)
	}
	return nil
}

func (transaction *CommandTx) publishSessionFacts(ctx context.Context, id int, changes []*ent.DraftChange, revision int, now time.Time) error {
	identity, err := transaction.transaction.Session.Get(ctx, id)
	if err != nil {
		return opaqueError("load Session identity for fact Publish", err)
	}
	baseline, err := identity.QueryPublishedVersions().Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).First(ctx)
	if err != nil {
		return opaqueError("load Published Session baseline", err)
	}
	current, err := publishedVersionFacts(ctx, baseline)
	if err != nil {
		return err
	}
	sessionChanges := make([]sessionChange, 0, len(changes))
	for _, change := range changes {
		sessionChanges = append(sessionChanges, sessionChange{change.FactKey, change.PayloadJSON})
	}
	published, err := publishedSessionFacts(current, sessionChanges)
	if err != nil {
		return err
	}
	if versionErr := transaction.createSessionVersion(ctx, id, revision, now, published); versionErr != nil {
		return versionErr
	}
	overrides := transaction.transaction.Session.UpdateOne(identity)
	clearOverrides := false
	submissionChanged := false
	for _, change := range changes {
		switch change.FactKey {
		case draftFactTitle:
			overrides.ClearCorrectedTitle()
			clearOverrides = true
		case draftFactSpeaker:
			overrides.ClearCorrectedSpeaker()
			clearOverrides = true
			submissionChanged = true
		case draftFactPublicDetails:
			overrides.ClearCorrectedPublicDetails()
			clearOverrides = true
			submissionChanged = true
		}
	}
	if submissionChanged && identity.SubmitterAccountID != nil {
		overrides.AddPresentationSubmissionRevision(1)
	}
	if clearsForecastPlacement(identity, current, published) {
		overrides.ClearForecastLaneIds().ClearForecastLocationIds()
		clearOverrides = true
	}
	if clearOverrides {
		if _, err = overrides.Save(ctx); err != nil {
			return opaqueError("clear reviewed Session overrides", err)
		}
	}
	return nil
}

// clearsForecastPlacement reports whether a Publish clears the forecast
// Lanes and Locations that a Reinstate gave a Session. A Publish that
// changes the Published Lanes or the Published Locations of the Session
// clears both lists, so that the placement is all forecast or all
// Published, and Displays show the Session at its new Published
// placement. A Publish that changes neither keeps both lists. A Live or
// Ended Session keeps both lists, because its Run Snapshot gives its
// Lanes and Locations.
func clearsForecastPlacement(identity *ent.Session, before, after sessionFacts) bool {
	if len(identity.ForecastLaneIds) == 0 && len(identity.ForecastLocationIds) == 0 {
		return false
	}
	switch identity.Lifecycle {
	case session.LifecycleScheduled, session.LifecycleCanceled:
	default:
		return false
	}
	return !sameIDSet(before.laneIDs, after.laneIDs) ||
		!sameIDSet(before.locationIDs, after.locationIDs)
}

// sameIDSet reports whether two ID lists hold the same IDs.
func sameIDSet(first, second []int) bool {
	first, second = uniqueInts(first), uniqueInts(second)
	slices.Sort(first)
	slices.Sort(second)
	return slices.Equal(first, second)
}

func setCompetitionPublishedFields(
	create *ent.SessionPublishedVersionCreate,
	deadline time.Time,
	defaultDisposition string,
) {
	if !deadline.IsZero() {
		create.SetSubmissionDeadline(deadline)
	}
	if defaultDisposition != "" {
		create.SetEntryDefaultDisposition(sessionpublishedversion.EntryDefaultDisposition(defaultDisposition))
	}
}

func setPresentationPublishedFields(create *ent.SessionPublishedVersionCreate, deadline time.Time) {
	if !deadline.IsZero() {
		create.SetUploadDeadline(deadline)
	}
}

// CrewRundownState is the store-owned Published projection input.
type CrewRundownState struct {
	DraftRevision     int
	PublishedRevision int
	Locations         []PublishedLocation
	Lanes             []PublishedLane
	Tracks            []PublishedTrack
	Sessions          []PublishedSession
}

// PublishedLocation is the store projection of one current Location version.
type PublishedLocation struct {
	ID      int
	Name    string
	Retired bool
}

// PublishedLane is the store projection of one current Lane version.
type PublishedLane struct {
	ID         int
	Name       string
	LocationID int
	Retired    bool
}

// PublishedTrack is the store projection of one current Track version.
type PublishedTrack struct {
	ID      int
	Name    string
	Retired bool
}

// PublishedSession is the store projection of one current Session version.
type PublishedSession struct {
	ID                      int
	Title                   string
	Speaker                 string
	Type                    string
	AudienceVisibility      string
	PublicDetails           string
	CrewNotes               string
	PlannedStart            time.Time
	PlannedEnd              time.Time
	TimingPolicy            string
	MinimumDurationSeconds  int
	StartBoundary           string
	EndBoundary             string
	UploadDeadline          time.Time
	SubmissionDeadline      time.Time
	EntryDefaultDisposition string
	LaneIDs                 []int
	LocationIDs             []int
	TrackIDs                []int
	Lifecycle               string
	LiveStateRevision       int
	ForecastStart           time.Time
	ForecastEnd             time.Time
}

// DraftRundownState is the current materialized editable Rundown.
type DraftRundownState struct {
	DraftRevision     int
	PublishedRevision int
	Locations         []PublishedLocation
	Lanes             []PublishedLane
	Tracks            []PublishedTrack
	Sessions          []PublishedSession
}

// PublishImpactDisplay is one Display Assignment of an Event.
type PublishImpactDisplay struct {
	ID         int
	Name       string
	LocationID int
	ViewKey    string
}

// PublishImpactState is what the Publish Preview impact reads.
type PublishImpactState struct {
	Published CrewRundownState
	Displays  []PublishImpactDisplay
	// ShownLocationIDs gives, for each Published Session, the Locations
	// where the Display Snapshot shows it now. A Run Snapshot or a forecast
	// placement replaces the Published Locations there.
	ShownLocationIDs map[int][]int
}

// PublishPreviewState is what a Publish Preview reads: the selection
// state and the impact, from one read transaction.
type PublishPreviewState struct {
	State PublishState
	// Impact is empty when no Draft Change is Effective, because a Preview
	// without an Effective change selects nothing and has no impact.
	Impact PublishImpactState
}

// LoadPublishPreview returns the Publish state and the Publish impact
// from one read transaction, so that both describe the same Draft and
// Published Rundown.
func (view RundownReader) LoadPublishPreview(
	ctx context.Context,
	eventID int,
) (PublishPreviewState, error) {
	if err := requireActor(ctx, "SQLite.LoadPublishPreview"); err != nil {
		return PublishPreviewState{}, err
	}

	return withReadTx(ctx, view.s.readClient(), "Publish Preview",
		func(transaction *ent.Tx) (PublishPreviewState, error) {
			client := transaction.Client()
			state, err := loadPublishState(ctx, client, eventID, true)
			if err != nil {
				return PublishPreviewState{}, err
			}
			result := PublishPreviewState{State: state}
			if !slices.ContainsFunc(state.Changes, func(change PendingDraftChange) bool {
				return change.Status == draftchange.StatusEffective.String()
			}) {
				return result, nil
			}
			result.Impact, err = loadPublishImpact(ctx, client, eventID)
			return result, err
		})
}

// LoadPublishImpact returns the Publish impact inputs in the command
// transaction, so that a Publish checks its confirmation against the
// state that it changes.
func (view RundownTx) LoadPublishImpact(ctx context.Context, eventID int) (PublishImpactState, error) {
	if err := requireActor(ctx, "CommandTx.LoadPublishImpact"); err != nil {
		return PublishImpactState{}, err
	}

	return loadPublishImpact(ctx, view.tx.transaction.Client(), eventID)
}

// loadPublishImpact reads the Published Rundown and the Display routes
// that the Publish impact uses.
func loadPublishImpact(ctx context.Context, client *ent.Client, eventID int) (PublishImpactState, error) {
	published, err := loadCrewRundown(ctx, client, eventID)
	if err != nil {
		return PublishImpactState{}, err
	}
	displays, err := loadPublishImpactDisplays(ctx, client, eventID)
	if err != nil {
		return PublishImpactState{}, err
	}
	shown, err := loadDisplaySessions(ctx, client, published.Sessions)
	if err != nil {
		return PublishImpactState{}, err
	}
	result := PublishImpactState{
		Published: published, Displays: displays,
		ShownLocationIDs: make(map[int][]int, len(shown)),
	}
	for _, item := range shown {
		result.ShownLocationIDs[item.ID] = item.LocationIDs
	}
	return result, nil
}

func loadPublishImpactDisplays(
	ctx context.Context,
	client *ent.Client,
	eventID int,
) ([]PublishImpactDisplay, error) {
	assignments, err := client.DisplayAssignment.Query().
		Where(displayassignment.EventIDEQ(eventID)).
		WithDisplay().
		Order(ent.Asc(displayassignment.FieldDisplayID)).
		All(ctx)
	if err != nil {
		return nil, opaqueError("load Publish Preview Displays", err)
	}
	result := make([]PublishImpactDisplay, 0, len(assignments))
	for _, assignment := range assignments {
		if assignment.Edges.Display == nil {
			return nil, opaqueError("load Publish Preview Display identity", errors.New("missing Display"))
		}
		result = append(result, PublishImpactDisplay{
			ID: assignment.DisplayID, Name: assignment.Edges.Display.Name,
			LocationID: assignment.LocationID, ViewKey: assignment.ViewKey,
		})
	}
	return result, nil
}

// LoadDraftRundown returns current materialized Draft state without exposing Ent entities.
func (view RundownReader) LoadDraftRundown(
	ctx context.Context,
	eventID int,
) (DraftRundownState, error) {
	if err := requireActor(ctx, "SQLite.LoadDraftRundown"); err != nil {
		return DraftRundownState{}, err
	}

	revisions, err := view.s.client.Rundown.Query().
		Where(rundown.EventIDEQ(eventID)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return DraftRundownState{}, ErrEventNotFound
	}
	if err != nil {
		return DraftRundownState{}, opaqueError("load Draft Rundown revisions", err)
	}
	result := DraftRundownState{
		DraftRevision: revisions.DraftRevision, PublishedRevision: revisions.PublishedRevision,
	}
	locations, err := view.s.client.LocationDraft.Query().
		Where(
			locationdraft.RetiredEQ(false),
			locationdraft.HasLocationWith(location.EventIDEQ(eventID)),
		).
		Order(ent.Asc(locationdraft.FieldLocationID)).
		All(ctx)
	if err != nil {
		return DraftRundownState{}, opaqueError("load Draft Locations", err)
	}
	for _, item := range locations {
		result.Locations = append(result.Locations, PublishedLocation{
			ID: item.LocationID, Name: item.Name,
		})
	}
	lanes, err := view.s.client.LaneDraft.Query().
		Where(
			lanedraft.RetiredEQ(false),
			lanedraft.HasLaneWith(lane.EventIDEQ(eventID)),
		).
		Order(ent.Asc(lanedraft.FieldLaneID)).
		All(ctx)
	if err != nil {
		return DraftRundownState{}, opaqueError("load Draft Lanes", err)
	}
	for _, item := range lanes {
		result.Lanes = append(result.Lanes, PublishedLane{
			ID: item.LaneID, Name: item.Name, LocationID: item.LocationID,
		})
	}
	tracks, err := view.s.client.TrackDraft.Query().
		Where(
			trackdraft.RetiredEQ(false),
			trackdraft.HasTrackWith(track.EventIDEQ(eventID)),
		).
		Order(ent.Asc(trackdraft.FieldTrackID)).
		All(ctx)
	if err != nil {
		return DraftRundownState{}, opaqueError("load Draft Tracks", err)
	}
	for _, item := range tracks {
		result.Tracks = append(result.Tracks, PublishedTrack{
			ID: item.TrackID, Name: item.Name,
		})
	}
	sessions, err := view.s.client.SessionDraft.Query().
		Where(sessiondraft.HasSessionWith(session.EventIDEQ(eventID))).
		Order(ent.Asc(sessiondraft.FieldSessionID)).
		WithLanes().
		WithLocations().
		WithTracks().
		All(ctx)
	if err != nil {
		return DraftRundownState{}, opaqueError("load Draft Sessions", err)
	}
	for _, item := range sessions {
		laneIDs := make([]int, 0, len(item.Edges.Lanes))
		for _, lane := range item.Edges.Lanes {
			laneIDs = append(laneIDs, lane.ID)
		}
		sort.Ints(laneIDs)
		locationIDs := make([]int, 0, len(item.Edges.Locations))
		for _, location := range item.Edges.Locations {
			locationIDs = append(locationIDs, location.ID)
		}
		sort.Ints(locationIDs)
		trackIDs := make([]int, 0, len(item.Edges.Tracks))
		for _, track := range item.Edges.Tracks {
			trackIDs = append(trackIDs, track.ID)
		}
		sort.Ints(trackIDs)
		result.Sessions = append(result.Sessions, PublishedSession{
			ID: item.SessionID, Title: item.Title, Speaker: item.Speaker,
			Type: item.Type.String(), AudienceVisibility: item.AudienceVisibility.String(),
			PublicDetails: item.PublicDetails, CrewNotes: item.CrewNotes,
			PlannedStart: item.PlannedStart, PlannedEnd: item.PlannedEnd,
			TimingPolicy:           item.TimingPolicy.String(),
			MinimumDurationSeconds: item.MinimumDurationSeconds,
			StartBoundary:          item.StartBoundary.String(), EndBoundary: item.EndBoundary.String(),
			UploadDeadline: item.UploadDeadline, SubmissionDeadline: item.SubmissionDeadline,
			EntryDefaultDisposition: string(item.EntryDefaultDisposition),
			LaneIDs:                 laneIDs, LocationIDs: locationIDs, TrackIDs: trackIDs,
		})
	}
	return result, nil
}

// LoadCrewRundown returns the current Published versions without exposing Ent entities.
func (installation *SQLite) LoadCrewRundown(ctx context.Context, eventID int) (CrewRundownState, error) {
	if err := requireActor(ctx, "SQLite.LoadCrewRundown"); err != nil {
		return CrewRundownState{}, err
	}

	return loadCrewRundown(ctx, installation.readClient(), eventID)
}

// RundownRevisions is one Event's Draft and Published revision pair.
type RundownRevisions struct {
	DraftRevision     int
	PublishedRevision int
}

// LoadRundownRevisions returns only the revision pair, so a caller holding a
// built Rundown projection can decide whether it is still current without
// paying for the projection again.
func (view RundownReader) LoadRundownRevisions(
	ctx context.Context,
	eventID int,
) (RundownRevisions, error) {
	if err := requireActor(ctx, "SQLite.LoadRundownRevisions"); err != nil {
		return RundownRevisions{}, err
	}

	revisions, err := view.s.readClient().Rundown.Query().
		Where(rundown.EventIDEQ(eventID)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return RundownRevisions{}, ErrEventNotFound
	}
	if err != nil {
		return RundownRevisions{}, opaqueError("load Rundown revisions", err)
	}
	return RundownRevisions{
		DraftRevision:     revisions.DraftRevision,
		PublishedRevision: revisions.PublishedRevision,
	}, nil
}

// LoadDisplayLocations returns only current Published Locations for Administrator Display routing.
func (view RundownReader) LoadDisplayLocations(
	ctx context.Context,
	eventID int,
) ([]PublishedLocation, error) {
	if err := requireActor(ctx, "SQLite.LoadDisplayLocations"); err != nil {
		return []PublishedLocation(nil), err
	}

	return loadPublishedLocations(ctx, view.s.readClient(), eventID)
}

// LoadAdministrationLanes returns only current Published Lanes for the
// Administrator Event Grant Lane picker, independent of whether the
// Administrator also holds an Event Grant on eventID.
func (view RundownReader) LoadAdministrationLanes(
	ctx context.Context,
	eventID int,
) ([]PublishedLane, error) {
	if err := requireActor(ctx, "SQLite.LoadAdministrationLanes"); err != nil {
		return []PublishedLane(nil), err
	}

	return loadPublishedLanes(ctx, view.s.client, eventID)
}

func loadPublishedLanes(
	ctx context.Context,
	client *ent.Client,
	eventID int,
) ([]PublishedLane, error) {
	lanes, err := client.Lane.Query().Where(lane.EventIDEQ(eventID)).All(ctx)
	if err != nil {
		return nil, opaqueError("load Crew Lanes", err)
	}
	laneVersions, err := client.LanePublishedVersion.Query().
		Where(
			lanepublishedversion.HasLaneWith(lane.EventIDEQ(eventID)),
			latestPublishedVersion(
				lanepublishedversion.Table,
				lanepublishedversion.FieldLaneID,
			),
		).
		All(ctx)
	if err != nil {
		return nil, opaqueError("load current Published Lanes", err)
	}
	laneVersionsByIdentity := make(map[int]*ent.LanePublishedVersion, len(laneVersions))
	for _, version := range laneVersions {
		laneVersionsByIdentity[version.LaneID] = version
	}
	result := make([]PublishedLane, 0, len(lanes))
	for _, identity := range lanes {
		version := laneVersionsByIdentity[identity.ID]
		if version != nil && !version.Retired {
			result = append(result, PublishedLane{
				ID: identity.ID, Name: version.Name, LocationID: version.LocationID,
			})
		}
	}
	return result, nil
}

func loadCrewRundown(ctx context.Context, client *ent.Client, eventID int) (CrewRundownState, error) {
	revisions, err := client.Rundown.Query().Where(rundown.EventIDEQ(eventID)).Only(ctx)
	if ent.IsNotFound(err) {
		return CrewRundownState{}, ErrEventNotFound
	}
	if err != nil {
		return CrewRundownState{}, opaqueError("load Crew Rundown revisions", err)
	}
	result := CrewRundownState{
		DraftRevision: revisions.DraftRevision, PublishedRevision: revisions.PublishedRevision,
	}
	result.Locations, err = loadPublishedLocations(ctx, client, eventID)
	if err != nil {
		return CrewRundownState{}, err
	}
	lanes, err := client.Lane.Query().Where(lane.EventIDEQ(eventID)).All(ctx)
	if err != nil {
		return CrewRundownState{}, opaqueError("load Crew Lanes", err)
	}
	laneVersions, err := client.LanePublishedVersion.Query().
		Where(
			lanepublishedversion.HasLaneWith(lane.EventIDEQ(eventID)),
			latestPublishedVersion(
				lanepublishedversion.Table,
				lanepublishedversion.FieldLaneID,
			),
		).
		All(ctx)
	if err != nil {
		return CrewRundownState{}, opaqueError("load current Published Lanes", err)
	}
	laneVersionsByIdentity := make(map[int]*ent.LanePublishedVersion, len(laneVersions))
	for _, version := range laneVersions {
		laneVersionsByIdentity[version.LaneID] = version
	}
	for _, identity := range lanes {
		version := laneVersionsByIdentity[identity.ID]
		if version == nil {
			continue
		}
		if !version.Retired {
			result.Lanes = append(result.Lanes, PublishedLane{
				ID: identity.ID, Name: version.Name, LocationID: version.LocationID,
			})
		}
	}
	tracks, err := client.Track.Query().Where(track.EventIDEQ(eventID)).All(ctx)
	if err != nil {
		return CrewRundownState{}, opaqueError("load Crew Tracks", err)
	}
	trackVersions, err := client.TrackPublishedVersion.Query().
		Where(
			trackpublishedversion.HasTrackWith(track.EventIDEQ(eventID)),
			latestPublishedVersion(
				trackpublishedversion.Table,
				trackpublishedversion.FieldTrackID,
			),
		).
		All(ctx)
	if err != nil {
		return CrewRundownState{}, opaqueError("load current Published Tracks", err)
	}
	trackVersionsByIdentity := make(map[int]*ent.TrackPublishedVersion, len(trackVersions))
	for _, version := range trackVersions {
		trackVersionsByIdentity[version.TrackID] = version
	}
	for _, identity := range tracks {
		version := trackVersionsByIdentity[identity.ID]
		if version == nil {
			continue
		}
		if !version.Retired {
			result.Tracks = append(result.Tracks, PublishedTrack{ID: identity.ID, Name: version.Name})
		}
	}
	sessions, err := client.Session.Query().Where(session.EventIDEQ(eventID)).All(ctx)
	if err != nil {
		return CrewRundownState{}, opaqueError("load Crew Sessions", err)
	}
	versions, err := client.SessionPublishedVersion.Query().
		Where(
			sessionpublishedversion.HasSessionWith(session.EventIDEQ(eventID)),
			latestPublishedVersion(
				sessionpublishedversion.Table,
				sessionpublishedversion.FieldSessionID,
			),
		).
		WithLanes().
		WithLocations().
		WithTracks().
		All(ctx)
	if err != nil {
		return CrewRundownState{}, opaqueError("load current Published Sessions", err)
	}
	versionsBySession := make(map[int]*ent.SessionPublishedVersion, len(versions))
	for _, version := range versions {
		versionsBySession[version.SessionID] = version
	}
	for _, identity := range sessions {
		version := versionsBySession[identity.ID]
		if version == nil {
			continue
		}
		laneIDs := make([]int, 0, len(version.Edges.Lanes))
		for _, item := range version.Edges.Lanes {
			laneIDs = append(laneIDs, item.ID)
		}
		locationIDs := make([]int, 0, len(version.Edges.Locations))
		for _, item := range version.Edges.Locations {
			locationIDs = append(locationIDs, item.ID)
		}
		trackIDs := make([]int, 0, len(version.Edges.Tracks))
		for _, item := range version.Edges.Tracks {
			trackIDs = append(trackIDs, item.ID)
		}
		details := correctedSessionDetails(identity, SessionDetails{
			Title: version.Title, Speaker: version.Speaker, PublicDetails: version.PublicDetails,
		})
		forecastStart := version.PlannedStart
		if !identity.ForecastStart.IsZero() {
			forecastStart = identity.ForecastStart
		}
		forecastEnd := version.PlannedEnd
		if !identity.ForecastEnd.IsZero() {
			forecastEnd = identity.ForecastEnd
		}
		result.Sessions = append(result.Sessions, PublishedSession{
			ID: identity.ID, Title: details.Title, Speaker: details.Speaker, Type: version.Type.String(),
			AudienceVisibility: version.AudienceVisibility.String(),
			PublicDetails:      details.PublicDetails, CrewNotes: version.CrewNotes,
			PlannedStart: version.PlannedStart, PlannedEnd: version.PlannedEnd,
			TimingPolicy:           version.TimingPolicy.String(),
			MinimumDurationSeconds: version.MinimumDurationSeconds,
			StartBoundary:          version.StartBoundary.String(), EndBoundary: version.EndBoundary.String(),
			UploadDeadline:          version.UploadDeadline,
			SubmissionDeadline:      version.SubmissionDeadline,
			EntryDefaultDisposition: string(version.EntryDefaultDisposition),
			LaneIDs:                 laneIDs, LocationIDs: locationIDs, TrackIDs: trackIDs,
			Lifecycle: identity.Lifecycle.String(), LiveStateRevision: identity.LiveStateRevision,
			ForecastStart: forecastStart, ForecastEnd: forecastEnd,
		})
	}
	sortPublishedSessions(result.Sessions)
	return result, nil
}

// sortPublishedSessions puts Sessions in Published order: by Planned Start,
// then by Session ID. The Session query has no ORDER BY, so every reader of
// a loaded Rundown depends on this order and not on the row order of SQLite.
func sortPublishedSessions(sessions []PublishedSession) {
	slices.SortFunc(sessions, func(first, second PublishedSession) int {
		if order := first.PlannedStart.Compare(second.PlannedStart); order != 0 {
			return order
		}
		return cmp.Compare(first.ID, second.ID)
	})
}

func loadPublishedLocations(
	ctx context.Context,
	client *ent.Client,
	eventID int,
) ([]PublishedLocation, error) {
	locations, err := client.Location.Query().Where(location.EventIDEQ(eventID)).All(ctx)
	if err != nil {
		return nil, opaqueError("load Crew Locations", err)
	}
	locationVersions, err := client.LocationPublishedVersion.Query().
		Where(
			locationpublishedversion.HasLocationWith(location.EventIDEQ(eventID)),
			latestPublishedVersion(
				locationpublishedversion.Table,
				locationpublishedversion.FieldLocationID,
			),
		).
		All(ctx)
	if err != nil {
		return nil, opaqueError("load current Published Locations", err)
	}
	locationVersionsByIdentity := make(map[int]*ent.LocationPublishedVersion, len(locationVersions))
	for _, version := range locationVersions {
		locationVersionsByIdentity[version.LocationID] = version
	}
	result := make([]PublishedLocation, 0, len(locations))
	for _, identity := range locations {
		version := locationVersionsByIdentity[identity.ID]
		if version != nil && !version.Retired {
			result = append(result, PublishedLocation{ID: identity.ID, Name: version.Name})
		}
	}
	return result, nil
}

func latestPublishedVersion(
	table string,
	identityField string,
) func(*entsql.Selector) {
	return func(selector *entsql.Selector) {
		revisionField := sessionpublishedversion.FieldPublishedRevision
		candidate := entsql.Table(table).As("candidate")
		latest := entsql.Select(entsql.Max(candidate.C(revisionField))).
			From(candidate).
			Where(entsql.ColumnsEQ(
				candidate.C(identityField),
				selector.C(identityField),
			))
		selector.Where(entsql.EQ(selector.C(revisionField), latest))
	}
}
