package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
// Published facts of each Session with an Effective change.
func loadPublishSessionBaselines(
	ctx context.Context,
	sessions *ent.SessionClient,
	changes []*ent.DraftChange,
) (map[int]publishSessionBaseline, error) {
	var sessionIDs []int
	for _, change := range changes {
		if change.Status.String() == "Effective" && change.TargetType == draftTargetSession {
			sessionIDs = append(sessionIDs, change.TargetID)
		}
	}
	baselines := make(map[int]publishSessionBaseline)
	found, err := sessions.Query().Where(session.IDIn(uniqueInts(sessionIDs)...)).WithDraft().All(ctx)
	if err != nil {
		return nil, opaqueError("load Sessions for Publish check", err)
	}
	for _, identity := range found {
		baseline := publishSessionBaseline{}
		if identity.Edges.Draft != nil {
			baseline.title = identity.Edges.Draft.Title
		}
		version, versionErr := identity.QueryPublishedVersions().
			Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).First(ctx)
		switch {
		case ent.IsNotFound(versionErr):
		case versionErr != nil:
			return nil, opaqueError("load Published Session for Publish check", versionErr)
		default:
			facts, factsErr := publishedVersionFacts(ctx, version)
			if factsErr != nil {
				return nil, factsErr
			}
			facts.applyCorrections(identity)
			baseline.published = &facts
		}
		baselines[identity.ID] = baseline
	}
	return baselines, nil
}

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

// loadPublishEntities loads the Draft name and the Published availability
// of each Lane, Location and Track of the Event.
func loadPublishEntities(
	ctx context.Context,
	lanes *ent.LaneClient,
	locations *ent.LocationClient,
	tracks *ent.TrackClient,
	eventID int,
) (publishEntities, error) {
	entities := publishEntities{names: map[publishTarget]string{}, available: map[publishTarget]bool{}}
	foundLanes, err := lanes.Query().Where(lane.EventIDEQ(eventID)).WithDraft().
		WithPublishedVersions(func(query *ent.LanePublishedVersionQuery) {
			query.Order(ent.Desc(lanepublishedversion.FieldPublishedRevision))
		}).All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Lanes for Publish check", err)
	}
	for _, identity := range foundLanes {
		target := publishTarget{draftTargetLane, identity.ID}
		if identity.Edges.Draft != nil {
			entities.names[target] = identity.Edges.Draft.Name
		}
		if versions := identity.Edges.PublishedVersions; len(versions) > 0 {
			entities.available[target] = !versions[0].Retired
		}
	}
	foundLocations, err := locations.Query().Where(location.EventIDEQ(eventID)).WithDraft().
		WithPublishedVersions(func(query *ent.LocationPublishedVersionQuery) {
			query.Order(ent.Desc(locationpublishedversion.FieldPublishedRevision))
		}).All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Locations for Publish check", err)
	}
	for _, identity := range foundLocations {
		target := publishTarget{draftTargetLocation, identity.ID}
		if identity.Edges.Draft != nil {
			entities.names[target] = identity.Edges.Draft.Name
		}
		if versions := identity.Edges.PublishedVersions; len(versions) > 0 {
			entities.available[target] = !versions[0].Retired
		}
	}
	foundTracks, err := tracks.Query().Where(track.EventIDEQ(eventID)).WithDraft().
		WithPublishedVersions(func(query *ent.TrackPublishedVersionQuery) {
			query.Order(ent.Desc(trackpublishedversion.FieldPublishedRevision))
		}).All(ctx)
	if err != nil {
		return publishEntities{}, opaqueError("load Tracks for Publish check", err)
	}
	for _, identity := range foundTracks {
		target := publishTarget{draftTargetTrack, identity.ID}
		if identity.Edges.Draft != nil {
			entities.names[target] = identity.Edges.Draft.Name
		}
		if versions := identity.Edges.PublishedVersions; len(versions) > 0 {
			entities.available[target] = !versions[0].Retired
		}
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
// changes would write. Each failure names the Session or Lane, the rule,
// and the unselected Effective changes that fix it.
func (state PublishState) SessionFailures(changeIDs []int) ([]string, error) {
	selected := make(map[int]bool, len(changeIDs))
	for _, id := range changeIDs {
		selected[id] = true
	}
	failures, err := state.publishFailures(selected)
	if err != nil {
		return nil, err
	}
	messages := make([]string, 0, len(failures))
	for _, failure := range failures {
		fix := state.publishFix(selected, failures, failure)
		messages = append(messages, state.subjectLabel(failure.subject)+": "+state.failureText(failure)+". "+fix)
	}
	return messages, nil
}

// orderedSelection returns the selected changes in Publish order.
func (state PublishState) orderedSelection(selected map[int]bool) []PendingDraftChange {
	ordered := make([]PendingDraftChange, 0, len(selected))
	for _, change := range state.Changes {
		if selected[change.ID] {
			ordered = append(ordered, change)
		}
	}
	slices.SortFunc(ordered, func(first, second PendingDraftChange) int {
		return comparePublishOrder(
			publishOrderKey{first.Kind, first.DraftRevision, first.ID},
			publishOrderKey{second.Kind, second.DraftRevision, second.ID},
		)
	})
	return ordered
}

// groupedSelection is a selection grouped by the versions that a Publish
// of it writes.
type groupedSelection struct {
	created        map[publishTarget]bool
	sessionChanges map[int][]sessionChange
	sessionOrder   []int
	laneLocations  map[int]int
	laneOrder      []int
}

// groupSelection groups the selected changes, in Publish order, by the
// Session that they change, and finds the Location of each Lane that the
// selection creates or moves.
func (state PublishState) groupSelection(selected map[int]bool) (groupedSelection, error) {
	grouped := groupedSelection{
		created: map[publishTarget]bool{}, sessionChanges: map[int][]sessionChange{}, laneLocations: map[int]int{},
	}
	setLaneLocation := func(laneID, locationID int) {
		if _, known := grouped.laneLocations[laneID]; !known {
			grouped.laneOrder = append(grouped.laneOrder, laneID)
		}
		grouped.laneLocations[laneID] = locationID
	}
	for _, change := range state.orderedSelection(selected) {
		if change.FactKey == draftFactEntity {
			grouped.created[publishTarget{change.TargetType, change.TargetID}] = true
		}
		evidence := &ent.DraftChange{PayloadJSON: change.PayloadJSON}
		switch {
		case change.TargetType == draftTargetSession:
			if _, known := grouped.sessionChanges[change.TargetID]; !known {
				grouped.sessionOrder = append(grouped.sessionOrder, change.TargetID)
			}
			grouped.sessionChanges[change.TargetID] = append(grouped.sessionChanges[change.TargetID],
				sessionChange{change.FactKey, change.PayloadJSON})
		case change.TargetType == draftTargetLane && change.FactKey == draftFactEntity:
			var input LaneDraftCreate
			if err := changeAfter(evidence, &input); err != nil {
				return groupedSelection{}, errors.New("decode Lane creation evidence")
			}
			setLaneLocation(change.TargetID, input.Location.ID)
		case change.TargetType == draftTargetLane && change.FactKey == draftFactLocation:
			var locationID int
			if err := changeAfter(evidence, &locationID); err != nil {
				return groupedSelection{}, errors.New("decode Lane location fact")
			}
			setLaneLocation(change.TargetID, locationID)
		}
	}
	return grouped, nil
}

// available reports whether an entity has an available Published version
// after a Publish of the selection.
func (state PublishState) available(grouped groupedSelection, target publishTarget) bool {
	return grouped.created[target] || state.entities.available[target]
}

// publishFailures builds each Session version and Lane version that a
// Publish of the selection would write and returns the rules that they
// break, in a stable order.
func (state PublishState) publishFailures(selected map[int]bool) ([]publishFailure, error) {
	grouped, err := state.groupSelection(selected)
	if err != nil {
		return nil, err
	}
	var failures []publishFailure
	for _, sessionID := range grouped.sessionOrder {
		sessionFailures, sessionErr := state.sessionVersionFailures(grouped, sessionID)
		if sessionErr != nil {
			return nil, sessionErr
		}
		failures = append(failures, sessionFailures...)
	}
	for _, laneID := range grouped.laneOrder {
		used := publishTarget{draftTargetLocation, grouped.laneLocations[laneID]}
		if !state.available(grouped, used) {
			failures = append(failures, publishFailure{
				subject: publishTarget{draftTargetLane, laneID}, key: used.targetType + ":" + strconv.Itoa(used.id), missing: &used,
			})
		}
	}
	return failures, nil
}

// sessionVersionFailures builds the Session version that a Publish of the
// selection writes and returns each rule that it breaks and each entity
// that it uses and that is not available.
func (state PublishState) sessionVersionFailures(grouped groupedSelection, sessionID int) ([]publishFailure, error) {
	changes := grouped.sessionChanges[sessionID]
	var baseline sessionFacts
	if changes[0].factKey != draftFactEntity {
		published := state.sessions[sessionID].published
		if published == nil {
			return nil, fmt.Errorf("no Published Session %d to check", sessionID)
		}
		baseline = *published
	}
	facts, err := publishedSessionFacts(baseline, changes)
	if err != nil {
		return nil, err
	}
	subject := publishTarget{draftTargetSession, sessionID}
	var failures []publishFailure
	for _, violation := range sessionrules.Validate(facts.rules()) {
		failures = append(failures, publishFailure{subject: subject, key: violation.Rule, violation: violation})
	}
	for _, membership := range []struct {
		targetType string
		ids        []int
	}{
		{draftTargetLane, facts.laneIDs}, {draftTargetLocation, facts.locationIDs}, {draftTargetTrack, facts.trackIDs},
	} {
		for _, id := range uniqueInts(membership.ids) {
			used := publishTarget{membership.targetType, id}
			if !state.available(grouped, used) {
				failures = append(failures, publishFailure{subject: subject, key: used.targetType + ":" + strconv.Itoa(id), missing: &used})
			}
		}
	}
	return failures, nil
}

// closure returns the change with its recorded dependencies that a
// Publish would include. It reports false when the closure reaches a
// change that a Publish refuses: a Conflicted change, or one of a Live
// target.
func (state PublishState) closure(changeID int, selected map[int]bool) ([]int, bool) {
	byID := make(map[int]PendingDraftChange, len(state.Changes))
	for _, change := range state.Changes {
		byID[change.ID] = change
	}
	var added []int
	seen := make(map[int]bool)
	var visit func(int) bool
	visit = func(id int) bool {
		change, exists := byID[id]
		if !exists || change.Status == "Published" || selected[id] || seen[id] {
			return exists
		}
		if change.Status != "Effective" || slices.Contains(state.LiveTargetIDs[change.TargetType], change.TargetID) {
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

// unselectedCreation returns the Effective creation of the entity that
// the selection leaves out, or 0.
func (state PublishState) unselectedCreation(target publishTarget, selected map[int]bool) int {
	for _, change := range state.Changes {
		if change.Status == "Effective" && !selected[change.ID] && change.FactKey == draftFactEntity &&
			change.TargetType == target.targetType && change.TargetID == target.id {
			return change.ID
		}
	}
	return 0
}

// fixCandidates returns the unselected Effective changes that can fix the
// failure: a change of a fact that the rule reads, or for an unavailable
// entity its creation and the membership change of the subject.
func (state PublishState) fixCandidates(selected map[int]bool, failure publishFailure) []int {
	var candidates []int
	for _, change := range state.Changes {
		if change.Status != "Effective" || selected[change.ID] {
			continue
		}
		subjectChange := change.TargetType == failure.subject.targetType && change.TargetID == failure.subject.id
		family, encodedID, membership := strings.Cut(change.FactKey, ":")
		switch {
		case failure.missing == nil:
			if subjectChange && slices.Contains(failure.violation.Facts, family) {
				candidates = append(candidates, change.ID)
			}
		case change.FactKey == draftFactEntity:
			if change.TargetType == failure.missing.targetType && change.TargetID == failure.missing.id {
				candidates = append(candidates, change.ID)
			}
		case subjectChange && failure.subject.targetType == draftTargetLane:
			if change.FactKey == draftFactLocation {
				candidates = append(candidates, change.ID)
			}
		case subjectChange && membershipFamily(failure.missing.targetType) == family:
			if !membership || encodedID == strconv.Itoa(failure.missing.id) {
				candidates = append(candidates, change.ID)
			}
		}
	}
	return candidates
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

// trial adds the candidates and their closures to the selection, then the
// creation of each unavailable entity that the result newly uses or that
// the failure names, until no such entity has an unselected creation. It
// returns the added change IDs, or false when a closure reaches a change
// that a Publish refuses.
func (state PublishState) trial(
	selected map[int]bool, candidates []int, original []publishFailure, fixing publishFailure,
) (map[int]bool, []int, bool) {
	known := make(map[string]bool, len(original))
	for _, failure := range original {
		known[failure.id()] = failure.id() != fixing.id()
	}
	trial := make(map[int]bool, len(selected)+len(candidates))
	for id := range selected {
		trial[id] = true
	}
	var added []int
	include := func(id int) bool {
		closure, allowed := state.closure(id, trial)
		if !allowed {
			return false
		}
		for _, included := range closure {
			trial[included] = true
		}
		added = append(added, closure...)
		return true
	}
	for _, candidate := range candidates {
		if !include(candidate) {
			return nil, nil, false
		}
	}
	for {
		failures, err := state.publishFailures(trial)
		if err != nil {
			return nil, nil, false
		}
		grew := false
		for _, failure := range failures {
			// Only an entity that the candidates make the selection use,
			// or the one being fixed, gets its creation.
			if failure.missing == nil || known[failure.id()] {
				continue
			}
			if creation := state.unselectedCreation(*failure.missing, trial); creation != 0 {
				if !include(creation) {
					return nil, nil, false
				}
				grew = true
			}
		}
		if !grew {
			break
		}
	}
	slices.Sort(added)
	return trial, added, true
}

// fixes reports whether a Publish of the trial selection fixes the
// failure without a failure that the original selection does not have.
func (state PublishState) fixes(trial map[int]bool, original []publishFailure, fixed publishFailure) bool {
	failures, err := state.publishFailures(trial)
	if err != nil {
		return false
	}
	known := make(map[string]bool, len(original))
	for _, failure := range original {
		known[failure.id()] = true
	}
	for _, failure := range failures {
		if failure.id() == fixed.id() || !known[failure.id()] {
			return false
		}
	}
	return true
}

// publishFix returns the text that tells the operator how to fix the
// failure: each additional selection that fixes it alone, else one that
// fixes it together, else that the Draft must be edited first. A trial
// selection that cannot be checked is not a fix.
func (state PublishState) publishFix(selected map[int]bool, original []publishFailure, failure publishFailure) string {
	candidates := state.fixCandidates(selected, failure)
	var alternatives [][]int
	for _, candidate := range candidates {
		trial, added, allowed := state.trial(selected, []int{candidate}, original, failure)
		if !allowed || !state.fixes(trial, original, failure) {
			continue
		}
		if !slices.ContainsFunc(alternatives, func(known []int) bool { return slices.Equal(known, added) }) {
			alternatives = append(alternatives, added)
		}
	}
	if len(alternatives) > 0 {
		labels := make([]string, 0, len(alternatives))
		for _, alternative := range alternatives {
			labels = append(labels, state.selectionLabel(alternative))
		}
		return "Also select one of: " + strings.Join(labels, "; ") + "."
	}
	if len(candidates) > 1 {
		if trial, added, allowed := state.trial(selected, candidates, original, failure); allowed && state.fixes(trial, original, failure) {
			return "Also select together: " + state.selectionLabel(added) + "."
		}
	}
	return "Edit the Draft first: no other Draft change fixes this."
}

func (state PublishState) selectionLabel(changeIDs []int) string {
	labels := make([]string, 0, len(changeIDs))
	for _, id := range changeIDs {
		for _, change := range state.Changes {
			if change.ID == id {
				labels = append(labels, state.changeLabel(change))
			}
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
