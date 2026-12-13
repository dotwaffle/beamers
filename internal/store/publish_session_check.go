package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/lane"
	"github.com/dotwaffle/beamers/ent/lanepublishedversion"
	"github.com/dotwaffle/beamers/ent/location"
	"github.com/dotwaffle/beamers/ent/locationpublishedversion"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
	"github.com/dotwaffle/beamers/ent/track"
	"github.com/dotwaffle/beamers/ent/trackpublishedversion"
	"github.com/dotwaffle/beamers/internal/sessionrules"
)

// publishSessionBaseline is what a Publish check needs to know about one
// Session that has Effective changes.
type publishSessionBaseline struct {
	title string
	// published holds the effective Published facts: the latest Published
	// version with the Live Detail Correction overrides. It is nil for a
	// Session without a Published version.
	published *sessionFacts
}

// publishTarget names one Lane, Location, Track or Session.
type publishTarget struct {
	targetType string
	id         int
}

// publishOrderKey is the order in which one Publish applies its changes.
type publishOrderKey struct {
	kind     string
	revision int
	id       int
}

// comparePublishOrder orders creations first by kind, then every change
// by Draft revision, then by ID. The Publish check and the Publish writers
// both apply changes in this order.
func comparePublishOrder(first, second publishOrderKey) int {
	return cmp.Or(
		cmp.Compare(publishKindOrder(first.kind), publishKindOrder(second.kind)),
		cmp.Compare(first.revision, second.revision),
		cmp.Compare(first.id, second.id),
	)
}

// sessionFactsOfPublished returns the facts of a Published Session version.
func sessionFactsOfPublished(version *ent.SessionPublishedVersion, laneIDs, locationIDs, trackIDs []int) sessionFacts {
	return sessionFacts{
		title: version.Title, speaker: version.Speaker, sessionType: string(version.Type),
		audienceVisibility: string(version.AudienceVisibility),
		publicDetails:      version.PublicDetails, crewNotes: version.CrewNotes,
		plannedStart: version.PlannedStart, plannedEnd: version.PlannedEnd,
		timingPolicy: string(version.TimingPolicy), minimumDurationSeconds: version.MinimumDurationSeconds,
		startBoundary: string(version.StartBoundary), endBoundary: string(version.EndBoundary),
		uploadDeadline: version.UploadDeadline, submissionDeadline: version.SubmissionDeadline,
		entryDefault: string(version.EntryDefaultDisposition),
		laneIDs:      slices.Clone(laneIDs), locationIDs: slices.Clone(locationIDs), trackIDs: slices.Clone(trackIDs),
	}
}

// applyPublishedFact sets the fact that the change records to its after
// value. The Publish check and the Publish writers both use it.
func (facts *sessionFacts) applyPublishedFact(factKey, payloadJSON string) error {
	var evidence struct {
		After json.RawMessage `json:"after"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &evidence); err != nil {
		return errors.New("decode Session fact change")
	}
	if err := facts.apply(factKey, evidence.After); err != nil {
		return fmt.Errorf("apply Session fact change: %w", err)
	}
	return nil
}

// applyCorrections sets the Live Detail Correction overrides of the
// Session. The Published version keeps the reviewed value and the override
// stays effective until a Publish of the same fact clears it, so only the
// Publish check reads them.
func (facts *sessionFacts) applyCorrections(identity *ent.Session) {
	if identity.CorrectedTitle != nil {
		facts.title = *identity.CorrectedTitle
	}
	if identity.CorrectedSpeaker != nil {
		facts.speaker = *identity.CorrectedSpeaker
	}
	if identity.CorrectedPublicDetails != nil {
		facts.publicDetails = *identity.CorrectedPublicDetails
	}
}

// sessionChange is one Session change that a Publish applies.
type sessionChange struct {
	factKey, payloadJSON string
}

// publishedSessionFacts applies the changes of one Session, in Publish
// order, to the facts of its Published version. A creation replaces the
// facts with the ones that it records. The Publish check and the Publish
// writers both build each Session version with it.
func publishedSessionFacts(baseline sessionFacts, changes []sessionChange) (sessionFacts, error) {
	facts := baseline
	for _, change := range changes {
		if change.factKey == draftFactEntity {
			var input SessionDraftCreate
			if err := changeAfter(&ent.DraftChange{PayloadJSON: change.payloadJSON}, &input); err != nil {
				return sessionFacts{}, errors.New("decode Session creation evidence")
			}
			facts = sessionFactsOfCreation(input)
			continue
		}
		if err := facts.applyPublishedFact(change.factKey, change.payloadJSON); err != nil {
			return sessionFacts{}, err
		}
	}
	return facts, nil
}

// publishEntities is what the Publish check knows about the Lanes,
// Locations and Tracks of the Event: their Draft names, and whether their
// latest Published version is available, which means not retired.
type publishEntities struct {
	names     map[publishTarget]string
	available map[publishTarget]bool
}

// loadPublishSessionBaselines loads the Draft title and the effective
// Published facts of each Session with an Effective change. It reads only
// the latest Published version of each Session.
func loadPublishSessionBaselines(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	changes []*ent.DraftChange,
) (map[int]publishSessionBaseline, error) {
	var sessionIDs []int
	for _, change := range changes {
		if change.Status.String() == "Effective" && change.TargetType == draftTargetSession {
			sessionIDs = append(sessionIDs, change.TargetID)
		}
	}
	sessionIDs = uniqueInts(sessionIDs)
	baselines := make(map[int]publishSessionBaseline, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return baselines, nil
	}
	found, err := client.Session.Query().
		Where(session.EventIDEQ(eventID), session.IDIn(sessionIDs...)).WithDraft().All(ctx)
	if err != nil {
		return nil, opaqueError("load Sessions for Publish check", err)
	}
	versions, err := client.SessionPublishedVersion.Query().
		Where(
			sessionpublishedversion.HasSessionWith(session.EventIDEQ(eventID)),
			sessionpublishedversion.SessionIDIn(sessionIDs...),
			latestPublishedVersion(sessionpublishedversion.Table, sessionpublishedversion.FieldSessionID),
		).
		WithLanes(func(query *ent.LaneQuery) { query.Select(lane.FieldID) }).
		WithLocations(func(query *ent.LocationQuery) { query.Select(location.FieldID) }).
		WithTracks(func(query *ent.TrackQuery) { query.Select(track.FieldID) }).
		All(ctx)
	if err != nil {
		return nil, opaqueError("load Published Sessions for Publish check", err)
	}
	latest := make(map[int]*ent.SessionPublishedVersion, len(versions))
	for _, version := range versions {
		latest[version.SessionID] = version
	}
	for _, identity := range found {
		baseline := publishSessionBaseline{}
		if identity.Edges.Draft != nil {
			baseline.title = identity.Edges.Draft.Title
		}
		if version := latest[identity.ID]; version != nil {
			facts := sessionFactsOfPublished(version,
				idsOf(version.Edges.Lanes, func(item *ent.Lane) int { return item.ID }),
				idsOf(version.Edges.Locations, func(item *ent.Location) int { return item.ID }),
				idsOf(version.Edges.Tracks, func(item *ent.Track) int { return item.ID }))
			facts.applyCorrections(identity)
			baseline.published = &facts
		}
		baselines[identity.ID] = baseline
	}
	return baselines, nil
}

// publishedVersionFacts loads the facts of one Published Session version
// for a Publish writer.
func publishedVersionFacts(ctx context.Context, version *ent.SessionPublishedVersion) (sessionFacts, error) {
	laneIDs, err := version.QueryLanes().IDs(ctx)
	if err != nil {
		return sessionFacts{}, opaqueError("load Published Session Lanes", err)
	}
	locationIDs, err := version.QueryLocations().IDs(ctx)
	if err != nil {
		return sessionFacts{}, opaqueError("load Published Session Locations", err)
	}
	trackIDs, err := version.QueryTracks().IDs(ctx)
	if err != nil {
		return sessionFacts{}, opaqueError("load Published Session Tracks", err)
	}
	return sessionFactsOfPublished(version, laneIDs, locationIDs, trackIDs), nil
}

// idsOf returns the ID of each item.
func idsOf[T any](items []T, id func(T) int) []int {
	ids := make([]int, 0, len(items))
	for _, item := range items {
		ids = append(ids, id(item))
	}
	return ids
}

// loadPublishEntities loads the Draft name and the Published availability
// of each Lane, Location and Track of the Event. It reads only the latest
// Published version of each.
func loadPublishEntities(ctx context.Context, client *ent.Client, eventID int) (publishEntities, error) {
	entities := publishEntities{names: map[publishTarget]string{}, available: map[publishTarget]bool{}}
	foundLanes, err := client.Lane.Query().Where(lane.EventIDEQ(eventID)).WithDraft().All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Lanes for Publish check", err)
	}
	for _, identity := range foundLanes {
		if identity.Edges.Draft != nil {
			entities.names[publishTarget{draftTargetLane, identity.ID}] = identity.Edges.Draft.Name
		}
	}
	laneVersions, err := client.LanePublishedVersion.Query().Where(
		lanepublishedversion.HasLaneWith(lane.EventIDEQ(eventID)),
		latestPublishedVersion(lanepublishedversion.Table, lanepublishedversion.FieldLaneID),
	).All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Published Lanes for Publish check", err)
	}
	for _, version := range laneVersions {
		entities.available[publishTarget{draftTargetLane, version.LaneID}] = !version.Retired
	}
	foundLocations, err := client.Location.Query().Where(location.EventIDEQ(eventID)).WithDraft().All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Locations for Publish check", err)
	}
	for _, identity := range foundLocations {
		if identity.Edges.Draft != nil {
			entities.names[publishTarget{draftTargetLocation, identity.ID}] = identity.Edges.Draft.Name
		}
	}
	locationVersions, err := client.LocationPublishedVersion.Query().Where(
		locationpublishedversion.HasLocationWith(location.EventIDEQ(eventID)),
		latestPublishedVersion(locationpublishedversion.Table, locationpublishedversion.FieldLocationID),
	).All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Published Locations for Publish check", err)
	}
	for _, version := range locationVersions {
		entities.available[publishTarget{draftTargetLocation, version.LocationID}] = !version.Retired
	}
	foundTracks, err := client.Track.Query().Where(track.EventIDEQ(eventID)).WithDraft().All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Tracks for Publish check", err)
	}
	for _, identity := range foundTracks {
		if identity.Edges.Draft != nil {
			entities.names[publishTarget{draftTargetTrack, identity.ID}] = identity.Edges.Draft.Name
		}
	}
	trackVersions, err := client.TrackPublishedVersion.Query().Where(
		trackpublishedversion.HasTrackWith(track.EventIDEQ(eventID)),
		latestPublishedVersion(trackpublishedversion.Table, trackpublishedversion.FieldTrackID),
	).All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Published Tracks for Publish check", err)
	}
	for _, version := range trackVersions {
		entities.available[publishTarget{draftTargetTrack, version.TrackID}] = !version.Retired
	}
	return entities, nil
}

// publishFailure is one rule that a Publish of a selection would break.
// Its subject is the Session or Lane that breaks it.
type publishFailure struct {
	subject publishTarget
	// key names the rule, or the unavailable entity as "Lane:5".
	key       string
	violation sessionrules.Violation
	// missing is the unavailable entity of an availability failure.
	missing *publishTarget
}

func (failure publishFailure) id() string {
	return failure.subject.targetType + ":" + strconv.Itoa(failure.subject.id) + ":" + failure.key
}

// SessionFailures checks each Session and Lane that a Publish of the
// changes would write. Each failure names the Session or Lane and the
// rule. With explain, each failure also names the unselected Effective
// changes that fix it. A Publish needs only the refusal, so it does not
// search for fixes.
func (state PublishState) SessionFailures(changeIDs []int, explain bool) ([]string, error) {
	check := newPublishCheck(&state)
	selected := check.selection(changeIDs)
	failures, err := check.failures(selected)
	if err != nil {
		return nil, err
	}
	original := make(map[string]bool, len(failures))
	for _, failure := range failures {
		original[failure.id()] = true
	}
	messages := make([]string, 0, len(failures))
	for _, failure := range failures {
		message := state.subjectLabel(failure.subject) + ": " + state.failureText(failure) + "."
		if explain {
			message += " " + check.publishFix(selected, original, failure)
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// publishCheck checks Publish selections of one PublishState. It indexes
// the changes once and caches each Session or Lane version that it
// builds and each repair that it tries, so a fix search builds only the
// versions that a trial changes.
type publishCheck struct {
	state *PublishState
	byID  map[int]PendingDraftChange
	// bySubject holds the changes of each Session, and the creation and
	// Location changes of each Lane, in Publish order.
	bySubject map[publishTarget][]PendingDraftChange
	// creations holds the Effective creation of each entity.
	creations map[publishTarget]int
	versions  map[string]subjectVersion
	repairs   map[string]repairOutcome
}

// subjectVersion is the Session or Lane version that a Publish writes:
// the rules that it breaks and the entities that it uses.
type subjectVersion struct {
	violations []sessionrules.Violation
	uses       []publishTarget
	laneIDs    []int
	err        error
}

type repairOutcome struct {
	added []int
	fixed bool
}

func newPublishCheck(state *PublishState) *publishCheck {
	check := &publishCheck{
		state: state, byID: make(map[int]PendingDraftChange, len(state.Changes)),
		bySubject: map[publishTarget][]PendingDraftChange{}, creations: map[publishTarget]int{},
		versions: map[string]subjectVersion{}, repairs: map[string]repairOutcome{},
	}
	for _, change := range state.Changes {
		check.byID[change.ID] = change
		target := publishTarget{change.TargetType, change.TargetID}
		if change.Status == "Effective" && change.FactKey == draftFactEntity {
			check.creations[target] = change.ID
		}
		if versionChange(change) {
			check.bySubject[target] = append(check.bySubject[target], change)
		}
	}
	for _, changes := range check.bySubject {
		slices.SortFunc(changes, comparePendingOrder)
	}
	return check
}

// versionChange reports whether the change sets a fact of a version that
// the check builds: any Session change, or the creation or Location of a
// Lane.
func versionChange(change PendingDraftChange) bool {
	return change.TargetType == draftTargetSession ||
		(change.TargetType == draftTargetLane && (change.FactKey == draftFactEntity || change.FactKey == draftFactLocation))
}

func comparePendingOrder(first, second PendingDraftChange) int {
	return comparePublishOrder(
		publishOrderKey{first.Kind, first.DraftRevision, first.ID},
		publishOrderKey{second.Kind, second.DraftRevision, second.ID},
	)
}

// publishSelection is a set of changes. A trial selection adds changes to
// its base selection and shares it.
type publishSelection struct {
	base    *publishSelection
	ids     map[int]bool
	created map[publishTarget]bool
	added   []int
}

func (check *publishCheck) selection(changeIDs []int) *publishSelection {
	selected := &publishSelection{ids: map[int]bool{}, created: map[publishTarget]bool{}}
	for _, id := range changeIDs {
		check.add(selected, id)
	}
	return selected
}

func (check *publishCheck) add(selected *publishSelection, id int) {
	selected.ids[id] = true
	selected.added = append(selected.added, id)
	if change, known := check.byID[id]; known && change.FactKey == draftFactEntity {
		selected.created[publishTarget{change.TargetType, change.TargetID}] = true
	}
}

func (selected *publishSelection) has(id int) bool {
	return selected.ids[id] || (selected.base != nil && selected.base.has(id))
}

// available reports whether an entity has an available Published version
// after a Publish of the selection.
func (check *publishCheck) available(selected *publishSelection, target publishTarget) bool {
	for current := selected; current != nil; current = current.base {
		if current.created[target] {
			return true
		}
	}
	return check.state.entities.available[target]
}

// subjectChanges returns the selected changes of the subject in Publish
// order.
func (check *publishCheck) subjectChanges(selected *publishSelection, subject publishTarget) []PendingDraftChange {
	var changes []PendingDraftChange
	for _, change := range check.bySubject[subject] {
		if selected.has(change.ID) {
			changes = append(changes, change)
		}
	}
	return changes
}

// version builds the version of the subject that a Publish of the
// selection writes. It reports false when the selection writes none.
func (check *publishCheck) version(selected *publishSelection, subject publishTarget) (subjectVersion, bool) {
	changes := check.subjectChanges(selected, subject)
	if len(changes) == 0 {
		return subjectVersion{}, false
	}
	ids := make([]int, 0, len(changes))
	for _, change := range changes {
		ids = append(ids, change.ID)
	}
	key := subjectKey(subject, ids)
	if cached, known := check.versions[key]; known {
		return cached, true
	}
	var built subjectVersion
	if subject.targetType == draftTargetLane {
		built = laneVersion(changes)
	} else {
		built = check.sessionVersion(subject.id, changes)
	}
	check.versions[key] = built
	return built, true
}

// subjectKey names a subject with a list of change IDs, as a cache key.
func subjectKey(subject publishTarget, ids []int) string {
	var key strings.Builder
	key.WriteString(subject.targetType + ":" + strconv.Itoa(subject.id))
	for _, id := range ids {
		key.WriteString("," + strconv.Itoa(id))
	}
	return key.String()
}

// laneVersion returns the Location that the last selected creation or
// Location change of the Lane gives it.
func laneVersion(changes []PendingDraftChange) subjectVersion {
	var locationID int
	for _, change := range changes {
		evidence := &ent.DraftChange{PayloadJSON: change.PayloadJSON}
		if change.FactKey == draftFactEntity {
			var input LaneDraftCreate
			if err := changeAfter(evidence, &input); err != nil {
				return subjectVersion{err: errors.New("decode Lane creation evidence")}
			}
			locationID = input.Location.ID
			continue
		}
		if err := changeAfter(evidence, &locationID); err != nil {
			return subjectVersion{err: errors.New("decode Lane location fact")}
		}
	}
	return subjectVersion{uses: []publishTarget{{draftTargetLocation, locationID}}}
}

// sessionVersion builds the Session version from the effective Published
// facts, or from the creation, and the selected changes.
func (check *publishCheck) sessionVersion(sessionID int, changes []PendingDraftChange) subjectVersion {
	var baseline sessionFacts
	if changes[0].FactKey != draftFactEntity {
		published := check.state.sessions[sessionID].published
		if published == nil {
			return subjectVersion{err: fmt.Errorf("no Published Session %d to check", sessionID)}
		}
		baseline = *published
	}
	recorded := make([]sessionChange, 0, len(changes))
	for _, change := range changes {
		recorded = append(recorded, sessionChange{change.FactKey, change.PayloadJSON})
	}
	facts, err := publishedSessionFacts(baseline, recorded)
	if err != nil {
		return subjectVersion{err: err}
	}
	built := subjectVersion{violations: sessionrules.Validate(facts.rules()), laneIDs: uniqueInts(facts.laneIDs)}
	for _, membership := range []struct {
		targetType string
		ids        []int
	}{
		{draftTargetLane, facts.laneIDs}, {draftTargetLocation, facts.locationIDs}, {draftTargetTrack, facts.trackIDs},
	} {
		for _, id := range uniqueInts(membership.ids) {
			built.uses = append(built.uses, publishTarget{membership.targetType, id})
		}
	}
	return built
}

// subjectFailures returns the rules that the version of the subject
// breaks and each entity that it uses and that is not available.
func (check *publishCheck) subjectFailures(selected *publishSelection, subject publishTarget) ([]publishFailure, error) {
	built, written := check.version(selected, subject)
	if !written {
		return nil, nil
	}
	if built.err != nil {
		return nil, built.err
	}
	var failures []publishFailure
	for _, violation := range built.violations {
		failures = append(failures, publishFailure{subject: subject, key: violation.Rule, violation: violation})
	}
	for _, used := range built.uses {
		if !check.available(selected, used) {
			missing := used
			failures = append(failures, publishFailure{
				subject: subject, key: used.targetType + ":" + strconv.Itoa(used.id), missing: &missing,
			})
		}
	}
	return failures, nil
}

// failures checks each Session version and then each Lane version that a
// Publish of the selection writes, in Publish order.
func (check *publishCheck) failures(selected *publishSelection) ([]publishFailure, error) {
	ordered := make([]PendingDraftChange, 0, len(selected.ids))
	for id := range selected.ids {
		if change, known := check.byID[id]; known && versionChange(change) {
			ordered = append(ordered, change)
		}
	}
	slices.SortFunc(ordered, comparePendingOrder)
	var sessions, lanes []publishTarget
	seen := map[publishTarget]bool{}
	for _, change := range ordered {
		subject := publishTarget{change.TargetType, change.TargetID}
		if seen[subject] {
			continue
		}
		seen[subject] = true
		if subject.targetType == draftTargetSession {
			sessions = append(sessions, subject)
		} else {
			lanes = append(lanes, subject)
		}
	}
	var failures []publishFailure
	for _, subject := range slices.Concat(sessions, lanes) {
		subjectFailures, err := check.subjectFailures(selected, subject)
		if err != nil {
			return nil, err
		}
		failures = append(failures, subjectFailures...)
	}
	return failures, nil
}

// closure returns the change with its recorded dependencies that a
// Publish would add to the selection. It reports false when the closure
// reaches a change that a Publish refuses: a Conflicted change, or one of
// a Live target.
func (check *publishCheck) closure(changeID int, selected *publishSelection) ([]int, bool) {
	var added []int
	seen := make(map[int]bool)
	var visit func(int) bool
	visit = func(id int) bool {
		change, exists := check.byID[id]
		if !exists || change.Status == "Published" || selected.has(id) || seen[id] {
			return exists
		}
		if change.Status != "Effective" || slices.Contains(check.state.LiveTargetIDs[change.TargetType], change.TargetID) {
			return false
		}
		seen[id] = true
		added = append(added, id)
		for _, dependency := range change.Dependencies {
			if !visit(dependency) {
				return false
			}
		}
		return true
	}
	if !visit(changeID) {
		return nil, false
	}
	return added, true
}

// include adds the change and its closure to the trial selection. It
// reports false, and adds nothing, when a Publish refuses the closure.
func (check *publishCheck) include(trial *publishSelection, changeID int) bool {
	closure, allowed := check.closure(changeID, trial)
	if !allowed {
		return false
	}
	for _, id := range closure {
		check.add(trial, id)
	}
	return true
}

// unselectedCreation returns the Effective creation of the entity that
// the selection leaves out, or 0.
func (check *publishCheck) unselectedCreation(target publishTarget, selected *publishSelection) int {
	if creation := check.creations[target]; creation != 0 && !selected.has(creation) {
		return creation
	}
	return 0
}

// fixCandidates returns the unselected Effective changes that can fix the
// failure: a change of a fact that the rule reads, or for an unavailable
// entity its creation and the membership change of the subject. A
// removal of a member cannot make a membership rule hold, so it is not a
// candidate for a rule.
func (check *publishCheck) fixCandidates(selected *publishSelection, failure publishFailure) []int {
	var candidates []int
	if failure.missing != nil {
		if creation := check.unselectedCreation(*failure.missing, selected); creation != 0 {
			candidates = append(candidates, creation)
		}
	}
	for _, change := range check.bySubject[failure.subject] {
		if change.Status != "Effective" || selected.has(change.ID) {
			continue
		}
		family, encodedID, membership := strings.Cut(change.FactKey, ":")
		switch {
		case failure.missing == nil:
			if slices.Contains(failure.violation.Facts, family) && (!membership || addsMember(change)) {
				candidates = append(candidates, change.ID)
			}
		case failure.subject.targetType == draftTargetLane:
			if change.FactKey == draftFactLocation {
				candidates = append(candidates, change.ID)
			}
		case membershipFamily(failure.missing.targetType) == family:
			if !membership || encodedID == strconv.Itoa(failure.missing.id) {
				candidates = append(candidates, change.ID)
			}
		}
	}
	return candidates
}

// addsMember reports whether a membership change adds its member.
func addsMember(change PendingDraftChange) bool {
	var present bool
	return changeAfter(&ent.DraftChange{PayloadJSON: change.PayloadJSON}, &present) == nil && present
}

func membershipFamily(targetType string) string {
	switch targetType {
	case draftTargetLane:
		return draftFactLanes
	case draftTargetLocation:
		return draftFactLocations
	case draftTargetTrack:
		return draftFactTracks
	default:
		return ""
	}
}

// repairFailures returns what a trial selection must leave clean to fix a
// failure of the subject: every failure of the subject, every failure of
// a Lane version that a Session subject uses, and every failure of a
// version that the trial changes and that the original selection does
// not have. A trial adds only changes, so a version that it does not
// change keeps its failures or loses some.
func (check *publishCheck) repairFailures(
	trial *publishSelection, original map[string]bool, subject publishTarget,
) ([]publishFailure, error) {
	required := map[publishTarget]bool{subject: true}
	if built, written := check.version(trial, subject); written && subject.targetType == draftTargetSession {
		for _, laneID := range built.laneIDs {
			required[publishTarget{draftTargetLane, laneID}] = true
		}
	}
	subjects := slices.Collect(maps.Keys(required))
	for _, id := range trial.added {
		change := check.byID[id]
		target := publishTarget{change.TargetType, change.TargetID}
		if versionChange(change) && !slices.Contains(subjects, target) {
			subjects = append(subjects, target)
		}
	}
	slices.SortFunc(subjects, func(first, second publishTarget) int {
		return cmp.Or(cmp.Compare(first.targetType, second.targetType), cmp.Compare(first.id, second.id))
	})
	var failures []publishFailure
	for _, target := range subjects {
		subjectFailures, err := check.subjectFailures(trial, target)
		if err != nil {
			return nil, err
		}
		for _, failure := range subjectFailures {
			if required[target] || !original[failure.id()] {
				failures = append(failures, failure)
			}
		}
	}
	return failures, nil
}

// repair adds the seed and its closure to the selection and then
// grows the trial until nothing more can help: the creation of each
// entity that a required version uses and that is not available, and
// each candidate of each rule that the subject still breaks. It reports
// the added changes and whether the trial leaves the subject, and the
// Lanes that it uses, without a failure and adds no other failure. The
// search is greedy: it does not try each subset of the candidates.
func (check *publishCheck) repair(
	selected *publishSelection, original map[string]bool, subject publishTarget, seed int,
) repairOutcome {
	key := subjectKey(subject, []int{seed})
	if cached, known := check.repairs[key]; known {
		return cached
	}
	outcome := check.tryRepair(selected, original, subject, seed)
	check.repairs[key] = outcome
	return outcome
}

func (check *publishCheck) tryRepair(
	selected *publishSelection, original map[string]bool, subject publishTarget, seed int,
) repairOutcome {
	trial := &publishSelection{base: selected, ids: map[int]bool{}, created: map[publishTarget]bool{}}
	if !check.include(trial, seed) {
		return repairOutcome{}
	}
	for {
		failures, err := check.repairFailures(trial, original, subject)
		if err != nil {
			return repairOutcome{}
		}
		if len(failures) == 0 {
			added := slices.Clone(trial.added)
			slices.Sort(added)
			return repairOutcome{added: added, fixed: true}
		}
		grew := false
		for _, failure := range failures {
			var helpers []int
			switch {
			case failure.missing != nil:
				if creation := check.unselectedCreation(*failure.missing, trial); creation != 0 {
					helpers = []int{creation}
				}
			case failure.subject == subject:
				helpers = check.fixCandidates(trial, failure)
			}
			for _, helper := range helpers {
				// A helper that a Publish refuses is left out, and the
				// trial goes on without it.
				if !trial.has(helper) && check.include(trial, helper) {
					grew = true
				}
			}
		}
		if !grew {
			return repairOutcome{}
		}
	}
}

// publishFix returns the text that tells the operator how to fix the
// failure: each additional selection that a repair from one candidate
// finds, or that the Draft must be edited first. One selection of more
// than one change is selected together.
func (check *publishCheck) publishFix(selected *publishSelection, original map[string]bool, failure publishFailure) string {
	var alternatives [][]int
	for _, candidate := range check.fixCandidates(selected, failure) {
		outcome := check.repair(selected, original, failure.subject, candidate)
		if outcome.fixed && !slices.ContainsFunc(alternatives, func(known []int) bool { return slices.Equal(known, outcome.added) }) {
			alternatives = append(alternatives, outcome.added)
		}
	}
	switch {
	case len(alternatives) == 0:
		return "Edit the Draft first: no other Draft change fixes this."
	case len(alternatives) == 1 && len(alternatives[0]) > 1:
		return "Also select together: " + check.selectionLabel(alternatives[0]) + "."
	}
	labels := make([]string, 0, len(alternatives))
	for _, alternative := range alternatives {
		labels = append(labels, check.selectionLabel(alternative))
	}
	return "Also select one of: " + strings.Join(labels, "; ") + "."
}

func (check *publishCheck) selectionLabel(changeIDs []int) string {
	labels := make([]string, 0, len(changeIDs))
	for _, id := range changeIDs {
		if change, known := check.byID[id]; known {
			labels = append(labels, check.state.changeLabel(change))
		}
	}
	return strings.Join(labels, " + ")
}

// changeLabel names a change for the operator.
func (state PublishState) changeLabel(change PendingDraftChange) string {
	target := publishTarget{change.TargetType, change.TargetID}
	suffix := " (change " + strconv.Itoa(change.ID) + ")"
	family, encodedID, membership := strings.Cut(change.FactKey, ":")
	switch {
	case change.FactKey == draftFactEntity:
		return "creation of " + state.subjectLabel(target) + suffix
	case change.TargetType == draftTargetLane && change.FactKey == draftFactLocation:
		return "Location of " + state.subjectLabel(target) + suffix
	case change.TargetType == draftTargetSession && membership:
		id, err := strconv.Atoi(encodedID)
		member := map[string]string{draftFactLanes: draftTargetLane, draftFactLocations: draftTargetLocation, draftFactTracks: draftTargetTrack}[family]
		if err != nil || member == "" {
			return change.FactKey + suffix
		}
		action := "removed"
		var present bool
		if changeAfter(&ent.DraftChange{PayloadJSON: change.PayloadJSON}, &present) == nil && present {
			action = "added"
		}
		return state.subjectLabel(publishTarget{member, id}) + " " + action + suffix
	default:
		return change.FactKey + suffix
	}
}

// subjectLabel names a Session by its Draft title and a Lane, Location or
// Track by its Draft name.
func (state PublishState) subjectLabel(target publishTarget) string {
	if target.targetType == draftTargetSession {
		return "Session " + strconv.Quote(state.sessions[target.id].title)
	}
	if name, known := state.entities.names[target]; known {
		return target.targetType + " " + strconv.Quote(name)
	}
	return target.targetType + " " + strconv.Itoa(target.id)
}

func (state PublishState) failureText(failure publishFailure) string {
	if failure.missing != nil {
		return state.subjectLabel(*failure.missing) + " would not be available after this Publish"
	}
	fact := failure.violation.Rule
	if len(failure.violation.Facts) > 0 {
		fact = failure.violation.Facts[0]
	}
	return fact + " " + failure.violation.Message
}
